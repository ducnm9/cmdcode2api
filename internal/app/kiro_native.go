package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Native tool calling.
//
// Text emulation (kiro_tools.go) depends on the model writing a format it
// was never trained on, and every agent step replays the whole history into
// a fresh kiro-cli process. Native mode instead hands the client's tools to
// Kiro as a real MCP server, so the model uses its own tool calling:
//
//  1. A request with tools starts a kiro-cli session whose agent may use
//     only the gateway's MCP server ("@gw"), which the gateway serves on a
//     loopback listener under a per-turn token.
//  2. When Kiro calls a tool, the MCP request is held open, the HTTP
//     response ends with that call as OpenAI tool_calls, and the turn is
//     parked under the call's id.
//  3. The client runs the tool and sends its result as a tool message with
//     that tool_call_id. The gateway answers the held MCP request with it
//     and Kiro continues the same turn, so later steps send only the tool
//     result: no history replay and no process startup.
//
// Measured on kiro-cli 3.11: tools/list is read at session/new (so a turn
// needs its own session, not a pooled one), parallel tool calls are executed
// one at a time (so at most one call is ever pending), and a held tool call
// waited 150s without a timeout.
//
// A parked turn lives in this process only. When it is gone (expired,
// gateway restarted, history edited) the request starts a new native turn
// from the replayed transcript, which is the old behavior plus native calls.

const (
	kiroMCPServerName = "gw"
	// kiroNativeWait bounds how long a parked turn waits for the client's
	// tool result before it is killed.
	kiroNativeWait = 10 * time.Minute
	// kiroNativeMaxParked caps parked turns; each holds a kiro-cli process,
	// so abandoned agent loops must not accumulate.
	kiroNativeMaxParked = 16
	// kiroNativeCallGrace lets text the model streamed before a tool call
	// arrive over ACP before the call (which arrives over MCP) ends the
	// response; the two channels are not ordered with each other.
	kiroNativeCallGrace = 150 * time.Millisecond
	// maxMCPRequestBytes bounds one MCP request body from kiro-cli.
	maxMCPRequestBytes = 8 << 20
)

type kiroToolResult struct {
	text string
}

// kiroPendingCall is one tool call Kiro is blocked on.
type kiroPendingCall struct {
	call   ToolCall
	result chan kiroToolResult
}

// kiroNativeEvent is what a turn's driver hands to the HTTP side, in order.
type kiroNativeEvent struct {
	delta   *kiroDelta
	credits float64
	call    *kiroPendingCall
	done    bool
	stop    string
	err     error
}

// kiroNativeTurn is one native-tool turn; it may span several HTTP requests.
type kiroNativeTurn struct {
	hub    *kiroNativeHub
	token  string
	tools  []CCTool
	sess   *kiroSession
	ctx    context.Context
	cancel context.CancelFunc
	events chan kiroNativeEvent

	// Guarded by hub.mu.
	agentFile string // the turn's agent, removed only when the turn ends
	pending   *kiroPendingCall
	expiry    *time.Timer
	parkedAt  time.Time
	closed    bool
}

// kiroNativeHub owns the loopback MCP listener and the live turns.
type kiroNativeHub struct {
	p *KiroProvider

	startOnce sync.Once
	startErr  error
	srv       *http.Server
	baseURL   string

	mu      sync.Mutex
	byToken map[string]*kiroNativeTurn
	byCall  map[string]*kiroNativeTurn
	closed  bool
}

func newKiroNativeHub(p *KiroProvider) *kiroNativeHub {
	return &kiroNativeHub{p: p, byToken: map[string]*kiroNativeTurn{}, byCall: map[string]*kiroNativeTurn{}}
}

// start opens the MCP listener. Loopback only: kiro-cli runs on the same
// host, and nothing outside it should reach a tool bridge.
func (h *kiroNativeHub) start() error {
	h.startOnce.Do(func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			h.startErr = fmt.Errorf("kiro mcp listener: %w", err)
			log.Printf("%s native tools unavailable, falling back to text emulation: %v", colorize("[KIRO]", ansiYellow), err)
			return
		}
		h.baseURL = "http://" + ln.Addr().String() + "/mcp/"
		h.srv = &http.Server{Handler: http.HandlerFunc(h.serveMCP), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := h.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("%s mcp listener stopped: %v", colorize("[KIRO]", ansiRed), err)
			}
		}()
	})
	return h.startErr
}

func (h *kiroNativeHub) Close() {
	h.mu.Lock()
	h.closed = true
	turns := make([]*kiroNativeTurn, 0, len(h.byToken))
	for _, t := range h.byToken {
		turns = append(turns, t)
	}
	h.mu.Unlock()
	for _, t := range turns {
		h.end(t)
	}
	if h.srv != nil {
		_ = h.srv.Close()
	}
}

// begin starts a native turn: a dedicated kiro-cli session whose agent can
// use only the gateway's MCP tools, prompted with the replayed transcript.
func (h *kiroNativeHub) begin(ctx context.Context, turn kiroTurn, tools []CCTool) (*kiroNativeTurn, kiroTiming, error) {
	var timing kiroTiming
	if err := h.start(); err != nil {
		return nil, timing, err
	}
	p := h.p
	if err := p.ensureHome(); err != nil {
		return nil, timing, err
	}
	token, err := randomHex(24)
	if err != nil {
		return nil, timing, err
	}
	suffix, err := randomHex(8)
	if err != nil {
		return nil, timing, err
	}
	tctx, cancel := context.WithCancel(context.Background())
	t := &kiroNativeTurn{hub: h, token: token, tools: tools, ctx: tctx, cancel: cancel, events: make(chan kiroNativeEvent, 256)}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		return nil, timing, kiroGatewayError("kiro backend is shutting down")
	}
	h.byToken[token] = t
	h.mu.Unlock()

	agentName := kiroAgentPrefix + suffix
	agentFile, err := p.writeAgent(agentName, turn)
	if err != nil {
		h.end(t)
		return nil, timing, err
	}
	mcp := []any{map[string]any{
		"type":    "http",
		"name":    kiroMCPServerName,
		"url":     h.baseURL + token,
		"headers": []any{},
	}}
	// The file must outlive the session: kiro-cli re-reads the agent when
	// the gw MCP server connects, after session/new, and if it is gone the
	// session silently falls back to Kiro's default agent and its built-in
	// tools (measured on kiro-cli 3.11). end removes it.
	h.mu.Lock()
	t.agentFile = agentFile
	h.mu.Unlock()
	sess, err := p.startSession(ctx, tctx, agentName, mcp)
	if err != nil {
		h.end(t)
		return nil, timing, err
	}
	timing.start, timing.session = sess.startDur, sess.sessionDur
	h.mu.Lock()
	t.sess = sess
	h.mu.Unlock()
	go t.drive(turn.prompt)
	return t, timing, nil
}

// drive runs the ACP prompt for the whole turn and feeds its updates to
// whichever HTTP request is currently serving the turn.
func (t *kiroNativeTurn) drive(prompt string) {
	emit := func(ev kiroNativeEvent) error {
		select {
		case t.events <- ev:
			return nil
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	}
	raw, err := t.sess.conn.call(t.ctx, "session/prompt", map[string]any{
		"sessionId": t.sess.id,
		"prompt":    []map[string]string{{"type": "text", "text": prompt}},
	}, func(raw json.RawMessage) error {
		delta, credits, ok := parseKiroUpdate(raw)
		if !ok && credits == 0 {
			return nil
		}
		ev := kiroNativeEvent{credits: credits}
		if ok {
			ev.delta = &delta
		}
		return emit(ev)
	})
	done := kiroNativeEvent{done: true}
	if err != nil {
		_ = t.sess.conn.notify("session/cancel", map[string]string{"sessionId": t.sess.id})
		done.err = t.sess.exitErr(t.ctx, kiroRPCError(err))
	} else {
		var result struct {
			StopReason string `json:"stopReason"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			done.err = fmt.Errorf("decode kiro prompt result: %w", err)
		}
		done.stop = result.StopReason
	}
	_ = emit(done)
}

// next serves one HTTP request's share of the turn: deltas until the turn
// either parks on a tool call or finishes.
func (t *kiroNativeTurn) next(ctx context.Context, onDelta func(kiroDelta) error) (kiroResult, error) {
	var res kiroResult
	sent := time.Now()
	for {
		select {
		case ev := <-t.events:
			res.credits += ev.credits
			if ev.delta != nil {
				if res.timing.ttft == 0 {
					res.timing.ttft = time.Since(sent)
				}
				if err := onDelta(*ev.delta); err != nil {
					t.hub.end(t)
					return res, err
				}
			}
			if ev.call != nil {
				if !t.hub.park(t, ev.call) {
					return res, kiroGatewayError("kiro tool turn was closed")
				}
				res.nativeCalls = []ToolCall{ev.call.call}
				res.toolCalls = 1
				res.stopReason = "tool_use"
				return res, nil
			}
			if ev.done {
				t.hub.end(t)
				res.stopReason = ev.stop
				return res, ev.err
			}
		case <-ctx.Done():
			// The client is gone mid-turn; nobody will send the rest.
			t.hub.end(t)
			return res, ctx.Err()
		case <-t.ctx.Done():
			return res, kiroGatewayError("kiro tool turn was closed")
		}
	}
}

// park files the turn under the pending call's id until the client returns.
func (h *kiroNativeHub) park(t *kiroNativeTurn, pc *kiroPendingCall) bool {
	h.mu.Lock()
	if t.closed {
		h.mu.Unlock()
		return false
	}
	t.pending = pc
	t.parkedAt = time.Now()
	h.byCall[pc.call.ID] = t
	t.expiry = time.AfterFunc(kiroNativeWait, func() {
		log.Printf("%s tool result for %s never came; ending the turn", colorize("[KIRO]", ansiYellow), pc.call.ID)
		h.end(t)
	})
	var oldest *kiroNativeTurn
	if len(h.byCall) > kiroNativeMaxParked {
		for _, other := range h.byCall {
			if other != t && (oldest == nil || other.parkedAt.Before(oldest.parkedAt)) {
				oldest = other
			}
		}
	}
	h.mu.Unlock()
	if oldest != nil {
		log.Printf("%s too many parked tool turns; ending the oldest", colorize("[KIRO]", ansiYellow))
		h.end(oldest)
	}
	return true
}

// resume finds the parked turn a request continues and hands it the tool
// result. Only a request whose last message is the result of the pending
// call qualifies; anything else (edited history, extra user turns) starts
// over from the transcript.
func (h *kiroNativeHub) resume(msgs []Message) *kiroNativeTurn {
	if len(msgs) == 0 {
		return nil
	}
	last := msgs[len(msgs)-1]
	if last.Role != "tool" || last.ToolCallID == "" {
		return nil
	}
	h.mu.Lock()
	t := h.byCall[last.ToolCallID]
	if t == nil || t.closed || t.pending == nil || t.pending.call.ID != last.ToolCallID {
		h.mu.Unlock()
		return nil
	}
	pc := t.pending
	t.pending = nil
	delete(h.byCall, last.ToolCallID)
	if t.expiry != nil {
		t.expiry.Stop()
	}
	h.mu.Unlock()
	text := last.Content.PlainText()
	if text == "" {
		text = "(no output)"
	}
	pc.result <- kiroToolResult{text: text}
	return t
}

// end kills the turn's process and forgets it. Safe to call more than once.
func (h *kiroNativeHub) end(t *kiroNativeTurn) {
	h.mu.Lock()
	if t.closed {
		h.mu.Unlock()
		return
	}
	t.closed = true
	delete(h.byToken, t.token)
	if t.pending != nil {
		delete(h.byCall, t.pending.call.ID)
	}
	if t.expiry != nil {
		t.expiry.Stop()
	}
	sess, agentFile := t.sess, t.agentFile
	h.mu.Unlock()
	t.cancel()
	if sess != nil {
		sess.close()
	}
	if agentFile != "" {
		removeKiroAgent(agentFile)
	}
}

func (h *kiroNativeHub) parkedCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.byCall)
}

// ====================== MCP server (streamable HTTP) ======================

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (h *kiroNativeHub) serveMCP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/mcp/")
	h.mu.Lock()
	t := h.byToken[token]
	h.mu.Unlock()
	if t == nil || token == "" {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	default:
		// No server-initiated messages, so no SSE stream to offer.
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPRequestBytes))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var req mcpRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeMCP(w, nil, nil, &acpError{Code: -32700, Message: "parse error"})
		return
	}
	if len(req.ID) == 0 {
		// Notifications (initialized, cancelled) need no answer.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		version := params.ProtocolVersion
		if version == "" {
			version = "2025-03-26"
		}
		writeMCP(w, req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cmdcode2api", "version": "1"},
		}, nil)
	case "ping":
		writeMCP(w, req.ID, map[string]any{}, nil)
	case "tools/list":
		writeMCP(w, req.ID, map[string]any{"tools": mcpToolList(t.tools)}, nil)
	case "tools/call":
		h.serveToolCall(w, r, t, req)
	default:
		writeMCP(w, req.ID, nil, &acpError{Code: -32601, Message: "method not found"})
	}
}

func mcpToolList(tools []CCTool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		out = append(out, map[string]any{
			"name":        tool.Name,
			"description": tool.Description,
			"inputSchema": tool.InputSchema,
		})
	}
	return out
}

// serveToolCall hands the call to the client and blocks until its result
// arrives, the turn ends, or kiro-cli gives up on the request.
func (h *kiroNativeHub) serveToolCall(w http.ResponseWriter, r *http.Request, t *kiroNativeTurn, req mcpRequest) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeMCP(w, req.ID, nil, &acpError{Code: -32602, Message: "invalid params"})
		return
	}
	known := false
	for _, tool := range t.tools {
		if tool.Name == params.Name {
			known = true
			break
		}
	}
	args, err := kiroToolArguments(params.Arguments)
	if !known || err != nil {
		writeMCP(w, req.ID, mcpToolText(fmt.Sprintf("tool %q cannot be called with these arguments", params.Name), true), nil)
		return
	}
	id, err := randomHex(12)
	if err != nil {
		writeMCP(w, req.ID, nil, &acpError{Code: -32603, Message: "internal error"})
		return
	}
	pc := &kiroPendingCall{
		call:   ToolCall{ID: "call_" + id, Type: "function", Function: CallFunc{Name: params.Name, Arguments: args}},
		result: make(chan kiroToolResult, 1),
	}
	select {
	case <-time.After(kiroNativeCallGrace):
	case <-t.ctx.Done():
	}
	select {
	case t.events <- kiroNativeEvent{call: pc}:
	case <-t.ctx.Done():
		writeMCP(w, req.ID, mcpToolText("the conversation ended before the tool ran", true), nil)
		return
	case <-r.Context().Done():
		return
	}
	select {
	case res := <-pc.result:
		writeMCP(w, req.ID, mcpToolText(res.text, false), nil)
	case <-t.ctx.Done():
		writeMCP(w, req.ID, mcpToolText("the conversation ended before the tool result arrived", true), nil)
	case <-r.Context().Done():
	}
}

func mcpToolText(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
		"isError": isError,
	}
}

func writeMCP(w http.ResponseWriter, id json.RawMessage, result any, rpcErr *acpError) {
	msg := map[string]any{"jsonrpc": "2.0"}
	if len(id) > 0 {
		msg["id"] = id
	} else {
		msg["id"] = nil
	}
	if rpcErr != nil {
		msg["error"] = rpcErr
	} else {
		msg["result"] = result
	}
	data, err := json.Marshal(msg)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// kiroNativeEnabled reports whether native tools are configured; the
// environment variable is an escape hatch to text emulation without a
// config edit.
func kiroNativeEnabled(cfg KiroConfig, getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv("KIRO_NATIVE_TOOLS"))) {
	case "0", "false", "no", "off":
		return false
	}
	return cfg.NativeTools == nil || *cfg.NativeTools
}

// kiroRenderNativeToolCalls writes past tool calls as plain notes. The
// emulation block format is avoided on purpose: a model with real tools that
// sees it in history may start writing calls as text.
func kiroRenderNativeToolCalls(calls []ToolCall) string {
	lines := make([]string, 0, len(calls))
	for _, c := range calls {
		lines = append(lines, fmt.Sprintf("[Called tool %s with arguments %s]", c.Function.Name, c.Function.Arguments))
	}
	return strings.Join(lines, "\n")
}

// kiroNativeSystem adds what tool_choice demands; the tools themselves reach
// the model through MCP, not the prompt.
func kiroNativeSystem(system string, set *kiroToolSet) string {
	if !set.required {
		return system
	}
	if strings.TrimSpace(system) == "" {
		system = kiroToolBasePrompt
	}
	if len(set.tools) == 1 {
		return system + fmt.Sprintf("\n\nYou must call the tool %q in this reply.", set.tools[0].Name)
	}
	return system + "\n\nYou must call at least one of your tools in this reply."
}

// RunNative serves one HTTP request's share of a native tool turn: it either
// resumes the parked turn the request's tool result belongs to, or starts a
// new one from the replayed transcript.
func (p *KiroProvider) RunNative(ctx context.Context, msgs []Message, turn kiroTurn, tools []CCTool, onDelta func(kiroDelta) error) (res kiroResult, err error) {
	began := time.Now()
	defer func() {
		res.timing.total = time.Since(began)
		p.stats.record(res, err, time.Now())
	}()
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return kiroResult{}, ctx.Err()
	}
	queue := time.Since(began)
	p.stats.active.Add(1)
	defer p.stats.active.Add(-1)
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	defer func() { err = p.timeoutError(err, parent, ctx) }()

	var timing kiroTiming
	t := p.native.resume(msgs)
	if t != nil {
		timing.warm = true
	} else {
		t, timing, err = p.native.begin(ctx, turn, tools)
		if err != nil {
			return kiroResult{timing: kiroTiming{queue: queue}}, err
		}
	}
	res, err = t.next(ctx, onDelta)
	ttft := res.timing.ttft
	res.timing = timing
	res.timing.queue, res.timing.ttft = queue, ttft
	return res, err
}
