package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// kiroDispatch routes kiro/* chat requests to the Kiro provider and passes
// everything else, body intact, to the Command Code handler. Wrapping keeps
// the Command Code path byte-for-byte unchanged while Kiro is a PoC.
func kiroDispatch(kiro *KiroProvider, cfg *Config, usage *UsageTracker, next http.HandlerFunc) http.HandlerFunc {
	if kiro == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxChatRequestBytes)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "bad request body: "+err.Error())
			return
		}
		var peek struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &peek) != nil || !kiro.Owns(peek.Model) {
			r.Body = io.NopCloser(bytes.NewReader(body))
			next(w, r)
			return
		}
		var req ChatRequest
		if err := json.Unmarshal(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "bad request body: "+err.Error())
			return
		}
		handleKiroChat(w, r, kiro, &req, cfg, usage.RecorderFor(nil, clientKeyIDFrom(r.Context())))
		if err := usage.save(); err != nil {
			log.Printf("%s save usage failed: %v", colorize("[ERROR]", ansiRed), err)
		}
	}
}

func handleKiroChat(w http.ResponseWriter, r *http.Request, kiro *KiroProvider, req *ChatRequest, cfg *Config, usage usageRecorder) {
	model, ok := kiro.upstreamModel(req.Model)
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", fmt.Sprintf("model %q is not available", req.Model))
		return
	}
	if len(req.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "messages is required")
		return
	}
	tools, err := kiroResolveTools(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if req.N != nil && *req.N > 1 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "n > 1 is not supported for kiro models")
		return
	}
	// A listener that cannot start degrades to text emulation rather than
	// failing every tool request.
	native := tools.active() && kiro.native != nil && kiro.native.start() == nil
	render := kiroRenderToolCalls
	if native {
		render = kiroRenderNativeToolCalls
	}
	system, prompt, err := kiroPromptFromMessagesWith(req.Messages, render)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	// The server's WriteTimeout (600s) would cut the connection silently
	// before a longer Kiro limit fires. Give this response the Kiro limit
	// plus room for queueing and the final chunk, so a slow turn ends with
	// the gateway's own kiro_timeout error instead. A writer that cannot
	// extend its deadline keeps the server default.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(kiro.timeout + kiroWriteDeadlineSlack))

	// Kiro reports credits, not tokens, so only the request count is real;
	// credits are logged per turn instead.
	defer usage.Record(0, 0, 0, 0)

	var run kiroRunFunc
	filter := tools // text emulation parses the reply for a tool block
	if native {
		filter = nil
		turn := kiroTurn{model: model, system: kiroNativeSystem(system, tools), prompt: prompt, mcpTools: true}
		run = func(ctx context.Context, onDelta func(kiroDelta) error) (kiroResult, error) {
			return kiro.RunNative(ctx, req.Messages, turn, tools.tools, onDelta)
		}
	} else {
		turn := kiroTurn{model: model, system: kiroSystemWithTools(system, tools), prompt: prompt}
		run = func(ctx context.Context, onDelta func(kiroDelta) error) (kiroResult, error) {
			return kiro.Run(ctx, turn, onDelta)
		}
	}

	var res kiroResult
	if req.Stream {
		includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		res = kiroStream(w, r, run, filter, req.Model, cfg, includeUsage)
	} else {
		res = kiroNonStream(w, r, run, filter, req.Model, cfg)
	}
	log.Printf("%s model=%s stream=%t tools=%d native=%t tool_calls=%d stop=%s credits=%.4f %s", colorize("[KIRO]", ansiBlue),
		sanitizeLogField(model), req.Stream, len(req.Tools), native, res.toolCalls, sanitizeLogField(res.stopReason), res.credits, res.timing)
	if tools != nil && tools.required && res.toolCalls == 0 && res.stopReason != "" {
		log.Printf("%s tool_choice required a tool call but the reply had none", colorize("[KIRO]", ansiYellow))
	}
}

// kiroRunFunc runs one HTTP request's share of a Kiro turn.
type kiroRunFunc func(ctx context.Context, onDelta func(kiroDelta) error) (kiroResult, error)

func kiroStream(w http.ResponseWriter, r *http.Request, run kiroRunFunc, tools *kiroToolSet, clientModel string, cfg *Config, includeUsage bool) kiroResult {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "server_error", "streaming not supported")
		return kiroResult{}
	}
	streamID := genStreamID()
	created := time.Now().Unix()
	started := false
	chunk := func(delta StreamDelta, finish *string) ChatStreamChunk {
		return ChatStreamChunk{
			ID: streamID, Object: "chat.completion.chunk", Created: created, Model: clientModel,
			Choices: []StreamChoice{{Index: 0, Delta: delta, FinishReason: finish}},
		}
	}
	// Headers go out with the first delta, not before: until then a failure
	// can still be a proper HTTP error instead of an in-band SSE error.
	start := func() {
		if started {
			return
		}
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		writeSSE(w, flusher, chunk(StreamDelta{Role: "assistant"}, nil))
	}

	var filter kiroToolFilter
	res, err := run(r.Context(), func(d kiroDelta) error {
		if d.reasoning {
			start()
			writeSSE(w, flusher, chunk(StreamDelta{ReasoningContent: d.text}, nil))
			return nil
		}
		text := d.text
		if tools.active() {
			text = filter.Push(text)
		}
		if text == "" {
			return nil
		}
		start()
		writeSSE(w, flusher, chunk(StreamDelta{Content: text}, nil))
		return nil
	})
	if err != nil {
		if !started {
			writeKiroError(w, err)
			return res
		}
		log.Printf("%s stream failed: %v", colorize("[KIRO]", ansiRed), err)
		var upstreamErr *upstreamAPIError
		if errors.As(err, &upstreamErr) {
			// Gateway-written messages (timeouts, quota) are safe to show.
			writeSSEError(w, flusher, upstreamErr.Code, upstreamErr.Message)
			return res
		}
		writeSSEError(w, flusher, "kiro_stream_error", "kiro stream error")
		return res
	}

	start()
	finish := kiroFinishReason(res.stopReason)
	if tools.active() {
		rest, calls := filter.Finish(tools)
		if rest != "" {
			writeSSE(w, flusher, chunk(StreamDelta{Content: rest}, nil))
		}
		for i, c := range calls {
			fn := c.Function
			writeSSE(w, flusher, chunk(StreamDelta{ToolCalls: []StreamToolCall{{Index: i, ID: c.ID, Type: c.Type, Function: &fn}}}, nil))
		}
		if len(calls) > 0 {
			res.toolCalls = len(calls)
			finish = "tool_calls"
		}
	}
	for i, c := range res.nativeCalls {
		fn := c.Function
		writeSSE(w, flusher, chunk(StreamDelta{ToolCalls: []StreamToolCall{{Index: i, ID: c.ID, Type: c.Type, Function: &fn}}}, nil))
		finish = "tool_calls"
	}
	writeSSE(w, flusher, chunk(StreamDelta{}, &finish))
	if includeUsage {
		writeSSE(w, flusher, ChatStreamChunk{
			ID: streamID, Object: "chat.completion.chunk", Created: created, Model: clientModel,
			Choices: []StreamChoice{}, Usage: &Usage{},
		})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
	if cfg.Debug {
		log.Printf("%s %s", colorize("[DEBUG]", ansiDim), colorize(">> [DONE]", ansiGreen))
	}
	return res
}

func kiroNonStream(w http.ResponseWriter, r *http.Request, run kiroRunFunc, tools *kiroToolSet, clientModel string, cfg *Config) kiroResult {
	var text, reasoning strings.Builder
	res, err := run(r.Context(), func(d kiroDelta) error {
		if d.reasoning {
			reasoning.WriteString(d.text)
		} else {
			text.WriteString(d.text)
		}
		return nil
	})
	if err != nil {
		writeKiroError(w, err)
		return res
	}
	content := text.String()
	finish := kiroFinishReason(res.stopReason)
	var calls []ToolCall
	if tools.active() {
		var filter kiroToolFilter
		head := filter.Push(content)
		rest, parsed := filter.Finish(tools)
		content, calls = head+rest, parsed
		if len(calls) > 0 {
			res.toolCalls = len(calls)
			finish = "tool_calls"
		}
	}
	if len(res.nativeCalls) > 0 {
		calls = res.nativeCalls
		finish = "tool_calls"
	}
	msg := Message{Role: "assistant", Content: TextContent(content), ReasoningContent: reasoning.String(), ToolCalls: calls}
	if content == "" && len(calls) > 0 {
		msg.Content = MessageContent{} // OpenAI sends null content beside tool calls
	}
	out := ChatResponse{
		ID:      genStreamID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   clientModel,
		Choices: []Choice{{Index: 0, Message: msg, FinishReason: finish}},
	}
	if cfg.Debug {
		raw, _ := json.Marshal(out)
		log.Printf("%s %s %s", colorize("[DEBUG]", ansiDim), colorize(">> response", ansiGreen), colorize(string(raw), ansiCyan))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
	return res
}

func writeKiroError(w http.ResponseWriter, err error) {
	var upstreamErr *upstreamAPIError
	if errors.As(err, &upstreamErr) {
		log.Printf("%s request failed: %v", colorize("[KIRO]", ansiRed), upstreamErr)
		writeErrorWithCode(w, upstreamErr.Status, upstreamErr.Type, upstreamErr.Code, upstreamErr.Message)
		return
	}
	log.Printf("%s request failed: %v", colorize("[KIRO]", ansiRed), err)
	writeErrorWithCode(w, http.StatusBadGateway, "server_error", "kiro_error", "kiro request failed")
}
