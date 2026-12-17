package app

import (
	"encoding/json"
	"strings"
	"testing"
)

const kiroWeatherTools = `"tools":[{"type":"function","function":{"name":"get_weather","description":"Weather by city","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]`

func TestKiroToolCallNonStream(t *testing.T) {
	_, h, _ := kiroTestServer(t, "toolcall")
	rec := postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"messages":[{"role":"user","content":"weather in Hanoi?"}]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body)
	}
	var res ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	c := res.Choices[0]
	if c.FinishReason != "tool_calls" || len(c.Message.ToolCalls) != 1 {
		t.Fatalf("want one tool call, got %+v", c)
	}
	call := c.Message.ToolCalls[0]
	if call.Function.Name != "get_weather" || call.Function.Arguments != `{"city":"Hanoi"}` || !strings.HasPrefix(call.ID, "call_") || call.Type != "function" {
		t.Fatalf("bad tool call %+v", call)
	}
	if got := c.Message.Content.PlainText(); got != "Checking. " {
		t.Fatalf("content = %q", got)
	}
}

func TestKiroToolCallStream(t *testing.T) {
	_, h, _ := kiroTestServer(t, "toolcall")
	rec := postChat(h, `{"model":"kiro/auto","stream":true,`+kiroWeatherTools+`,"messages":[{"role":"user","content":"weather?"}]}`)
	body := rec.Body.String()
	for _, want := range []string{
		`"content":"Checking. "`,
		`"tool_calls":[{"index":0,"id":"call_`,
		`"function":{"name":"get_weather","arguments":"{\"city\":\"Hanoi\"}"}`,
		`"finish_reason":"tool_calls"`,
		"data: [DONE]",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<tool") || strings.Contains(body, "calls>") {
		t.Fatalf("tool marker leaked into stream:\n%s", body)
	}
}

func TestKiroToolCallUnparsableFallsBackToText(t *testing.T) {
	_, h, _ := kiroTestServer(t, "badtool")
	rec := postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"messages":[{"role":"user","content":"hi"}]}`)
	var res ChatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	c := res.Choices[0]
	if c.FinishReason != "stop" || len(c.Message.ToolCalls) != 0 || c.Message.Content.PlainText() != "<tool_calls>not json</tool_calls>" {
		t.Fatalf("want raw text fallback, got %+v", c)
	}
}

func TestKiroToolChoiceNoneKeepsPlainChat(t *testing.T) {
	_, h, _ := kiroTestServer(t, "")
	rec := postChat(h, `{"model":"kiro/auto",`+kiroWeatherTools+`,"tool_choice":"none","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `You have no tools`) {
		t.Fatalf("tool_choice none must use the default tool-less prompt: %d %s", rec.Code, rec.Body)
	}
}

func TestKiroToolFilterHoldsMarkerFragments(t *testing.T) {
	set := &kiroToolSet{tools: []CCTool{{Name: "f"}}}
	var f kiroToolFilter
	var out strings.Builder
	for _, chunk := range []string{"a <", "b <to", "ol_", "x", "</tool"} {
		out.WriteString(f.Push(chunk))
	}
	rest, calls := f.Finish(set)
	out.WriteString(rest)
	if calls != nil || out.String() != "a <b <tool_x</tool" {
		t.Fatalf("non-marker text must pass through unchanged: %q %v", out.String(), calls)
	}

	f = kiroToolFilter{}
	head := f.Push("ok <tool_calls>```json\n{\"function\":{\"name\":\"f\",\"arguments\":\"{\\\"a\\\": 1}\"}}\n```</tool_calls> trailing")
	rest, calls = f.Finish(set)
	if head != "ok " || rest != "" || len(calls) != 1 || calls[0].Function.Arguments != `{"a":1}` {
		t.Fatalf("head=%q rest=%q calls=%+v", head, rest, calls)
	}
}

func TestParseKiroToolCallsRejects(t *testing.T) {
	set := &kiroToolSet{tools: []CCTool{{Name: "f"}}}
	for _, body := range []string{
		``,
		`[{"name":"g","arguments":{}}]`,
		`[{"name":"f","arguments":[1]}]`,
		`[{"name":"f","arguments":"not json"}]`,
	} {
		if calls, err := parseKiroToolCalls(body, set); err == nil {
			t.Fatalf("%q: want error, got %+v", body, calls)
		}
	}
	calls, err := parseKiroToolCalls(`[{"name":"f"},{"name":"f","arguments":{"x":true}}]`, set)
	if err != nil || len(calls) != 2 || calls[0].Function.Arguments != "{}" || calls[0].ID == calls[1].ID {
		t.Fatalf("calls=%+v err=%v", calls, err)
	}
}

func TestKiroResolveToolsAndInstructions(t *testing.T) {
	req := &ChatRequest{
		Tools:      []Tool{{Type: "function", Function: ToolFunction{Name: "a"}}, {Type: "function", Function: ToolFunction{Name: "b"}}},
		ToolChoice: json.RawMessage(`{"type":"function","function":{"name":"b"}}`),
	}
	set, err := kiroResolveTools(req)
	if err != nil || len(set.tools) != 1 || set.tools[0].Name != "b" || !set.required {
		t.Fatalf("set=%+v err=%v", set, err)
	}
	sys := kiroSystemWithTools("", set)
	for _, want := range []string{kiroToolBasePrompt, `{"name":"b","parameters":{"properties":{},"type":"object"}}`, `You must call the tool "b"`} {
		if !strings.Contains(sys, want) {
			t.Fatalf("instructions missing %q:\n%s", want, sys)
		}
	}
	if strings.Contains(sys, "You have no tools") {
		t.Fatalf("tool prompt must not claim there are no tools:\n%s", sys)
	}

	req.ToolChoice = json.RawMessage(`"required"`)
	if set, _ := kiroResolveTools(req); !set.required || len(set.tools) != 2 {
		t.Fatalf("required: %+v", set)
	}
	req.ToolChoice = json.RawMessage(`"none"`)
	if set, _ := kiroResolveTools(req); set.active() {
		t.Fatalf("none must disable tools: %+v", set)
	}
}

func TestKiroPromptReplaysToolHistory(t *testing.T) {
	_, prompt, err := kiroPromptFromMessages([]Message{
		{Role: "user", Content: TextContent("weather?")},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "call_1", Type: "function", Function: CallFunc{Name: "get_weather", Arguments: `{"city":"Hanoi"}`}}}},
		{Role: "tool", ToolCallID: "call_1", Content: TextContent("31C sunny")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"### Assistant\n<tool_calls>\n[{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Hanoi\"}}]\n</tool_calls>",
		"### Tool result (get_weather)\n31C sunny",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}
