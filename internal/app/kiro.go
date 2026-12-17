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
// short-lived `kiro-cli acp` process in an empty scratch directory, runs one
// prompt turn and kills the process. That keeps the gateway stateless (the
// OpenAI client resends history each call) at the cost of ~1-2s startup.
//
// ACP is an agent protocol, not an LLM protocol: Kiro owns the system prompt
// and its own tools. The PoC therefore supports plain-text chat only and
// refuses client-side tools, and it trusts no Kiro tool and rejects every
// permission request so the agent cannot touch the gateway host.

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
}

type kiroCommandFactory func(ctx context.Context, name string, args ...string) *exec.Cmd

// KiroProvider runs chat turns through kiro-cli ACP.
type KiroProvider struct {
	binary  string
	models  []string
	timeout time.Duration
	workDir string
	sem     chan struct{}
	newCmd  kiroCommandFactory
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
		newCmd:  exec.CommandContext,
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

// Run executes one prompt turn and returns the ACP stopReason. onDelta is
// called on the caller's goroutine, so it may write to an http.ResponseWriter.
func (p *KiroProvider) Run(ctx context.Context, model, prompt string, onDelta func(kiroDelta) error) (string, error) {
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	// An empty scratch cwd keeps Kiro from indexing or reading anything the
	// gateway owns; it is removed with whatever the agent wrote into it.
	dir, err := os.MkdirTemp(p.workDir, "kiro-")
	if err != nil {
		return "", fmt.Errorf("create kiro work dir: %w", err)
	}
	defer os.RemoveAll(dir)

	// The v2 engine is used because it is the one that honors --model and
	// --trust-tools over ACP; v3 ignores both. An empty --trust-tools= list
	// means no tool runs without a permission request, which we reject.
	cmd := p.newCmd(ctx, p.binary, "acp", "--agent-engine", "v2", "--model", model, "--trust-tools=")
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	stderr := &tailBuffer{limit: stderrTailBytes}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", fmt.Errorf("kiro stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("kiro stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("%s start %s failed: %v", colorize("[KIRO]", ansiRed), p.binary, err)
		return "", &upstreamAPIError{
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
		return "", exitErr(kiroRPCError(err))
	}

	raw, err := conn.call(ctx, "session/new", map[string]any{
		"cwd":        dir,
		"mcpServers": []any{},
	}, nil)
	if err != nil {
		return "", exitErr(kiroRPCError(err))
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &session); err != nil || session.SessionID == "" {
		return "", &upstreamAPIError{Status: http.StatusBadGateway, Type: "server_error", Code: "kiro_error", Message: "kiro-cli returned no session id"}
	}

	var result struct {
		StopReason string `json:"stopReason"`
	}
	handleUpdate := func(raw json.RawMessage) error {
		delta, ok := parseKiroUpdate(raw)
		if !ok {
			return nil
		}
		return onDelta(delta)
	}
	raw, err = conn.call(ctx, "session/prompt", map[string]any{
		"sessionId": session.SessionID,
		"prompt":    []map[string]string{{"type": "text", "text": prompt}},
	}, handleUpdate)
	if err != nil {
		// Let the agent stop the model call cleanly before the process is
		// killed; the notification is best-effort.
		_ = conn.notify("session/cancel", map[string]string{"sessionId": session.SessionID})
		return "", exitErr(kiroRPCError(err))
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("decode kiro prompt result: %w", err)
	}
	return result.StopReason, nil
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
			Message: "kiro-cli is not authenticated on the gateway: set KIRO_API_KEY or run `kiro-cli login`",
		}
	}
	return &upstreamAPIError{
		Status:  http.StatusBadGateway,
		Type:    "server_error",
		Code:    "kiro_error",
		Message: "kiro error: " + rpcErr.Message,
	}
}

// parseKiroUpdate extracts streamed text from a session/update notification.
// Every other update kind (tool calls, plans, Kiro metadata) is dropped: the
// PoC only surfaces the agent's answer and its visible thinking.
func parseKiroUpdate(raw json.RawMessage) (kiroDelta, bool) {
	var n struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if err := json.Unmarshal(raw, &n); err != nil {
		return kiroDelta{}, false
	}
	if n.Update.Content.Type != "text" || n.Update.Content.Text == "" {
		return kiroDelta{}, false
	}
	switch n.Update.SessionUpdate {
	case "agent_message_chunk":
		return kiroDelta{text: n.Update.Content.Text}, true
	case "agent_thought_chunk":
		return kiroDelta{text: n.Update.Content.Text, reasoning: true}, true
	}
	return kiroDelta{}, false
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

// kiroPromptFromMessages flattens OpenAI messages into one ACP text prompt.
// A fresh ACP session has no history, so the transcript is replayed as text;
// a lone user message is sent verbatim so simple calls stay natural.
func kiroPromptFromMessages(msgs []Message) (string, error) {
	for _, m := range msgs {
		for _, part := range m.Content.PartsValue() {
			if part.Type != "text" {
				return "", &invalidRequestError{message: "kiro models accept text content only"}
			}
		}
	}
	if len(msgs) == 1 && msgs[0].Role == "user" {
		return msgs[0].Content.PlainText(), nil
	}
	var b strings.Builder
	b.WriteString("The following is a conversation transcript. Reply as the assistant to the final user message. Do not repeat the transcript.\n\n")
	for _, m := range msgs {
		text := m.Content.PlainText()
		if text == "" {
			continue
		}
		var label string
		switch m.Role {
		case "system", "developer":
			label = "System"
		case "assistant":
			label = "Assistant"
		case "tool":
			label = "Tool result"
		default:
			label = "User"
		}
		fmt.Fprintf(&b, "### %s\n%s\n\n", label, text)
	}
	return strings.TrimRight(b.String(), "\n"), nil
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
