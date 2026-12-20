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
// the gateway: it reads the agent file from its private HOME, honors the
// mode switch, sends a permission request the gateway must reject, and
// bills credits like Kiro v3.
func TestKiroHelperProcess(t *testing.T) {
	if os.Getenv("GO_KIRO_HELPER") != "1" {
		return
	}
	defer os.Exit(0)
	for _, a := range os.Args {
		if a == "--version" {
			fmt.Println("kiro-cli 9.9.9")
			return
		}
	}
	mode := os.Getenv("GO_KIRO_MODE")
	engine := ""
	for i, a := range os.Args {
		if a == "--agent-engine" && i+1 < len(os.Args) {
			engine = os.Args[i+1]
		}
	}
	if settings, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".kiro", "settings", "cli.json")); !strings.Contains(string(settings), `"app.disableAutoupdates": true`) {
		fmt.Fprintln(os.Stderr, "auto-update not disabled")
		os.Exit(4)
	}
	var agent struct {
		Name   string   `json:"name"`
		Model  string   `json:"model"`
		Prompt string   `json:"prompt"`
		Tools  []string `json:"tools"`
	}
	mcpURL := ""
	activeMode := "vibe"
	activeModel := "auto"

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
			if params, _ := msg["params"].(map[string]any); params != nil {
				if servers, _ := params["mcpServers"].([]any); len(servers) > 0 {
					first, _ := servers[0].(map[string]any)
					mcpURL, _ = first["url"].(string)
				}
			}
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": "s1"}})
		case "session/set_config_option":
			params, _ := msg["params"].(map[string]any)
			value, _ := params["value"].(string)
			if params["configId"] == "model" {
				if mode != "nomodel" {
					activeModel = value
				}
				send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": []map[string]any{
					{"id": "mode", "currentValue": activeMode}, {"id": "model", "currentValue": activeModel},
				}}})
				continue
			}
			// Like Kiro, only an agent that exists in HOME can become the mode.
			data, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".kiro", "agents", value+".json"))
			if mode != "nomode" && params["configId"] == "mode" && err == nil && json.Unmarshal(data, &agent) == nil && agent.Name == value {
				activeMode = value
				// Mimic kiro-cli's backup copies of loaded agent files.
				agentPath := filepath.Join(os.Getenv("HOME"), ".kiro", "agents", value+".json")
				os.WriteFile(agentPath+".bak", data, 0o600)
				os.WriteFile(agentPath+".bak.1", data, 0o600)
			}
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": []map[string]any{
				{"id": "mode", "currentValue": activeMode},
			}}})
		case "session/prompt":
			if !strings.HasPrefix(activeMode, kiroAgentPrefix) && activeMode != kiroPoolAgent {
				// A real default agent would now run tools; make it loud.
				send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -1, "message": "prompted on default agent"}})
				continue
			}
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
			switch mode {
			case "toolcall":
				// The marker is split across chunks, as a model stream would.
				if !strings.Contains(agent.Prompt, `"name":"get_weather"`) {
					update("agent_message_chunk", "tool catalog missing from agent prompt")
					break
				}
				update("agent_message_chunk", "Checking. <tool_")
				update("agent_message_chunk", "calls>\n[{\"name\":\"get_weather\",\"arguments\":{\"city\": \"Hanoi\"}}]\n</tool_calls>")
			case "hang":
				// Stream once, then stall past the gateway's time limit.
				update("agent_message_chunk", "partial ")
				time.Sleep(time.Minute)
			case "badtool":
				update("agent_message_chunk", "<tool_calls>not json</tool_calls>")
			case "native", "native2":
				// Act like Kiro with an MCP server: list tools, call the
				// first one (blocking until the gateway answers), report.
				if strings.Join(agent.Tools, ",") != "@gw" || mcpURL == "" {
					update("agent_message_chunk", fmt.Sprintf("bad native setup tools=%v url=%q", agent.Tools, mcpURL))
					break
				}
				mcp := func(method string, params any) map[string]any {
					body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
					resp, err := http.Post(mcpURL, "application/json", strings.NewReader(string(body)))
					if err != nil {
						return map[string]any{"error": err.Error()}
					}
					defer resp.Body.Close()
					var out map[string]any
					json.NewDecoder(resp.Body).Decode(&out)
					return out
				}
				mcp("initialize", map[string]any{"protocolVersion": "2025-11-25"})
				listed, _ := mcp("tools/list", map[string]any{})["result"].(map[string]any)
				tools, _ := listed["tools"].([]any)
				firstTool, _ := tools[0].(map[string]any)
				name, _ := firstTool["name"].(string)
				update("agent_message_chunk", "Looking it up. ")
				calls := []string{"Hanoi"}
				if mode == "native2" {
					calls = append(calls, "Paris")
				}
				var results []string
				for _, city := range calls {
					out := mcp("tools/call", map[string]any{"name": name, "arguments": map[string]any{"city": city}})
					res, _ := out["result"].(map[string]any)
					content, _ := res["content"].([]any)
					item, _ := content[0].(map[string]any)
					text, _ := item["text"].(string)
					results = append(results, fmt.Sprintf("%s(isError=%v)", text, res["isError"]))
				}
				update("agent_message_chunk", "results="+strings.Join(results, ";")+" prompt_len="+fmt.Sprint(len(text)))
			case "pool", "nomodel":
				update("agent_message_chunk", fmt.Sprintf("agent=%s model=%s tools=%d agent_prompt=%q prompt=%s", activeMode, activeModel, len(agent.Tools), agent.Prompt, text))
			default:
				update("agent_message_chunk", fmt.Sprintf("engine=%s model=%s tools=%d system=%q ", engine, agent.Model, len(agent.Tools), agent.Prompt))
				update("agent_message_chunk", fmt.Sprintf("permission=%v ", outcome["optionId"]))
				update("agent_message_chunk", fmt.Sprintf("prompt_len=%d", len(text)))
			}
			for _, kind := range []string{"turn_completion", "session_usage"} {
				send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "s1",
					"update": map[string]any{"sessionUpdate": "session_info_update", "_meta": map[string]any{"kiro": map[string]any{
						"kind": kind, "promptTurnSummaries": []map[string]any{{"usage": 0.25}},
					}}},
				}})
			}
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
	return newTestKiroProviderPrewarm(t, mode, 0)
}

// newTestKiroProviderPrewarm builds a provider whose pool can warm: the
// binary resolves (it is the test binary) and a key is "configured".
func newTestKiroProviderPrewarm(t *testing.T, mode string, prewarm int) *KiroProvider {
	t.Helper()
	p := NewKiroProvider(KiroConfig{Enabled: true, Models: []string{"auto", "kiro/claude-sonnet-4.6"}, TimeoutSeconds: 10, WorkDir: t.TempDir(), HomeDir: t.TempDir(), Prewarm: &prewarm})
	p.binary = os.Args[0]
	p.getenv = func(k string) string {
		if k == "KIRO_API_KEY" {
			return "test-key"
		}
		return ""
	}
	// Native tools are exercised by kiro_native_test.go; the older tests
	// pin text emulation, which stays the fallback path.
	p.native = nil
	t.Cleanup(p.Close)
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
	rec := postChat(h, `{"model":"kiro/claude-sonnet-4.6","messages":[{"role":"system","content":"be terse"},{"role":"user","content":"hello"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var res ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	msg := res.Choices[0].Message
	if got := msg.Content.PlainText(); got != `engine=v3 model=claude-sonnet-4.6 tools=0 system="be terse" permission=no prompt_len=5` {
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
		`"content":"engine=v3 model= tools=0 system=\"You are a helpful assistant`,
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
		{"agent not activated", "nomode", `{"model":"kiro/auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`, 502, "kiro_error"},
		{"unknown model", "", `{"model":"kiro/nope","messages":[{"role":"user","content":"hi"}]}`, 404, ""},
		{"unknown tool_choice", "", `{"model":"kiro/auto","tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":{"type":"function","function":{"name":"g"}},"messages":[{"role":"user","content":"hi"}]}`, 400, ""},
		{"unnamed tool", "", `{"model":"kiro/auto","tools":[{"type":"function","function":{"name":""}}],"messages":[{"role":"user","content":"hi"}]}`, 400, ""},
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
	sys, single, err := kiroPromptFromMessages([]Message{{Role: "user", Content: TextContent("just this")}})
	if err != nil || single != "just this" || sys != "" {
		t.Fatalf("single = %q, %q, %v", sys, single, err)
	}
	sys, multi, err := kiroPromptFromMessages([]Message{
		{Role: "system", Content: TextContent("be brief")},
		{Role: "user", Content: TextContent("2+2?")},
		{Role: "assistant", Content: TextContent("4")},
		{Role: "user", Content: PartsContent(ContentPart{Type: "text", Text: "times 10"})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sys != "be brief" || strings.Contains(multi, "be brief") {
		t.Fatalf("system must go to the agent prompt only: sys=%q\n%s", sys, multi)
	}
	for _, want := range []string{"### User\n2+2?", "### Assistant\n4", "### User\ntimes 10"} {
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
	if _, err := p.Run(ctx, kiroTurn{model: "auto", prompt: "hi"}, func(kiroDelta) error { return nil }); err == nil {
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
	trust := func(k string) string {
		if k == "KIRO_TRUST_ALL_TOOLS" {
			return "true"
		}
		return ""
	}
	if !kiroConfigWithEnv(KiroConfig{}, trust).TrustAllTools {
		t.Fatal("KIRO_TRUST_ALL_TOOLS=true must enable trust_all_tools")
	}
	if kiroConfigWithEnv(KiroConfig{}, env("")).TrustAllTools {
		t.Fatal("trust_all_tools must default to off")
	}
	timeout := func(v string) func(string) string {
		return func(k string) string {
			if k == "KIRO_TIMEOUT_SECONDS" {
				return v
			}
			return ""
		}
	}
	for v, want := range map[string]int{"1800": 1800, " 60 ": 60, "": 0, "0": 0, "-5": 0, "abc": 0} {
		if got := kiroConfigWithEnv(KiroConfig{}, timeout(v)).TimeoutSeconds; got != want {
			t.Fatalf("KIRO_TIMEOUT_SECONDS=%q timeout=%d want %d", v, got, want)
		}
	}
	if got := kiroConfigWithEnv(KiroConfig{TimeoutSeconds: 120}, timeout("1800")).TimeoutSeconds; got != 120 {
		t.Fatalf("config timeout_seconds must win over the env, got %d", got)
	}
	if p := NewKiroProvider(KiroConfig{Enabled: true}); p.timeout != kiroDefaultTimeout {
		t.Fatalf("default timeout = %s, want %s", p.timeout, kiroDefaultTimeout)
	}
}

func TestKiroStreamTimeoutIsReported(t *testing.T) {
	p, h, _ := kiroTestServer(t, "hang")
	p.timeout = 2 * time.Second
	rec := postChat(h, `{"model":"kiro/auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := rec.Body.String()
	for _, want := range []string{`"content":"partial "`, `"code":"kiro_timeout"`, "time limit of 2s"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in stream:\n%s", want, body)
		}
	}
	if strings.Contains(body, "kiro_stream_error") {
		t.Fatalf("timeout reported as a generic stream error:\n%s", body)
	}
}

func TestKiroNonStreamTimeoutIsReported(t *testing.T) {
	p, h, _ := kiroTestServer(t, "hang")
	p.timeout = 2 * time.Second
	rec := postChat(h, `{"model":"kiro/auto","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusGatewayTimeout || !strings.Contains(rec.Body.String(), `"code":"kiro_timeout"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
}

func TestKiroCreditsAndCleanup(t *testing.T) {
	p := newTestKiroProvider(t, "")
	res, err := p.Run(context.Background(), kiroTurn{model: "auto", prompt: "hi"}, func(kiroDelta) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	// turn_completion counts once; the session_usage running total must not.
	if res.credits != 0.25 || res.stopReason != "end_turn" {
		t.Fatalf("result = %+v", res)
	}
	left, _ := os.ReadDir(p.workDir)
	if len(left) != 0 {
		t.Fatalf("scratch dirs not removed: %v", left)
	}
	agents, _ := os.ReadDir(filepath.Join(p.home, ".kiro", "agents"))
	if len(agents) != 0 {
		t.Fatalf("per-request agent files not removed: %v", agents)
	}
}

func TestKiroConcurrentRequestsUseOwnAgents(t *testing.T) {
	_, h, _ := kiroTestServer(t, "")
	errs := make(chan string, 6)
	for i := 0; i < 6; i++ {
		go func(i int) {
			model := []string{"kiro/auto", "kiro/claude-sonnet-4.6"}[i%2]
			sys := fmt.Sprintf("sys-%d", i)
			rec := postChat(h, fmt.Sprintf(`{"model":%q,"messages":[{"role":"system","content":%q},{"role":"user","content":"hi"}]}`, model, sys))
			want := fmt.Sprintf("system=%q", sys)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), strings.ReplaceAll(want, `"`, `\"`)) {
				errs <- fmt.Sprintf("request %d: %d %s", i, rec.Code, rec.Body)
				return
			}
			errs <- ""
		}(i)
	}
	for i := 0; i < 6; i++ {
		if e := <-errs; e != "" {
			t.Fatal(e)
		}
	}
}

func TestKiroPruneOldHomeEntries(t *testing.T) {
	p := newTestKiroProvider(t, "")
	if err := p.ensureHome(); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * kiroPruneAge)
	mk := func(rel string, mtime time.Time) string {
		path := filepath.Join(p.home, ".kiro", rel)
		os.MkdirAll(filepath.Dir(path), 0o700)
		os.WriteFile(path, []byte("x"), 0o600)
		os.Chtimes(path, mtime, mtime)
		return path
	}
	oldLog := mk("logs/run-old", old)
	newLog := mk("logs/run-new", time.Now())
	oldAgent := mk("agents/gw-dead.json", old)
	userAgent := mk("agents/custom.json", old)
	settings := filepath.Join(p.home, ".kiro", "settings", "cli.json")

	p.maybePrune(time.Now())
	for path, want := range map[string]bool{oldLog: false, newLog: true, oldAgent: false, userAgent: true, settings: true} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Fatalf("%s exists=%v want %v", path, err == nil, want)
		}
	}
	// A second prune right away is rate-limited.
	again := mk("logs/run-old-2", old)
	p.maybePrune(time.Now())
	if _, err := os.Stat(again); err != nil {
		t.Fatal("prune must be rate-limited")
	}
}

func TestKiroEnvIsolatesHome(t *testing.T) {
	env := kiroEnv([]string{"HOME=/root", "TMPDIR=/tmp", "XDG_CONFIG_HOME=/root/.config", "KIRO_API_KEY=k", "PATH=/bin"}, "/scratch/home", "/scratch/tmp")
	got := strings.Join(env, " ")
	if got != "KIRO_API_KEY=k PATH=/bin HOME=/scratch/home TMPDIR=/scratch/tmp" {
		t.Fatalf("env = %s", got)
	}
}

func TestKiroOwnsBareModelOnlyWhenCommandCodeLacksIt(t *testing.T) {
	p := newTestKiroProvider(t, "")
	t.Cleanup(func() { setModelCatalog(nil) })

	setModelCatalog(nil)
	if p.Owns("auto") {
		t.Fatal("with no catalog loaded a bare id must not be claimed")
	}
	setModelCatalog([]ModelInfo{{ID: "claude-sonnet-4.6"}, {ID: "deepseek-v3"}})
	if !p.Owns("kiro/auto") || !p.Owns("auto") {
		t.Fatal("kiro/auto and a bare Kiro-only id belong to Kiro")
	}
	if p.Owns("claude-sonnet-4.6") {
		t.Fatal("Command Code wins a name both backends offer")
	}
	if p.Owns("deepseek-v3") || p.Owns("nope") {
		t.Fatal("ids Kiro does not serve stay with Command Code")
	}

	_, h, next := kiroTestServer(t, "")
	rec := postChat(h, `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`)
	if *next || rec.Code != http.StatusOK {
		t.Fatalf("bare auto must reach Kiro: next=%v status=%d body=%s", *next, rec.Code, rec.Body)
	}
	var res ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Model != "auto" {
		t.Fatalf("response must echo the client's model name: %+v %v", res, err)
	}
}
