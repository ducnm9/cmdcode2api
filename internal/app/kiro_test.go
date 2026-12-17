package app

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestKiroHelperProcess is not a real test: it is a fake `kiro-cli acp`
// launched by the provider under test. It speaks just enough ACP to exercise
// the gateway, including a permission request the gateway must reject.
func TestKiroHelperProcess(t *testing.T) {
	if os.Getenv("GO_KIRO_HELPER") != "1" {
		return
	}
	defer os.Exit(0)
	mode := os.Getenv("GO_KIRO_MODE")
	var model string
	for i, a := range os.Args {
		if a == "--model" && i+1 < len(os.Args) {
			model = os.Args[i+1]
		}
	}

	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		data, _ := json.Marshal(v)
		out.Write(data)
		out.WriteByte('\n')
		out.Flush()
	}
	update := func(kind, text string) {
		send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
			"sessionId": "s1",
			"update":    map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}},
		}})
	}
	read := func() map[string]any {
		line, err := in.ReadString('\n')
		if err != nil {
			os.Exit(0)
		}
		var m map[string]any
		json.Unmarshal([]byte(line), &m)
		return m
	}

	for {
		msg := read()
		id := msg["id"]
		switch msg["method"] {
		case "initialize":
			fmt.Fprintln(out, "not json: startup noise the client must skip")
			send(map[string]any{"jsonrpc": "2.0", "method": "_kiro/noise", "params": map[string]any{}})
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			if mode == "auth" {
				send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32000, "message": "Authentication required. Not logged in."}})
				continue
			}
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "s1"}})
		case "session/prompt":
			if mode == "crash" {
				fmt.Fprintln(os.Stderr, "fake agent crashed")
				os.Exit(3)
			}
			params, _ := msg["params"].(map[string]any)
			prompt, _ := params["prompt"].([]any)
			first, _ := prompt[0].(map[string]any)
			text, _ := first["text"].(string)

			send(map[string]any{"jsonrpc": "2.0", "id": "perm-1", "method": "session/request_permission", "params": map[string]any{
				"sessionId": "s1",
				"options": []map[string]string{
					{"optionId": "yes", "kind": "allow_once"},
					{"optionId": "no", "kind": "reject_once"},
				},
			}})
			reply := read()
			result, _ := reply["result"].(map[string]any)
			outcome, _ := result["outcome"].(map[string]any)

			update("agent_thought_chunk", "thinking")
			update("tool_call", "ignored")
			update("agent_message_chunk", "model="+model+" ")
			update("agent_message_chunk", fmt.Sprintf("permission=%v ", outcome["optionId"]))
			update("agent_message_chunk", fmt.Sprintf("prompt_len=%d", len(text)))
			stop := "end_turn"
			if mode == "length" {
				stop = "max_tokens"
			}
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": stop}})
		}
	}
}

func newTestKiroProvider(t *testing.T, mode string) *KiroProvider {
	t.Helper()
	p := NewKiroProvider(KiroConfig{Enabled: true, Models: []string{"auto", "kiro/claude-sonnet-4.6"}, TimeoutSeconds: 10, WorkDir: t.TempDir()})
	p.newCmd = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestKiroHelperProcess$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "GO_KIRO_HELPER=1", "GO_KIRO_MODE="+mode)
		return cmd
	}
	return p
}

func kiroTestServer(t *testing.T, mode string) (*KiroProvider, http.Handler, *bool) {
	t.Helper()
	usageFile = filepath.Join(t.TempDir(), "usage.json")
	p := newTestKiroProvider(t, mode)
	nextCalled := false
	next := func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		body, _ := io.ReadAll(r.Body)
		w.Write(body)
	}
	return p, kiroDispatch(p, &Config{}, &UsageTracker{}, next), &nextCalled
}

func postChat(h http.Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	return rec
}

func TestKiroNonStream(t *testing.T) {
	_, h, _ := kiroTestServer(t, "")
	rec := postChat(h, `{"model":"kiro/claude-sonnet-4.6","messages":[{"role":"user","content":"hello"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var res ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	msg := res.Choices[0].Message
	if got := msg.Content.PlainText(); got != "model=claude-sonnet-4.6 permission=no prompt_len=5" {
		t.Fatalf("content = %q", got)
	}
	if msg.ReasoningContent != "thinking" || res.Choices[0].FinishReason != "stop" || res.Model != "kiro/claude-sonnet-4.6" {
		t.Fatalf("unexpected response %+v", res)
	}
}

func TestKiroStream(t *testing.T) {
	_, h, _ := kiroTestServer(t, "length")
	rec := postChat(h, `{"model":"kiro/auto","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)
	body := rec.Body.String()
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q body=%s", ct, body)
	}
	for _, want := range []string{
		`"delta":{"role":"assistant"}`,
		`"reasoning_content":"thinking"`,
		`"content":"model=auto "`,
		`"content":"permission=no "`,
		`"finish_reason":"length"`,
		`"usage":{`,
		"data: [DONE]",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "ignored") {
		t.Fatalf("tool_call update leaked into stream:\n%s", body)
	}
}

func TestKiroErrors(t *testing.T) {
	cases := []struct {
		name, mode, body string
		status           int
		code             string
	}{
		{"auth", "auth", `{"model":"kiro/auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`, 503, "kiro_auth_required"},
		{"crash", "crash", `{"model":"kiro/auto","messages":[{"role":"user","content":"hi"}]}`, 502, "kiro_exited"},
		{"unknown model", "", `{"model":"kiro/nope","messages":[{"role":"user","content":"hi"}]}`, 404, ""},
		{"tools", "", `{"model":"kiro/auto","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"hi"}]}`, 400, ""},
		{"image", "", `{"model":"kiro/auto","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`, 400, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, h, _ := kiroTestServer(t, tc.mode)
			rec := postChat(h, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("status = %d want %d body=%s", rec.Code, tc.status, rec.Body)
			}
			var env struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("not an OpenAI error body: %s", rec.Body)
			}
			if env.Error.Code != tc.code {
				t.Fatalf("code = %q want %q", env.Error.Code, tc.code)
			}
		})
	}
}

func TestKiroDispatchPassesThroughOtherModels(t *testing.T) {
	_, h, nextCalled := kiroTestServer(t, "")
	body := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`
	rec := postChat(h, body)
	if !*nextCalled || rec.Body.String() != body {
		t.Fatalf("non-kiro request not forwarded intact: called=%v body=%s", *nextCalled, rec.Body)
	}
}

func TestKiroDisabledIsNil(t *testing.T) {
	p := NewKiroProvider(KiroConfig{})
	if p != nil || p.Owns("kiro/auto") || p.ModelInfos() != nil {
		t.Fatal("disabled provider must be nil and own nothing")
	}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	if kiroDispatch(nil, &Config{}, &UsageTracker{}, next) == nil {
		t.Fatal("dispatch with nil provider must return next")
	}
}

func TestKiroModelsListed(t *testing.T) {
	p := newTestKiroProvider(t, "")
	rec := httptest.NewRecorder()
	handleModelsWithPool(&Config{}, NewAccountPool(nil), nil, p.ModelInfos()...)(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	for _, id := range []string{`"kiro/auto"`, `"kiro/claude-sonnet-4.6"`} {
		if !strings.Contains(rec.Body.String(), id) {
			t.Fatalf("models missing %s: %s", id, rec.Body)
		}
	}
}

func TestKiroPromptFromMessages(t *testing.T) {
	single, err := kiroPromptFromMessages([]Message{{Role: "user", Content: TextContent("just this")}})
	if err != nil || single != "just this" {
		t.Fatalf("single = %q, %v", single, err)
	}
	multi, err := kiroPromptFromMessages([]Message{
		{Role: "system", Content: TextContent("be brief")},
		{Role: "user", Content: TextContent("2+2?")},
		{Role: "assistant", Content: TextContent("4")},
		{Role: "user", Content: PartsContent(ContentPart{Type: "text", Text: "times 10"})},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"### System\nbe brief", "### User\n2+2?", "### Assistant\n4", "### User\ntimes 10"} {
		if !strings.Contains(multi, want) {
			t.Fatalf("transcript missing %q:\n%s", want, multi)
		}
	}
	if !strings.HasSuffix(multi, "times 10") {
		t.Fatalf("final user turn must end the prompt:\n%s", multi)
	}
}

func TestKiroRunHonorsContextCancel(t *testing.T) {
	p := newTestKiroProvider(t, "")
	// Fill every slot so Run must wait for the semaphore, then cancel.
	for i := 0; i < cap(p.sem); i++ {
		p.sem <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := p.Run(ctx, "auto", "hi", func(kiroDelta) error { return nil }); err == nil {
		t.Fatal("expected context error while waiting for a slot")
	}
}

func TestRejectPermissionOutcome(t *testing.T) {
	got := rejectPermissionOutcome(json.RawMessage(`{"options":[{"optionId":"a","kind":"allow_always"},{"optionId":"r","kind":"reject_always"}]}`))
	if got["outcome"] != "selected" || got["optionId"] != "r" {
		t.Fatalf("got %v", got)
	}
	if got := rejectPermissionOutcome(json.RawMessage(`{}`)); got["outcome"] != "cancelled" {
		t.Fatalf("got %v", got)
	}
}

func TestKiroConfigWithEnv(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "KIRO_ENABLED" {
				return v
			}
			return ""
		}
	}
	for v, want := range map[string]bool{"true": true, "1": true, " ON ": true, "": false, "false": false, "nope": false} {
		if got := kiroConfigWithEnv(KiroConfig{}, env(v)).Enabled; got != want {
			t.Fatalf("KIRO_ENABLED=%q enabled=%v want %v", v, got, want)
		}
	}
	if !kiroConfigWithEnv(KiroConfig{Enabled: true}, env("false")).Enabled {
		t.Fatal("env must not disable a config opt-in")
	}
}
