package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func kiroNativeTestServer(t *testing.T, mode string) (*KiroProvider, http.Handler) {
	t.Helper()
	usageFile = filepath.Join(t.TempDir(), "usage.json")
	p := newTestKiroProvider(t, mode)
	p.native = newKiroNativeHub(p)
	return p, kiroDispatch(p, &Config{}, &UsageTracker{}, func(http.ResponseWriter, *http.Request) {})
}

func decodeChat(t *testing.T, body []byte) ChatResponse {
	t.Helper()
	var res ChatResponse
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return res
}

const kiroNativeFirst = `{"role":"user","content":"weather in Hanoi?"}`

func kiroNativeToolResult(callID, result string) string {
	return `{"role":"assistant","content":null,"tool_calls":[{"id":"` + callID + `","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Hanoi\"}"}}]},` +
		`{"role":"tool","tool_call_id":"` + callID + `","content":"` + result + `"}`
}

func TestKiroNativeToolRoundTrip(t *testing.T) {
	p, h := kiroNativeTestServer(t, "native")

	rec := postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"messages":[`+kiroNativeFirst+`]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	first := decodeChat(t, rec.Body.Bytes())
	c := first.Choices[0]
	if c.FinishReason != "tool_calls" || len(c.Message.ToolCalls) != 1 {
		t.Fatalf("want one native tool call, got %+v", c)
	}
	call := c.Message.ToolCalls[0]
	if call.Function.Name != "get_weather" || call.Function.Arguments != `{"city":"Hanoi"}` {
		t.Fatalf("bad call %+v", call)
	}
	if got := c.Message.Content.PlainText(); got != "Looking it up. " {
		t.Fatalf("text before the call must come with it, got %q", got)
	}
	if p.native.parkedCount() != 1 {
		t.Fatalf("turn must be parked while the client runs the tool")
	}
	// kiro-cli re-reads the agent when the gw MCP server connects; a file
	// removed early drops the session back to Kiro's default agent.
	agentFiles := func() int {
		m, _ := filepath.Glob(filepath.Join(p.home, ".kiro", "agents", kiroAgentPrefix+"*.json"))
		return len(m)
	}
	if agentFiles() != 1 {
		t.Fatalf("the agent file must live as long as the turn, got %d files", agentFiles())
	}

	rec = postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"messages":[`+kiroNativeFirst+`,`+kiroNativeToolResult(call.ID, "31C sunny")+`]}`)
	second := decodeChat(t, rec.Body.Bytes())
	c = second.Choices[0]
	if c.FinishReason != "stop" || len(c.Message.ToolCalls) != 0 {
		t.Fatalf("resumed turn must finish, got %+v", c)
	}
	if got := c.Message.Content.PlainText(); !strings.HasPrefix(got, "results=31C sunny(isError=false)") {
		t.Fatalf("tool result must reach Kiro over MCP, got %q", got)
	}
	if p.native.parkedCount() != 0 {
		t.Fatalf("finished turn left parked")
	}
	if agentFiles() != 0 {
		t.Fatalf("the agent file must be removed when the turn ends")
	}
}

func TestKiroNativeStreamsMultiStepTurn(t *testing.T) {
	p, h := kiroNativeTestServer(t, "native2")
	rec := postChat(h, `{"model":"kiro/auto","stream":true,`+kiroWeatherTools+`,"messages":[`+kiroNativeFirst+`]}`)
	out := rec.Body.String()
	for _, want := range []string{`"content":"Looking it up. "`, `"name":"get_weather","arguments":"{\"city\":\"Hanoi\"}"`, `"finish_reason":"tool_calls"`, "data: [DONE]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("first step missing %s:\n%s", want, out)
		}
	}
	id1 := between(out, `"tool_calls":[{"index":0,"id":"`, `"`)

	rec = postChat(h, `{"model":"kiro/auto","stream":true,`+kiroWeatherTools+`,"messages":[`+kiroNativeFirst+`,`+kiroNativeToolResult(id1, "31C")+`]}`)
	out = rec.Body.String()
	if !strings.Contains(out, `"arguments":"{\"city\":\"Paris\"}"`) || strings.Contains(out, "Looking it up") {
		t.Fatalf("second step must be only the next call, no replay:\n%s", out)
	}
	id2 := between(out, `"tool_calls":[{"index":0,"id":"`, `"`)
	if id2 == id1 {
		t.Fatal("each call needs its own id")
	}

	rec = postChat(h, `{"model":"kiro/auto","stream":true,`+kiroWeatherTools+`,"messages":[`+kiroNativeFirst+`,`+kiroNativeToolResult(id1, "31C")+`,`+kiroNativeToolResult(id2, "18C")+`]}`)
	out = rec.Body.String()
	if !strings.Contains(out, "results=31C(isError=false);18C(isError=false)") || !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Fatalf("final step must carry both results:\n%s", out)
	}
	if p.native.parkedCount() != 0 {
		t.Fatal("finished turn left parked")
	}
}

func TestKiroNativeUnknownCallStartsOver(t *testing.T) {
	_, h := kiroNativeTestServer(t, "native")
	// A tool result for a turn this gateway never parked (restart, expiry)
	// starts a new turn from the transcript instead of failing.
	rec := postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"messages":[`+kiroNativeFirst+`,`+kiroNativeToolResult("call_gone", "31C")+`]}`)
	res := decodeChat(t, rec.Body.Bytes())
	if res.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("want a fresh turn that calls the tool again, got %+v", res.Choices[0])
	}
}

func TestKiroNativeCloseEndsParkedTurns(t *testing.T) {
	p, h := kiroNativeTestServer(t, "native")
	rec := postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"messages":[`+kiroNativeFirst+`]}`)
	_ = decodeChat(t, rec.Body.Bytes())
	p.Close()
	if p.native.parkedCount() != 0 {
		t.Fatal("Close must end parked turns")
	}
}

func TestKiroNativeParkExpiresAndCaps(t *testing.T) {
	h := newKiroNativeHub(nil)
	mk := func() *kiroNativeTurn {
		tok, _ := randomHex(4)
		turn := &kiroNativeTurn{hub: h, token: tok}
		turn.ctx, turn.cancel = context.WithCancel(context.Background())
		h.byToken[tok] = turn
		return turn
	}
	var turns []*kiroNativeTurn
	for i := 0; i <= kiroNativeMaxParked; i++ {
		turn := mk()
		id, _ := randomHex(4)
		if !h.park(turn, &kiroPendingCall{call: ToolCall{ID: "call_" + id}, result: make(chan kiroToolResult, 1)}) {
			t.Fatal("park failed")
		}
		turns = append(turns, turn)
		time.Sleep(time.Millisecond)
	}
	if n := h.parkedCount(); n != kiroNativeMaxParked {
		t.Fatalf("parked = %d, want cap %d", n, kiroNativeMaxParked)
	}
	if !turns[0].closed {
		t.Fatal("the oldest parked turn must be ended")
	}
	for _, turn := range turns {
		h.end(turn)
	}
}

func TestKiroNativeMCPRejectsUnknownToken(t *testing.T) {
	h := newKiroNativeHub(nil)
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if !strings.HasPrefix(h.baseURL, "http://127.0.0.1:") {
		t.Fatalf("mcp must listen on loopback only: %s", h.baseURL)
	}
	resp, err := http.Post(h.baseURL+"nope", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestKiroNativeEnabled(t *testing.T) {
	off := false
	env := func(v string) func(string) string { return func(string) string { return v } }
	if !kiroNativeEnabled(KiroConfig{}, env("")) || kiroNativeEnabled(KiroConfig{NativeTools: &off}, env("")) || kiroNativeEnabled(KiroConfig{}, env("false")) {
		t.Fatal("native tools: default on, config false or KIRO_NATIVE_TOOLS=false turn it off")
	}
}

func TestKiroRenderNativeToolCalls(t *testing.T) {
	got := kiroRenderNativeToolCalls([]ToolCall{{Function: CallFunc{Name: "f", Arguments: `{"a":1}`}}})
	if got != `[Called tool f with arguments {"a":1}]` || strings.Contains(got, kiroToolOpen) {
		t.Fatalf("got %q", got)
	}
}

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	s = s[i+len(start):]
	if j := strings.Index(s, end); j >= 0 {
		return s[:j]
	}
	return s
}

func TestKiroGatewayToolPermission(t *testing.T) {
	gw := json.RawMessage(`{"toolCall":{"title":"@gw/get_weather"},"options":[{"optionId":"accept","kind":"allow_once"},{"optionId":"always","kind":"allow_always"},{"optionId":"reject","kind":"reject_once"}],"_meta":{"kiro":{"mcpTool":{"identity":{"serverName":"gw","toolName":"get_weather"}}}}}`)
	shell := json.RawMessage(`{"toolCall":{"title":"shell"},"options":[{"optionId":"accept","kind":"allow_once"},{"optionId":"reject","kind":"reject_once"}]}`)
	spoofed := json.RawMessage(`{"toolCall":{"title":"@gw/x"},"options":[{"optionId":"accept","kind":"allow_once"}],"_meta":{"kiro":{"mcpTool":{"identity":{"serverName":"other"}}}}}`)
	if !isGatewayToolPermission(gw) || isGatewayToolPermission(shell) || isGatewayToolPermission(spoofed) {
		t.Fatal("only tools of the gateway's own MCP server may be recognized")
	}
	if got := allowOncePermissionOutcome(gw); got["optionId"] != "accept" {
		t.Fatalf("want allow_once, got %v", got)
	}

	answer := func(allow bool, params json.RawMessage) string {
		var buf strings.Builder
		c := newACPConn(&buf)
		c.allowGatewayTools.Store(allow)
		c.answerAgentRequest(acpMessage{ID: json.RawMessage(`7`), Method: "session/request_permission", Params: params})
		return buf.String()
	}
	if out := answer(true, gw); !strings.Contains(out, `"optionId":"accept"`) {
		t.Fatalf("native session must allow its own tool: %s", out)
	}
	if out := answer(false, gw); !strings.Contains(out, `"optionId":"reject"`) {
		t.Fatalf("other sessions must still reject: %s", out)
	}
	if out := answer(true, shell); !strings.Contains(out, `"optionId":"reject"`) {
		t.Fatalf("built-in tools stay rejected even in native sessions: %s", out)
	}
}

func TestKiroTrustAllToolsApprovesEveryPermission(t *testing.T) {
	shell := json.RawMessage(`{"toolCall":{"title":"shell"},"options":[{"optionId":"accept","kind":"allow_once"},{"optionId":"reject","kind":"reject_once"}]}`)
	alwaysOnly := json.RawMessage(`{"toolCall":{"title":"write"},"options":[{"optionId":"always","kind":"allow_always"},{"optionId":"reject","kind":"reject_once"}]}`)
	answer := func(params json.RawMessage) string {
		var buf strings.Builder
		c := newACPConn(&buf)
		c.trustAll.Store(true)
		c.answerAgentRequest(acpMessage{ID: json.RawMessage(`7`), Method: "session/request_permission", Params: params})
		return buf.String()
	}
	if out := answer(shell); !strings.Contains(out, `"optionId":"accept"`) {
		t.Fatalf("trust_all_tools must approve built-in tools: %s", out)
	}
	if out := answer(alwaysOnly); !strings.Contains(out, `"optionId":"always"`) {
		t.Fatalf("an allow_always-only request must still be approved: %s", out)
	}
}

func TestWriteKiroAgentToolPolicy(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".kiro", "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	read := func(turn kiroTurn) map[string]any {
		path, err := writeKiroAgent(home, "gw-policy", turn)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var agent map[string]any
		if err := json.Unmarshal(data, &agent); err != nil {
			t.Fatal(err)
		}
		return agent
	}
	tools := func(a map[string]any) string {
		b, _ := json.Marshal([]any{a["tools"], a["allowedTools"]})
		return string(b)
	}
	if got := tools(read(kiroTurn{})); got != `[[],[]]` {
		t.Fatalf("default agent must have no tools, got %s", got)
	}
	if got := tools(read(kiroTurn{mcpTools: true})); got != `[["@gw"],["@gw"]]` {
		t.Fatalf("native agent must only reach the gateway, got %s", got)
	}
	if got := tools(read(kiroTurn{trustAll: true, mcpTools: true})); got != `[["@gw"],["@gw"]]` {
		t.Fatalf("client tools must take precedence over trust_all_tools, got %s", got)
	}
	trusted := read(kiroTurn{trustAll: true})
	if got := tools(trusted); got != `[["*"],["*"]]` {
		t.Fatalf("trusted agent must get every tool, got %s", got)
	}
	if strings.Contains(trusted["prompt"].(string), "no tools") {
		t.Fatalf("trusted agent must not be told it has no tools: %q", trusted["prompt"])
	}
}
