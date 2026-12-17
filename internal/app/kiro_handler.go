package app

import (
	"bytes"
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
	// Kiro runs its own agent tools and cannot hand tool calls back to the
	// client, so accepting client tools would silently ignore them.
	if len(req.Tools) > 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "tools are not supported for kiro models")
		return
	}
	if req.N != nil && *req.N > 1 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "n > 1 is not supported for kiro models")
		return
	}
	prompt, err := kiroPromptFromMessages(req.Messages)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	log.Printf("%s model=%s stream=%t", colorize("[KIRO]", ansiBlue), sanitizeLogField(model), req.Stream)
	// Kiro reports credits, not tokens, so only the request count is real.
	defer usage.Record(0, 0, 0, 0)

	if req.Stream {
		includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		kiroStream(w, r, kiro, model, req.Model, prompt, cfg, includeUsage)
		return
	}
	kiroNonStream(w, r, kiro, model, req.Model, prompt, cfg)
}

func kiroStream(w http.ResponseWriter, r *http.Request, kiro *KiroProvider, model, clientModel, prompt string, cfg *Config, includeUsage bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "server_error", "streaming not supported")
		return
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

	stopReason, err := kiro.Run(r.Context(), model, prompt, func(d kiroDelta) error {
		start()
		delta := StreamDelta{Content: d.text}
		if d.reasoning {
			delta = StreamDelta{ReasoningContent: d.text}
		}
		writeSSE(w, flusher, chunk(delta, nil))
		return nil
	})
	if err != nil {
		if !started {
			writeKiroError(w, err)
			return
		}
		log.Printf("%s stream failed: %v", colorize("[KIRO]", ansiRed), err)
		writeSSEError(w, flusher, "kiro_stream_error", "kiro stream error")
		return
	}

	start()
	finish := kiroFinishReason(stopReason)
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
}

func kiroNonStream(w http.ResponseWriter, r *http.Request, kiro *KiroProvider, model, clientModel, prompt string, cfg *Config) {
	var text, reasoning strings.Builder
	stopReason, err := kiro.Run(r.Context(), model, prompt, func(d kiroDelta) error {
		if d.reasoning {
			reasoning.WriteString(d.text)
		} else {
			text.WriteString(d.text)
		}
		return nil
	})
	if err != nil {
		writeKiroError(w, err)
		return
	}
	msg := Message{Role: "assistant", Content: TextContent(text.String()), ReasoningContent: reasoning.String()}
	res := ChatResponse{
		ID:      genStreamID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   clientModel,
		Choices: []Choice{{Index: 0, Message: msg, FinishReason: kiroFinishReason(stopReason)}},
	}
	if cfg.Debug {
		raw, _ := json.Marshal(res)
		log.Printf("%s %s %s", colorize("[DEBUG]", ansiDim), colorize(">> response", ansiGreen), colorize(string(raw), ansiCyan))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(res)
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
