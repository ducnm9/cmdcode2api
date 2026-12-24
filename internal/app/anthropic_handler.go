package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const anthropicMessagesPath = "/v1/messages"

// anthropicPingInterval keeps the stream alive while the upstream is silent.
// Tool calls are held back until the upstream finish event, so a long tool
// input otherwise sends nothing and trips the client's idle timeout.
var anthropicPingInterval = 10 * time.Second

func handleAnthropicMessages(cc *CCClient, kiro *KiroProvider, cfg *Config, usage *UsageTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxChatRequestBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeAnthropicError(w, http.StatusRequestEntityTooLarge, "request body is too large")
				return
			}
			writeAnthropicError(w, http.StatusBadRequest, "bad request body: "+err.Error())
			return
		}
		if cfg.Debug {
			log.Printf("%s %s %s", colorize("[DEBUG]", ansiDim), colorize(">> body", ansiGreen), colorize(string(body), ansiCyan))
		}
		var req anthropicRequest
		if err := json.Unmarshal(body, &req); err != nil {
			writeAnthropicError(w, http.StatusBadRequest, "bad request body: "+err.Error())
			return
		}
		if req.Model == "" {
			writeAnthropicError(w, http.StatusBadRequest, "model: Field required")
			return
		}
		if len(req.Messages) == 0 {
			writeAnthropicError(w, http.StatusBadRequest, "messages: at least one message is required")
			return
		}
		if kiro.Owns(req.Model) {
			writeAnthropicError(w, http.StatusBadRequest, fmt.Sprintf("model %q is only available on /v1/chat/completions", req.Model))
			return
		}
		chat, err := anthropicToChat(&req)
		if err != nil {
			writeAnthropicError(w, http.StatusBadRequest, err.Error())
			return
		}
		// Claude clients send bare IDs (claude-...), so the resolved ID has to
		// pass as well or an "anthropic/..." exclusion would be bypassed.
		if !cfg.IsModelExposed(chat.Model) || !cfg.IsModelExposed(resolveModelName(chat.Model)) {
			writeAnthropicError(w, http.StatusNotFound, fmt.Sprintf("model %q is not available", req.Model))
			return
		}

		ctx := r.Context()
		if zdr := strings.TrimSpace(r.Header.Get("X-Cmd-Zdr")); zdr != "" {
			ctx = withCmdZdr(ctx, zdr)
		}
		if sid := strings.TrimSpace(r.Header.Get("X-Session-Id")); sid != "" {
			ctx = withSessionID(ctx, sid)
		}
		chat.PromptCacheKey = anthropicSessionKey(r.Header)

		resp, acct, err := cc.Send(ctx, chat)
		if err != nil {
			writeAnthropicSendError(w, err)
			return
		}
		recorder := usage.RecorderFor(acct, clientKeyIDFrom(r.Context()))
		if req.Stream {
			anthropicStream(w, resp, &req, recorder, cfg)
		} else {
			anthropicNonStream(w, resp, &req, recorder, cfg)
		}
		if err := usage.save(); err != nil {
			log.Printf("%s save usage failed: %v", colorize("[ERROR]", ansiRed), err)
		}
	}
}

// ====================== response model ======================

type anthropicResponse struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []map[string]any `json:"content"`
	StopReason   *string          `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        anthropicUsage   `json:"usage"`
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
}

func newAnthropicResponse(model string) (anthropicResponse, error) {
	id, err := randomHex(12)
	if err != nil {
		return anthropicResponse{}, err
	}
	return anthropicResponse{
		ID: "msg_" + id, Type: "message", Role: "assistant", Model: model,
		Content: []map[string]any{},
	}, nil
}

// anthropicUsageFrom splits the upstream prompt total. Command Code's
// inputTokens includes cached tokens, while Anthropic's input_tokens counts
// only the uncached remainder.
func anthropicUsageFrom(n *ccEventNormalizer) anthropicUsage {
	prompt, completion, cacheRead, cacheWrite := n.Usage()
	return anthropicUsage{
		InputTokens:              max(prompt-cacheRead-cacheWrite, 0),
		CacheCreationInputTokens: cacheWrite,
		CacheReadInputTokens:     cacheRead,
		OutputTokens:             completion,
	}
}

func anthropicStopReason(finish string) string {
	switch finish {
	case "tool_calls":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

// ====================== upstream events -> content blocks ======================

// anthropicSink receives one response as a sequence of content blocks.
type anthropicSink interface {
	delta(kind, text string) // kind is "text" or "thinking"
	endBlock()
	toolUse(call ToolCall)
	finish(stopReason string, usage anthropicUsage)
}

// consumeAnthropic feeds the upstream stream into sink. A nil error means the
// sink received exactly one finish.
func consumeAnthropic(resp *http.Response, n *ccEventNormalizer, thinking bool, cfg *Config, sink anthropicSink) error {
	finished := false
	endKind, err := parseStreamEvents(resp, func(ev CCStreamEvent) error {
		if cfg.Debug {
			raw, _ := json.Marshal(ev)
			log.Printf("%s %s event type=%s raw=%s", colorize("[DEBUG]", ansiDim), colorize("<< cc", ansiCyan), ev.Type, colorize(string(raw), ansiCyan))
		}
		events, err := n.Consume(ev)
		if err != nil || finished {
			return err
		}
		calls := 0
		for _, event := range events {
			switch event.kind {
			case normalizedText:
				if event.text != "" {
					sink.delta("text", event.text)
				}
			case normalizedReasoning:
				if thinking && event.text != "" {
					sink.delta("thinking", event.text)
				}
			case normalizedTextEnd, normalizedReasoningEnd:
				sink.endBlock()
			case normalizedToolCall:
				// The normalizer has validated and deduplicated the calls and
				// releases them together with the finish event.
				calls++
				sink.toolUse(*event.toolCall)
			case normalizedFinish:
				if event.finishReason == "tool_calls" && calls == 0 {
					return fmt.Errorf("finish reason tool_calls contained no valid tool calls")
				}
				finished = true
				reason := resolveFinishReason(event.finishReason, calls > 0, event.truncated)
				sink.finish(anthropicStopReason(reason), anthropicUsageFrom(n))
			}
		}
		return nil
	})
	switch {
	case finished:
		// The answer is already complete; a broken tail cannot change it.
		return nil
	case err != nil:
		return fmt.Errorf("upstream stream error: %w", err)
	case endKind == streamEndDone:
		return errors.New("upstream sent [DONE] before a finish event")
	default:
		return errors.New("upstream connection closed before a finish event")
	}
}

// ====================== non-streaming ======================

type anthropicCollector struct {
	resp *anthropicResponse
	kind string // kind of the open block, "" when none
	text strings.Builder
}

func (c *anthropicCollector) delta(kind, text string) {
	if c.kind != kind {
		c.endBlock()
		c.kind = kind
	}
	c.text.WriteString(text)
}

func (c *anthropicCollector) endBlock() {
	if c.kind == "" {
		return
	}
	block := anthropicEmptyBlock(c.kind)
	block[c.kind] = c.text.String()
	c.resp.Content = append(c.resp.Content, block)
	c.kind = ""
	c.text.Reset()
}

func (c *anthropicCollector) toolUse(call ToolCall) {
	c.endBlock()
	c.resp.Content = append(c.resp.Content, map[string]any{
		"type": "tool_use", "id": call.ID, "name": call.Function.Name,
		"input": json.RawMessage(call.Function.Arguments),
	})
}

func (c *anthropicCollector) finish(stopReason string, usage anthropicUsage) {
	c.endBlock()
	c.resp.StopReason = &stopReason
	c.resp.Usage = usage
}

func anthropicEmptyBlock(kind string) map[string]any {
	block := map[string]any{"type": kind, kind: ""}
	if kind == "thinking" {
		// The upstream exposes no signature. The field is required by the
		// schema, so it is present but honestly empty.
		block["signature"] = ""
	}
	return block
}

func anthropicNonStream(w http.ResponseWriter, resp *http.Response, req *anthropicRequest, usage usageRecorder, cfg *Config) {
	normalizer := newCCEventNormalizer()
	defer func() { usage.Record(normalizer.Usage()) }()

	out, err := newAnthropicResponse(req.Model)
	if err != nil {
		resp.Body.Close()
		writeAnthropicError(w, http.StatusInternalServerError, "could not create a message id")
		return
	}
	if err := consumeAnthropic(resp, normalizer, req.wantsThinking(), cfg, &anthropicCollector{resp: &out}); err != nil {
		log.Printf("%s non-stream parse failed: %v", colorize("[ERROR]", ansiRed), err)
		writeAnthropicError(w, http.StatusBadGateway, err.Error())
		return
	}
	// Cache-write counts can trail the finish event.
	out.Usage = anthropicUsageFrom(normalizer)
	if cfg.Debug {
		raw, _ := json.Marshal(out)
		log.Printf("%s %s %s", colorize("[DEBUG]", ansiDim), colorize(">> response", ansiGreen), colorize(string(raw), ansiCyan))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// ====================== streaming ======================

// anthropicStreamWriter emits the Messages API event sequence. The mutex
// serializes the keep-alive goroutine with the event writer: ResponseWriter is
// not safe for concurrent use.
type anthropicStreamWriter struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
	index   int    // index of the open block, or of the next one
	kind    string // kind of the open block, "" when none
	closed  bool   // a terminal event was sent; guarded by mu
}

func (s *anthropicStreamWriter) send(event string, payload map[string]any) {
	payload["type"] = event
	data, _ := json.Marshal(payload)
	if debugMode {
		log.Printf("%s %s %s", colorize("[DEBUG]", ansiDim), colorize(">> sse", ansiGreen), colorize(string(data), ansiCyan))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		// A ping can be due while the upstream body drains after the finish.
		return
	}
	s.closed = event == "message_stop" || event == "error"
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	s.flusher.Flush()
}

func (s *anthropicStreamWriter) startBlock(kind string, block map[string]any) {
	s.endBlock()
	s.kind = kind
	s.send("content_block_start", map[string]any{"index": s.index, "content_block": block})
}

func (s *anthropicStreamWriter) sendDelta(delta map[string]any) {
	s.send("content_block_delta", map[string]any{"index": s.index, "delta": delta})
}

func (s *anthropicStreamWriter) delta(kind, text string) {
	if s.kind != kind {
		s.startBlock(kind, anthropicEmptyBlock(kind))
	}
	s.sendDelta(map[string]any{"type": kind + "_delta", kind: text})
}

func (s *anthropicStreamWriter) endBlock() {
	if s.kind == "" {
		return
	}
	s.send("content_block_stop", map[string]any{"index": s.index})
	s.kind = ""
	s.index++
}

func (s *anthropicStreamWriter) toolUse(call ToolCall) {
	s.startBlock("tool_use", map[string]any{
		"type": "tool_use", "id": call.ID, "name": call.Function.Name, "input": map[string]any{},
	})
	s.sendDelta(map[string]any{"type": "input_json_delta", "partial_json": call.Function.Arguments})
	s.endBlock()
}

func (s *anthropicStreamWriter) finish(stopReason string, usage anthropicUsage) {
	s.endBlock()
	s.send("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		// message_start goes out before the upstream reports any usage, so the
		// final event carries every counter, not just output_tokens.
		"usage": usage,
	})
	s.send("message_stop", map[string]any{})
}

// keepAlive sends pings until the returned stop function is called. stop waits
// for the goroutine, so nothing touches the ResponseWriter after the handler
// returns.
func (s *anthropicStreamWriter) keepAlive(interval time.Duration) (stop func()) {
	quit := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-quit:
				return
			case <-ticker.C:
				s.send("ping", map[string]any{})
			}
		}
	}()
	return func() {
		close(quit)
		<-exited
	}
}

func anthropicStream(w http.ResponseWriter, resp *http.Response, req *anthropicRequest, usage usageRecorder, cfg *Config) {
	normalizer := newCCEventNormalizer()
	defer func() { usage.Record(normalizer.Usage()) }()

	flusher, ok := w.(http.Flusher)
	if !ok {
		resp.Body.Close()
		writeAnthropicError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	start, err := newAnthropicResponse(req.Model)
	if err != nil {
		resp.Body.Close()
		writeAnthropicError(w, http.StatusInternalServerError, "could not create a message id")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	stream := &anthropicStreamWriter{w: w, flusher: flusher}
	stream.send("message_start", map[string]any{"message": start})
	stop := stream.keepAlive(anthropicPingInterval)
	defer stop()

	if err := consumeAnthropic(resp, normalizer, req.wantsThinking(), cfg, stream); err != nil {
		log.Printf("%s stream parse failed: %v", colorize("[ERROR]", ansiRed), err)
		stream.send("error", map[string]any{
			"error": map[string]any{"type": "api_error", "message": err.Error()},
		})
	}
}

// ====================== errors ======================

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "billing_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusGatewayTimeout:
		return "timeout_error"
	case 529:
		return "overloaded_error"
	}
	if status >= http.StatusInternalServerError {
		return "api_error"
	}
	return "invalid_request_error"
}

func writeAnthropicError(w http.ResponseWriter, status int, msg string) {
	typ := anthropicErrorType(status)
	if debugMode {
		log.Printf("%s %s %d %s: %s", colorize("[DEBUG]", ansiDim), colorize(">> error", ansiRed), status, typ, msg)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

func writeAnthropicSendError(w http.ResponseWriter, err error) {
	var invalid *invalidRequestError
	if errors.As(err, &invalid) {
		writeAnthropicError(w, http.StatusBadRequest, invalid.Error())
		return
	}
	log.Printf("%s cc request failed: %v", colorize("[ERROR]", ansiRed), err)
	var upstreamErr *upstreamAPIError
	if errors.As(err, &upstreamErr) {
		if upstreamErr.RetryAfter != "" {
			w.Header().Set("Retry-After", upstreamErr.RetryAfter)
		}
		if upstreamErr.RequestID != "" {
			w.Header().Set("request-id", upstreamErr.RequestID)
		}
		if upstreamErr.Code == "no_accounts" || upstreamErr.Code == "quota_paused" {
			// Only the operator can fix these. Without this header Claude Code
			// retries a 503 silently for minutes before showing the message.
			w.Header().Set("x-should-retry", "false")
		}
		writeAnthropicError(w, upstreamErr.Status, upstreamErr.Message)
		return
	}
	writeAnthropicError(w, http.StatusBadGateway, "upstream error: "+err.Error())
}
