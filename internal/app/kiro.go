package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Kiro backend (proof of concept).
//
// Kiro has no public HTTP inference API, so the gateway drives the official
// kiro-cli as a child process over the Agent Client Protocol (ACP):
// line-delimited JSON-RPC 2.0 on stdin/stdout. Every chat request spawns one
// short-lived `kiro-cli acp` (v3 engine) process with an empty scratch cwd,
// runs one prompt turn and kills the process. That keeps the gateway
// stateless (the OpenAI client resends history each call) at the cost of a
// few seconds of startup.
//
// ACP is an agent protocol, not an LLM protocol, and the v3 default agent
// auto-runs shell commands it deems read-only (whoami, ls) without asking.
// Each request therefore writes its own custom agent (unique name, no tools,
// MCP servers or resources, carrying the requested model and the client's
// system prompt) and switches the session to it before the prompt; if that
// switch is not confirmed the request fails closed. Permission requests are
// still rejected as a second layer.
//
// kiro-cli runs with a gateway-owned HOME, shared by all requests. Sharing
// matters: the first launch in a HOME unpacks a ~420 MB runtime and takes
// ~6s, so a per-request HOME would repeat that every time. Being private, it
// keeps the host's ~/.kiro (MCP servers, skills, steering) out of gateway
// sessions; its per-launch sessions and logs are pruned periodically.

const (
	kiroModelPrefix       = "kiro/"
	kiroDefaultBinary     = "kiro-cli"
	kiroDefaultConcurrent = 4
	kiroDefaultTimeout    = 5 * time.Minute
	// ACP lines carry whole MCP tool catalogs and steering documents, so they
	// are far larger than SSE lines; cap them to bound memory, not to parse.
	maxACPLineBytes = 64 * 1024 * 1024
	// stderrTailBytes is how much kiro-cli stderr is kept for diagnostics.
	stderrTailBytes = 4096
	// kiroAgentPrefix names the per-request tool-less agents.
	kiroAgentPrefix = "gw-"
	// kiroPruneAge and kiroPruneEvery bound what accumulates in the shared
	// HOME: each launch leaves a session dir and a log dir behind.
	kiroPruneAge   = time.Hour
	kiroPruneEvery = 10 * time.Minute
	// kiroDefaultSystemPrompt replaces Kiro's coding-agent persona when the
	// client sends no system message.
	kiroDefaultSystemPrompt = "You are a helpful assistant answering through an API. You have no tools: answer directly from your own knowledge."
)

// KiroConfig is the optional kiro: section of config.yaml.
type KiroConfig struct {
	Enabled bool `yaml:"enabled"`
	// Binary is the kiro-cli executable; empty means "kiro-cli" on PATH.
	Binary string `yaml:"binary,omitempty"`
	// Models are the Kiro model ids exposed as kiro/<id>. Empty means
	// ["auto"], Kiro's own router.
	Models []string `yaml:"models,omitempty"`
	// MaxConcurrent caps simultaneous kiro-cli processes; each one is a full
	// agent runtime, so unbounded fan-out would exhaust the container.
	MaxConcurrent  int `yaml:"max_concurrent,omitempty"`
	TimeoutSeconds int `yaml:"timeout_seconds,omitempty"`
	// WorkDir is where per-request scratch directories are created; empty
	// means the OS temp dir.
	WorkDir string `yaml:"work_dir,omitempty"`
	// HomeDir is the private HOME kiro-cli runs with (~420 MB once its
	// runtime is unpacked); empty means <OS temp dir>/cmdcode2api-kiro-home.
	HomeDir string `yaml:"home_dir,omitempty"`
}

type kiroCommandFactory func(ctx context.Context, name string, args ...string) *exec.Cmd

// KiroProvider runs chat turns through kiro-cli ACP.
type KiroProvider struct {
	binary  string
	models  []string
	timeout time.Duration
	workDir string
	home    string
	sem     chan struct{}
	newCmd  kiroCommandFactory

	homeOnce  sync.Once
	homeErr   error
	lastPrune atomic.Int64 // unix nanos of the last HOME prune

	getenv func(string) string
	stats  kiroStats
}

// NewKiroProvider returns nil when the Kiro backend is disabled, so callers
// can treat a nil provider as "not configured".
func NewKiroProvider(cfg KiroConfig) *KiroProvider {
	if !cfg.Enabled {
		return nil
	}
	p := &KiroProvider{
		binary:  strings.TrimSpace(cfg.Binary),
		timeout: time.Duration(cfg.TimeoutSeconds) * time.Second,
		workDir: strings.TrimSpace(cfg.WorkDir),
		home:    strings.TrimSpace(cfg.HomeDir),
		newCmd:  exec.CommandContext,
		getenv:  os.Getenv,
	}
	if p.home == "" {
		p.home = filepath.Join(os.TempDir(), "cmdcode2api-kiro-home")
	}
	if p.binary == "" {
		p.binary = kiroDefaultBinary
	}
	if p.timeout <= 0 {
		p.timeout = kiroDefaultTimeout
	}
	for _, m := range cfg.Models {
		if m = strings.TrimSpace(strings.TrimPrefix(m, kiroModelPrefix)); m != "" {
			p.models = append(p.models, m)
		}
	}
	if len(p.models) == 0 {
		p.models = []string{"auto"}
	}
	n := cfg.MaxConcurrent
	if n <= 0 {
		n = kiroDefaultConcurrent
	}
	p.sem = make(chan struct{}, n)
	return p
}

// Owns reports whether model is routed to Kiro rather than Command Code.
func (p *KiroProvider) Owns(model string) bool {
	return p != nil && strings.HasPrefix(model, kiroModelPrefix)
}

func (p *KiroProvider) upstreamModel(model string) (string, bool) {
	id := strings.TrimPrefix(model, kiroModelPrefix)
	for _, m := range p.models {
		if m == id {
			return id, true
		}
	}
	return "", false
}

// ModelInfos lists the exposed kiro/<id> models for /v1/models.
func (p *KiroProvider) ModelInfos() []ModelInfo {
	if p == nil {
		return nil
	}
	out := make([]ModelInfo, 0, len(p.models))
	for _, m := range p.models {
		out = append(out, ModelInfo{
			ID:              kiroModelPrefix + m,
			Object:          "model",
			OwnedBy:         "kiro",
			Name:            "Kiro " + m,
			InputModalities: []string{"text"},
		})
	}
	return out
}

// kiroDelta is one streamed piece of the agent's answer.
type kiroDelta struct {
	text      string
	reasoning bool
}

// kiroTurn is one chat request translated for Kiro.
type kiroTurn struct {
	model  string // Kiro model id; "auto" leaves the choice to Kiro
	system string // becomes the agent prompt; empty uses the default
	prompt string
}

// kiroResult is what a finished turn reports.
type kiroResult struct {
	stopReason string
	credits    float64 // Kiro bills credits, not tokens
	toolCalls  int     // emulated tool calls returned to the client
}

// Run executes one prompt turn. onDelta is called on the caller's goroutine,
// so it may write to an http.ResponseWriter.
func (p *KiroProvider) Run(ctx context.Context, turn kiroTurn, onDelta func(kiroDelta) error) (res kiroResult, err error) {
	defer func() { p.stats.record(res, err, time.Now()) }()
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return kiroResult{}, ctx.Err()
	}
	p.stats.active.Add(1)
	defer p.stats.active.Add(-1)

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	if err := p.ensureHome(); err != nil {
		return kiroResult{}, err
	}
	defer p.maybePrune(time.Now())

	// One scratch dir per request holds an empty cwd and TMPDIR, so Kiro
	// reads nothing the gateway owns and what it writes there is removed.
	dir, err := os.MkdirTemp(p.workDir, "kiro-")
	if err != nil {
		return kiroResult{}, fmt.Errorf("create kiro work dir: %w", err)
	}
	defer os.RemoveAll(dir)
	work, tmp := filepath.Join(dir, "work"), filepath.Join(dir, "tmp")
	for _, d := range []string{work, tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return kiroResult{}, fmt.Errorf("create kiro work dir: %w", err)
		}
	}
	suffix, err := randomHex(8)
	if err != nil {
		return kiroResult{}, err
	}
	agentName := kiroAgentPrefix + suffix
	agentFile, err := writeKiroAgent(p.home, agentName, turn)
	if err != nil {
		return kiroResult{}, err
	}
	// kiro-cli leaves <agent>.json.bak* copies when it loads an agent file;
	// they go with the agent so the shared HOME does not collect them.
	defer func() {
		_ = os.Remove(agentFile)
		backups, _ := filepath.Glob(agentFile + ".bak*")
		for _, b := range backups {
			_ = os.Remove(b)
		}
	}()

	// --model and --trust-tools are v2-only over ACP; on v3 the model and the
	// (empty) tool set come from the agent file instead.
	cmd := p.newCmd(ctx, p.binary, "acp", "--agent-engine", "v3", "--auth-method", "cli")
	cmd.Dir = work
	cmd.Env = kiroEnv(cmd.Env, p.home, tmp)
	cmd.WaitDelay = 2 * time.Second
	stderr := &tailBuffer{limit: stderrTailBytes}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return kiroResult{}, fmt.Errorf("kiro stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return kiroResult{}, fmt.Errorf("kiro stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("%s start %s failed: %v", colorize("[KIRO]", ansiRed), p.binary, err)
		return kiroResult{}, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "kiro_unavailable",
			Message: "kiro-cli could not be started on the gateway",
		}
	}
	conn := newACPConn(stdin)
	go conn.readLoop(bufio.NewReaderSize(stdout, 64*1024))
	defer func() {
		conn.close()
		stdin.Close()
		cancel()
		_ = cmd.Wait()
	}()

	exitErr := func(err error) error {
		if errors.Is(err, errACPClosed) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("%s kiro-cli exited early: %s", colorize("[KIRO]", ansiRed), sanitizeLogField(stderr.String()))
			return &upstreamAPIError{
				Status:  http.StatusBadGateway,
				Type:    "server_error",
				Code:    "kiro_exited",
				Message: "kiro-cli exited before finishing the turn",
			}
		}
		return err
	}

	if _, err := conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]bool{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}, nil); err != nil {
		return kiroResult{}, exitErr(kiroRPCError(err))
	}

	raw, err := conn.call(ctx, "session/new", map[string]any{
		"cwd":        work,
		"mcpServers": []any{},
	}, nil)
	if err != nil {
		return kiroResult{}, exitErr(kiroRPCError(err))
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &session); err != nil || session.SessionID == "" {
		return kiroResult{}, kiroGatewayError("kiro-cli returned no session id")
	}

	// The session starts on Kiro's default agent, which has tools. Nothing is
	// prompted until the tool-less agent is confirmed active.
	raw, err = conn.call(ctx, "session/set_config_option", map[string]any{
		"sessionId": session.SessionID,
		"configId":  "mode",
		"value":     agentName,
	}, nil)
	if err != nil {
		return kiroResult{}, exitErr(kiroRPCError(err))
	}
	if !kiroModeActive(raw, agentName) {
		log.Printf("%s tool-less agent was not activated; refusing to prompt", colorize("[KIRO]", ansiRed))
		return kiroResult{}, kiroGatewayError("kiro-cli did not activate the gateway agent")
	}

	handleUpdate := func(raw json.RawMessage) error {
		delta, credits, ok := parseKiroUpdate(raw)
		res.credits += credits
		if !ok {
			return nil
		}
		return onDelta(delta)
	}
	raw, err = conn.call(ctx, "session/prompt", map[string]any{
		"sessionId": session.SessionID,
		"prompt":    []map[string]string{{"type": "text", "text": turn.prompt}},
	}, handleUpdate)
	if err != nil {
		// Let the agent stop the model call cleanly before the process is
		// killed; the notification is best-effort.
		_ = conn.notify("session/cancel", map[string]string{"sessionId": session.SessionID})
		return kiroResult{}, exitErr(kiroRPCError(err))
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return kiroResult{}, fmt.Errorf("decode kiro prompt result: %w", err)
	}
	res.stopReason = result.StopReason
	return res, nil
}

func kiroGatewayError(msg string) error {
	return &upstreamAPIError{Status: http.StatusBadGateway, Type: "server_error", Code: "kiro_error", Message: msg}
}

// ensureHome prepares the shared private HOME once per provider.
//
// Settings disable auto-update: kiro-cli otherwise starts a ~150 MB update
// download on every launch, which a per-request process never finishes, so
// each request would burn bandwidth and leave a partial file behind.
func (p *KiroProvider) ensureHome() error {
	p.homeOnce.Do(func() {
		settings := filepath.Join(p.home, ".kiro", "settings")
		if err := os.MkdirAll(settings, 0o700); err != nil {
			p.homeErr = fmt.Errorf("create kiro home: %w", err)
			return
		}
		if err := os.MkdirAll(filepath.Join(p.home, ".kiro", "agents"), 0o700); err != nil {
			p.homeErr = fmt.Errorf("create kiro agent dir: %w", err)
			return
		}
		if err := os.WriteFile(filepath.Join(settings, "cli.json"), []byte(`{"app.disableAutoupdates": true}`), 0o600); err != nil {
			p.homeErr = fmt.Errorf("write kiro settings: %w", err)
		}
	})
	return p.homeErr
}

// maybePrune removes session dirs, log dirs and stray agent files older than
// kiroPruneAge from the shared HOME, at most once per kiroPruneEvery. Only
// old entries go, so concurrent requests never lose live state.
func (p *KiroProvider) maybePrune(now time.Time) {
	last := p.lastPrune.Load()
	if now.UnixNano()-last < int64(kiroPruneEvery) || !p.lastPrune.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	cutoff := now.Add(-kiroPruneAge)
	kiroDir := filepath.Join(p.home, ".kiro")
	for _, sub := range []string{"sessions", "logs", "session-leases", "session-relationships", "agents"} {
		dir := filepath.Join(kiroDir, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if sub == "agents" && !strings.HasPrefix(e.Name(), kiroAgentPrefix) {
				continue
			}
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// writeKiroAgent writes one request's agent: no tools, MCP servers or
// resources, so the model can answer but never act. "auto" omits the model
// so Kiro's router picks one. It returns the file path for removal.
func writeKiroAgent(home, name string, turn kiroTurn) (string, error) {
	dir := filepath.Join(home, ".kiro", "agents")
	system := strings.TrimSpace(turn.system)
	if system == "" {
		system = kiroDefaultSystemPrompt
	}
	agent := map[string]any{
		"name":         name,
		"description":  "Chat-only agent for the cmdcode2api gateway (no tools)",
		"prompt":       system,
		"tools":        []string{},
		"allowedTools": []string{},
		"mcpServers":   map[string]any{},
		"resources":    []string{},
	}
	if turn.model != "" && turn.model != "auto" {
		agent["model"] = turn.model
	}
	data, err := json.MarshalIndent(agent, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("write kiro agent: %w", err)
	}
	return path, nil
}

// kiroEnv points kiro-cli at the gateway's HOME and the request's TMPDIR. XDG overrides are
// dropped so Linux builds cannot fall back to the host user's config or data
// dirs; the consequence is that only KIRO_API_KEY auth works, not
// `kiro-cli login`. TMPDIR keeps kiro-cli's own temp files inside the
// request's scratch dir, which is removed afterwards.
func kiroEnv(base []string, home, tmp string) []string {
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if key == "HOME" || key == "TMPDIR" || strings.HasPrefix(key, "XDG_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+home, "TMPDIR="+tmp)
}

// kiroModeActive reports whether a set_config_option result shows the mode
// option set to want.
func kiroModeActive(raw json.RawMessage, want string) bool {
	var res struct {
		ConfigOptions []struct {
			ID           string `json:"id"`
			CurrentValue string `json:"currentValue"`
		} `json:"configOptions"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return false
	}
	for _, o := range res.ConfigOptions {
		if o.ID == "mode" {
			return o.CurrentValue == want
		}
	}
	return false
}

// kiroRPCError turns a JSON-RPC error from kiro-cli into a client-facing
// upstream error, recognizing the "not logged in" case so operators get an
// actionable message instead of a bare 502.
func kiroRPCError(err error) error {
	var rpcErr *acpError
	if !errors.As(err, &rpcErr) {
		return err
	}
	if strings.Contains(strings.ToLower(rpcErr.Message), "authentication required") ||
		strings.Contains(strings.ToLower(rpcErr.Message), "not logged in") {
		return &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "kiro_auth_required",
			Message: "kiro-cli is not authenticated on the gateway: set KIRO_API_KEY",
		}
	}
	return &upstreamAPIError{
		Status:  http.StatusBadGateway,
		Type:    "server_error",
		Code:    "kiro_error",
		Message: "kiro error: " + rpcErr.Message,
	}
}

// parseKiroUpdate extracts streamed text and billed credits from a
// session/update notification. Every other update kind (tool calls, plans,
// Kiro UI metadata) is dropped: the gateway only surfaces the answer and its
// visible thinking.
func parseKiroUpdate(raw json.RawMessage) (kiroDelta, float64, bool) {
	var n struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Meta struct {
				Kiro struct {
					Kind                string `json:"kind"`
					PromptTurnSummaries []struct {
						Usage float64 `json:"usage"`
					} `json:"promptTurnSummaries"`
				} `json:"kiro"`
			} `json:"_meta"`
		} `json:"update"`
	}
	if err := json.Unmarshal(raw, &n); err != nil {
		return kiroDelta{}, 0, false
	}
	u := n.Update
	switch u.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		if u.Content.Type != "text" || u.Content.Text == "" {
			return kiroDelta{}, 0, false
		}
		return kiroDelta{text: u.Content.Text, reasoning: u.SessionUpdate == "agent_thought_chunk"}, 0, true
	case "session_info_update":
		// turn_completion is the per-turn bill; session_usage repeats the
		// running total and would double count.
		if u.Meta.Kiro.Kind != "turn_completion" {
			return kiroDelta{}, 0, false
		}
		var credits float64
		for _, s := range u.Meta.Kiro.PromptTurnSummaries {
			credits += s.Usage
		}
		return kiroDelta{}, credits, false
	}
	return kiroDelta{}, 0, false
}

func kiroFinishReason(stopReason string) string {
	switch stopReason {
	case "max_tokens", "max_turn_requests":
		return "length"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

// kiroPromptFromMessages splits OpenAI messages into the agent's system
// prompt and one ACP text prompt. A fresh ACP session has no history, so the
// conversation is replayed as a transcript; a lone user message is sent
// verbatim so simple calls stay natural.
func kiroPromptFromMessages(msgs []Message) (system, prompt string, err error) {
	var systems []string
	var convo []Message
	for _, m := range msgs {
		for _, part := range m.Content.PartsValue() {
			if part.Type != "text" {
				return "", "", &invalidRequestError{message: "kiro models accept text content only"}
			}
		}
		if m.Role == "system" || m.Role == "developer" {
			if text := strings.TrimSpace(m.Content.PlainText()); text != "" {
				systems = append(systems, text)
			}
			continue
		}
		convo = append(convo, m)
	}
	system = strings.Join(systems, "\n\n")
	if len(convo) == 1 && convo[0].Role == "user" {
		return system, convo[0].Content.PlainText(), nil
	}
	// Tool results carry only an id; the name comes from the assistant turn
	// that made the call, so the model can tell parallel results apart.
	toolNames := map[string]string{}
	for _, m := range convo {
		for _, c := range m.ToolCalls {
			toolNames[c.ID] = c.Function.Name
		}
	}
	var b strings.Builder
	b.WriteString("The following is a conversation transcript. Write the assistant's next reply. Do not repeat the transcript.\n\n")
	for _, m := range convo {
		text := m.Content.PlainText()
		switch m.Role {
		case "assistant":
			if len(m.ToolCalls) > 0 {
				text = strings.TrimSpace(text + "\n" + kiroRenderToolCalls(m.ToolCalls))
			}
			if text != "" {
				fmt.Fprintf(&b, "### Assistant\n%s\n\n", text)
			}
		case "tool":
			if text == "" {
				text = "(no output)"
			}
			label := "Tool result"
			if name := toolNames[m.ToolCallID]; name != "" {
				label += " (" + name + ")"
			}
			fmt.Fprintf(&b, "### %s\n%s\n\n", label, text)
		default:
			if text != "" {
				fmt.Fprintf(&b, "### User\n%s\n\n", text)
			}
		}
	}
	return system, strings.TrimRight(b.String(), "\n"), nil
}

// ====================== ACP JSON-RPC connection ======================

var errACPClosed = errors.New("acp connection closed")

type acpError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpError) Error() string { return fmt.Sprintf("acp error %d: %s", e.Code, e.Message) }

type acpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpError       `json:"error,omitempty"`
}

// acpConn is a minimal ACP client. The read loop owns stdout; responses are
// routed to the waiting call and session/update notifications are handed to
// the caller's goroutine through updates, so the HTTP writer never runs on
// the reader goroutine.
type acpConn struct {
	wmu    sync.Mutex
	w      io.Writer
	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan acpMessage

	updates chan json.RawMessage
	done    chan struct{} // closed by readLoop when stdout ends
	stop    chan struct{} // closed by the owner once it stops reading updates
	once    sync.Once
}

func newACPConn(w io.Writer) *acpConn {
	return &acpConn{
		w:       w,
		pending: map[int64]chan acpMessage{},
		updates: make(chan json.RawMessage, 64),
		done:    make(chan struct{}),
		stop:    make(chan struct{}),
	}
}

// close tells the read loop nobody consumes updates anymore, so it cannot
// block forever on a full channel after the request has finished.
func (c *acpConn) close() { c.once.Do(func() { close(c.stop) }) }

func (c *acpConn) write(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.w.Write(data)
	return err
}

func (c *acpConn) notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// call sends a request and waits for its response, passing any
// session/update notifications that arrive meanwhile to onUpdate.
func (c *acpConn) call(ctx context.Context, method string, params any, onUpdate func(json.RawMessage) error) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan acpMessage, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, errACPClosed
	}

	deliver := func(raw json.RawMessage) error {
		if onUpdate == nil {
			return nil
		}
		return onUpdate(raw)
	}
	for {
		select {
		case raw := <-c.updates:
			if err := deliver(raw); err != nil {
				return nil, err
			}
		case resp := <-ch:
			// The reader queues notifications before it routes the response
			// that follows them, so whatever is still buffered precedes it.
			for drained := false; !drained; {
				select {
				case raw := <-c.updates:
					if err := deliver(raw); err != nil {
						return nil, err
					}
				default:
					drained = true
				}
			}
			if resp.Error != nil {
				return nil, resp.Error
			}
			return resp.Result, nil
		case <-c.done:
			return nil, errACPClosed
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *acpConn) readLoop(r *bufio.Reader) {
	defer close(c.done)
	for {
		line, err := readACPLine(r)
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && trimmed[0] == '{' {
			c.dispatch(trimmed)
		}
		if err != nil {
			return
		}
	}
}

func (c *acpConn) dispatch(line []byte) {
	var msg acpMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return
	}
	switch {
	case msg.Method != "" && len(msg.ID) > 0:
		c.answerAgentRequest(msg)
	case msg.Method == "session/update":
		select {
		case c.updates <- msg.Params:
		case <-c.stop:
		}
	case msg.Method != "":
		// Kiro-specific notifications (_kiro/*) carry UI state only.
	default:
		var id int64
		if err := json.Unmarshal(msg.ID, &id); err != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		c.mu.Unlock()
		if ch != nil {
			ch <- msg
		}
	}
}

// answerAgentRequest replies to requests the agent sends to the client. The
// gateway advertises no fs or terminal capability and rejects every tool
// permission, so the agent can only answer from the model.
func (c *acpConn) answerAgentRequest(msg acpMessage) {
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if msg.Method == "session/request_permission" {
		reply["result"] = map[string]any{"outcome": rejectPermissionOutcome(msg.Params)}
	} else {
		reply["error"] = map[string]any{"code": -32601, "message": "method not supported by gateway"}
	}
	_ = c.write(reply)
}

func rejectPermissionOutcome(params json.RawMessage) map[string]string {
	var req struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &req)
	for _, kind := range []string{"reject_once", "reject_always"} {
		for _, o := range req.Options {
			if o.Kind == kind {
				return map[string]string{"outcome": "selected", "optionId": o.OptionID}
			}
		}
	}
	return map[string]string{"outcome": "cancelled"}
}

// readACPLine reads one newline-terminated message without bufio.Scanner's
// token limit, for the same reason as readSSELine.
func readACPLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if len(line)+len(chunk) > maxACPLineBytes {
			return nil, fmt.Errorf("acp line exceeds %d bytes", maxACPLineBytes)
		}
		line = append(line, chunk...)
		if err != nil || !isPrefix {
			return line, err
		}
	}
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append([]byte(nil), t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// kiroConfigWithEnv lets KIRO_ENABLED=true turn the backend on without
// editing config.yaml, so a CI deploy can enable Kiro together with the
// KIRO_API_KEY secret it injects. The environment can only enable, never
// disable, so a config.yaml opt-in is not silently overridden.
func kiroConfigWithEnv(cfg KiroConfig, getenv func(string) string) KiroConfig {
	switch strings.ToLower(strings.TrimSpace(getenv("KIRO_ENABLED"))) {
	case "1", "true", "yes", "on":
		cfg.Enabled = true
	}
	return cfg
}

func logKiroStartup(p *KiroProvider) {
	if p == nil {
		return
	}
	if _, err := exec.LookPath(p.binary); err != nil {
		log.Printf("%s enabled but %s was not found; kiro/* requests will fail with 503", colorize("[WARN]", ansiYellow), p.binary)
		return
	}
	log.Printf("%s enabled: binary=%s models=%s", colorize("[KIRO]", ansiBlue), p.binary, strings.Join(p.models, ","))
}
