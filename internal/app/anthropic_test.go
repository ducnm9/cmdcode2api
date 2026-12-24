package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// anthropicCall sends body through the auth middleware and the handler to a
// fake upstream that answers with the given SSE events.
func anthropicCall(t *testing.T, body string, header http.Header, events ...string) (*httptest.ResponseRecorder, CCRequest, http.Header, *UsageTracker) {
	t.Helper()
	var got CCRequest
	var gotHeader http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode upstream request: %v", err)
		}
		for _, ev := range events {
			io.WriteString(w, "data: "+ev+"\n\n")
		}
	}))
	defer upstream.Close()
	t.Chdir(t.TempDir()) // usage.save writes to the working directory

	usage := &UsageTracker{}
	cfg := &Config{APIKey: "local-key"}
	handler := authMiddleware(cfg, nil)(handleAnthropicMessages(NewCCClient("cc", upstream.URL), nil, cfg, usage))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", strings.NewReader(body))
	req.Header.Set("X-Api-Key", "local-key")
	for k, v := range header {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, got, gotHeader, usage
}

func withCatalog(t *testing.T, models ...ModelInfo) {
	t.Helper()
	previous := getModelCatalog()
	setModelCatalog(models)
	t.Cleanup(func() { setModelCatalog(previous) })
}

type sseEvent struct {
	name string
	data map[string]any
}

func parseAnthropicSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, frame := range strings.Split(strings.TrimSpace(body), "\n\n") {
		name, data, ok := strings.Cut(frame, "\n")
		if !ok {
			t.Fatalf("malformed frame %q", frame)
		}
		ev := sseEvent{name: strings.TrimPrefix(name, "event: ")}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &ev.data); err != nil {
			t.Fatalf("frame %q: %v", frame, err)
		}
		if ev.data["type"] != ev.name {
			t.Fatalf("event name %q does not match type %v", ev.name, ev.data["type"])
		}
		out = append(out, ev)
	}
	return out
}

var anthropicToolTurn = []string{
	`{"type":"reasoning-delta","text":"think"}`,
	`{"type":"reasoning-end"}`,
	`{"type":"text-delta","text":"Hel"}`,
	`{"type":"text-delta","text":"lo"}`,
	`{"type":"tool-call","toolCallId":"t1","toolName":"Read","input":{"id":12345678901234567890}}`,
	`{"type":"tool-call","toolCallId":"t2","toolName":"Bash","input":{}}`,
	`{"type":"finish","finishReason":"tool-calls","totalUsage":{"inputTokens":100,"outputTokens":9,"inputTokenDetails":{"cacheReadTokens":60,"cacheWriteTokens":30}}}`,
}

func TestAnthropicStreamSequence(t *testing.T) {
	rec, _, _, usage := anthropicCall(t,
		`{"model":"claude-x","max_tokens":10,"stream":true,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`,
		nil, anthropicToolTurn...)
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q", ct)
	}
	events := parseAnthropicSSE(t, rec.Body.String())
	var names []string
	for _, ev := range events {
		name := strings.TrimPrefix(ev.name, "content_block_")
		if i, ok := ev.data["index"].(float64); ok {
			name += string(rune('0' + int(i)))
		}
		names = append(names, name)
	}
	want := "message_start start0 delta0 stop0 start1 delta1 delta1 stop1 start2 delta2 stop2 start3 delta3 stop3 message_delta message_stop"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	if !strings.Contains(rec.Body.String(), `"partial_json":"{\"id\":12345678901234567890}"`) {
		t.Fatalf("tool input was altered: %s", rec.Body.String())
	}
	final := events[len(events)-2].data
	if got := final["delta"].(map[string]any)["stop_reason"]; got != "tool_use" {
		t.Fatalf("stop_reason = %v", got)
	}
	wantUsage := map[string]any{"input_tokens": 10.0, "cache_read_input_tokens": 60.0, "cache_creation_input_tokens": 30.0, "output_tokens": 9.0}
	if !reflect.DeepEqual(final["usage"], wantUsage) {
		t.Fatalf("usage = %v", final["usage"])
	}
	if usage.TotalRequests.Load() != 1 || usage.PromptTokens.Load() != 100 {
		t.Fatalf("recorded requests=%d prompt=%d", usage.TotalRequests.Load(), usage.PromptTokens.Load())
	}
}

func TestAnthropicNonStream(t *testing.T) {
	const body = `{"model":"claude-x","max_tokens":10,%s"messages":[{"role":"user","content":"hi"}]}`
	decode := func(thinking string) anthropicResponse {
		rec, _, _, _ := anthropicCall(t, strings.Replace(body, "%s", thinking, 1), nil, anthropicToolTurn...)
		if rec.Code != 200 {
			t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
		}
		var out anthropicResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	kinds := func(r anthropicResponse) (out []string) {
		for _, b := range r.Content {
			out = append(out, b["type"].(string))
		}
		return out
	}

	out := decode(`"thinking":{"type":"adaptive"},`)
	if got := kinds(out); !reflect.DeepEqual(got, []string{"thinking", "text", "tool_use", "tool_use"}) {
		t.Fatalf("blocks = %v", got)
	}
	if out.Content[1]["text"] != "Hello" || *out.StopReason != "tool_use" || out.Usage.InputTokens != 10 || out.Model != "claude-x" {
		t.Fatalf("response = %+v", out)
	}
	for _, thinking := range []string{``, `"thinking":{"type":"adaptive","display":"omitted"},`} {
		if got := kinds(decode(thinking)); !reflect.DeepEqual(got, []string{"text", "tool_use", "tool_use"}) {
			t.Fatalf("thinking %q: blocks = %v", thinking, got)
		}
	}
}

func TestAnthropicStopReasons(t *testing.T) {
	for upstream, want := range map[string]string{"stop": "end_turn", "length": "max_tokens", "content-filter": "refusal"} {
		rec, _, _, _ := anthropicCall(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil,
			`{"type":"finish","finishReason":"`+upstream+`"}`)
		if !strings.Contains(rec.Body.String(), `"stop_reason":"`+want+`"`) || !strings.Contains(rec.Body.String(), `"content":[]`) {
			t.Fatalf("%s: %s", upstream, rec.Body.String())
		}
	}
}

func TestAnthropicRequestConversion(t *testing.T) {
	body := `{"model":"claude-x","max_tokens":77,"temperature":0,
	 "system":[{"type":"text","text":"A","cache_control":{"type":"ephemeral"}},{"type":"text","text":"B"}],
	 "tools":[{"name":"Read","description":"d","input_schema":{"type":"object"}},{"type":"custom","name":"Bash","input_schema":{"type":"object"}}],
	 "tool_choice":{"type":"tool","name":"Read"},
	 "messages":[
	  {"role":"user","content":"q"},
	  {"role":"assistant","content":[{"type":"thinking","thinking":"r","signature":"s"},{"type":"redacted_thinking","data":"x"},{"type":"text","text":"ok"},{"type":"tool_use","id":"t1","name":"Read","input":{"n":12345678901234567890}},{"type":"tool_use","id":"t2","name":"Bash","input":{}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"out"},{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":[{"type":"text","text":"boom"}]},{"type":"text","text":"next"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]},
	  {"role":"system","content":"remember"},
	  {"role":"system","content":[]}
	 ]}`
	rec, got, _, _ := anthropicCall(t, body, nil, `{"type":"finish","finishReason":"stop"}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	p := got.Params
	if p.System != "A\n\nB" || p.MaxTokens != 77 || p.Temperature == nil || *p.Temperature != 0 {
		t.Fatalf("params = %+v", p)
	}
	if len(p.Tools) != 1 || p.Tools[0].Name != "Read" {
		t.Fatalf("tools = %+v", p.Tools)
	}
	raw, _ := json.Marshal(p.Messages)
	want := `[{"role":"user","content":[{"type":"text","text":"q"}]},` +
		`{"role":"assistant","content":[{"type":"reasoning","text":"r"},{"type":"text","text":"ok"},{"type":"tool-call","toolCallId":"t1","toolName":"Read","input":{"n":12345678901234567890}},{"type":"tool-call","toolCallId":"t2","toolName":"Bash","input":{}}]},` +
		`{"role":"tool","content":[{"type":"tool-result","toolCallId":"t1","toolName":"Read","output":{"type":"text","value":"out"}}]},` +
		`{"role":"tool","content":[{"type":"tool-result","toolCallId":"t2","toolName":"Bash","output":{"type":"text","value":"[tool execution failed]\nboom"}}]},` +
		`{"role":"user","content":[{"type":"text","text":"next"},{"type":"image","image":"data:image/png;base64,QUJD","mimeType":"image/png"}]},` +
		`{"role":"user","content":[{"type":"text","text":"\u003csystem-reminder\u003e\nremember\n\u003c/system-reminder\u003e"}]}]`
	if string(raw) != want {
		t.Fatalf("messages:\n got %s\nwant %s", raw, want)
	}
}

func TestAnthropicRejectsUnsupportedInput(t *testing.T) {
	user := func(block string) string {
		return `{"model":"m","messages":[{"role":"user","content":[` + block + `]}]}`
	}
	for name, tc := range map[string]struct{ body, want string }{
		"no model":    {`{"messages":[{"role":"user","content":"x"}]}`, "model"},
		"no messages": {`{"model":"m"}`, "messages"},
		"bad json":    {`{`, "bad request body"},
		"server tool": {`{"model":"m","tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"x"}]}`, "Input tag 'web_search_20250305'"},
		"image url":   {user(`{"type":"image","source":{"type":"url","url":"https://x/y.png"}}`), "base64"},
		"pdf":         {user(`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"QQ=="}}`), "plain-text document"},
		"unknown":     {user(`{"type":"container_upload"}`), "container_upload"},
		"orphan tool": {user(`{"type":"tool_result","tool_use_id":"nope","content":"x"}`), "nope"},
		"bad role":    {`{"model":"m","messages":[{"role":"tool","content":"x"}]}`, "unexpected role"},
	} {
		t.Run(name, func(t *testing.T) {
			rec, _, _, _ := anthropicCall(t, tc.body, nil)
			assertAnthropicError(t, rec, 400, "invalid_request_error", tc.want)
		})
	}
}

func assertAnthropicError(t *testing.T, rec *httptest.ResponseRecorder, status int, typ, contains string) {
	t.Helper()
	var out struct {
		Type  string
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %s: %v", rec.Body.String(), err)
	}
	if rec.Code != status || out.Type != "error" || out.Error.Type != typ || !strings.Contains(out.Error.Message, contains) {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func TestAnthropicBrokenUpstreamStream(t *testing.T) {
	const msgs = `"messages":[{"role":"user","content":"hi"}]}`
	partial := `{"type":"text-delta","text":"par"}`
	rec, _, _, _ := anthropicCall(t, `{"model":"m",`+msgs, nil, partial)
	assertAnthropicError(t, rec, 502, "api_error", "before a finish event")

	rec, _, _, _ = anthropicCall(t, `{"model":"m","stream":true,`+msgs, nil, partial, `{"type":"error","error":"boom"}`)
	events := parseAnthropicSSE(t, rec.Body.String())
	if last := events[len(events)-1]; last.name != "error" {
		t.Fatalf("last event = %+v", last)
	}
	if strings.Contains(rec.Body.String(), "message_stop") {
		t.Fatal("a failed stream must not look complete")
	}
}

func TestAnthropicUpstreamErrorShape(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"slow down"}}`)
	}))
	defer upstream.Close()
	rec := httptest.NewRecorder()
	handleAnthropicMessages(NewCCClient("cc", upstream.URL), nil, &Config{}, &UsageTracker{}).ServeHTTP(rec,
		httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))
	assertAnthropicError(t, rec, 429, "rate_limit_error", "slow down")
	if rec.Header().Get("Retry-After") != "7" {
		t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
	}
}

func TestAnthropicNoAccountsIsNotRetried(t *testing.T) {
	rec := httptest.NewRecorder()
	handleAnthropicMessages(NewCCClientWithPool(NewAccountPool(nil), "http://unused"), nil, &Config{}, &UsageTracker{}).ServeHTTP(rec,
		httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))
	assertAnthropicError(t, rec, 503, "api_error", "no enabled")
	if rec.Header().Get("x-should-retry") != "false" {
		t.Fatal("missing x-should-retry: false")
	}
}

func TestAnthropicAuth(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	finish := `{"type":"finish","finishReason":"stop"}`
	for name, tc := range map[string]struct {
		header http.Header
		ok     bool
	}{
		"x-api-key":              {nil, true},
		"bearer":                 {http.Header{"X-Api-Key": nil, "Authorization": {"Bearer local-key"}}, true},
		"foreign bearer and key": {http.Header{"Authorization": {"Bearer other"}}, true},
		"wrong key":              {http.Header{"X-Api-Key": {"nope"}}, false},
		"none":                   {http.Header{"X-Api-Key": nil}, false},
	} {
		t.Run(name, func(t *testing.T) {
			rec, _, _, _ := anthropicCall(t, body, tc.header, finish)
			if tc.ok {
				if rec.Code != 200 {
					t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
				}
				return
			}
			assertAnthropicError(t, rec, 401, "authentication_error", "")
		})
	}
}

func TestAnthropicSessionAffinity(t *testing.T) {
	const session = "0b0f2f5e-6b8e-4d0e-9d55-0a4b8b0f4c11"
	send := func(h http.Header) string {
		_, _, got, _ := anthropicCall(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, h, `{"type":"finish","finishReason":"stop"}`)
		return got.Get("X-Session-Id")
	}
	main := send(http.Header{"X-Claude-Code-Session-Id": {session}})
	agent := send(http.Header{"X-Claude-Code-Session-Id": {session}, "X-Claude-Code-Agent-Id": {"a1"}})
	if main != session {
		t.Fatalf("main session = %q", main)
	}
	if agent == main || !isUUID(agent) {
		t.Fatalf("agent session = %q", agent)
	}
}

func TestAnthropicEffort(t *testing.T) {
	withCatalog(t,
		ModelInfo{ID: "p/full", ReasoningEfforts: []string{"off", "low", "high", "max"}},
		ModelInfo{ID: "p/high", ReasoningEfforts: []string{"high"}},
		ModelInfo{ID: "p/none"})
	for _, tc := range []struct{ model, effort, thinking, want string }{
		{"p/full", "max", "adaptive", "max"},
		{"p/full", "xhigh", "adaptive", "high"},
		{"p/full", "high", "disabled", "off"},
		{"p/full", "", "adaptive", ""},
		{"p/full", "bogus", "", ""},
		{"p/high", "low", "", ""},
		{"p/high", "high", "disabled", ""},
		{"p/none", "high", "adaptive", ""},
		{"unlisted", "high", "adaptive", "high"},
	} {
		req := &anthropicRequest{OutputConfig: &anthropicOutputConfig{Effort: tc.effort}, Thinking: &anthropicThinking{Type: tc.thinking}}
		if got := anthropicEffort(req, tc.model); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}

func TestAnthropicModelResolutionAndExposure(t *testing.T) {
	withCatalog(t, ModelInfo{ID: "anthropic/claude-haiku-4-5"})
	if got := resolveAnthropicModel("claude-haiku-4-5-20251001"); got != "claude-haiku-4-5" {
		t.Fatalf("resolved = %q", got)
	}
	// A bare ID must not slip past an exclusion written with the prefix.
	rec := httptest.NewRecorder()
	handleAnthropicMessages(&CCClient{}, nil, &Config{ExcludeModels: []string{"anthropic/"}}, &UsageTracker{}).ServeHTTP(rec,
		httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"hi"}]}`)))
	assertAnthropicError(t, rec, 404, "not_found_error", "not available")
}

func TestAnthropicStreamPingsWhileUpstreamIsSilent(t *testing.T) {
	previous := anthropicPingInterval
	anthropicPingInterval = 5 * time.Millisecond
	defer func() { anthropicPingInterval = previous }()

	reader, writer := io.Pipe()
	go func() {
		io.WriteString(writer, "data: {\"type\":\"text-delta\",\"text\":\"a\"}\n\n")
		time.Sleep(60 * time.Millisecond)
		io.WriteString(writer, "data: {\"type\":\"finish\",\"finishReason\":\"stop\"}\n\n")
		writer.Close()
	}()
	rec := httptest.NewRecorder()
	anthropicStream(rec, &http.Response{Body: reader}, &anthropicRequest{Model: "m"}, &UsageTracker{}, &Config{})
	events := parseAnthropicSSE(t, rec.Body.String())
	if !strings.Contains(rec.Body.String(), "event: ping") {
		t.Fatal("no ping during upstream silence")
	}
	if events[0].name != "message_start" {
		t.Fatalf("first event = %s", events[0].name)
	}
}

func TestModelsListCarriesAnthropicFields(t *testing.T) {
	withCatalog(t, ModelInfo{ID: "anthropic/claude-x", Object: "model", Name: "Claude X"})
	rec := httptest.NewRecorder()
	handleModelsWithPool(&Config{}, NewAccountPool(nil), nil)(rec, httptest.NewRequest(http.MethodGet, "/v1/models?limit=1000", nil))
	for _, want := range []string{`"object":"list"`, `"id":"anthropic/claude-x"`, `"name":"Claude X"`, `"type":"model"`, `"display_name":"Claude X"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing %s in %s", want, rec.Body.String())
		}
	}
}
