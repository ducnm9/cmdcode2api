package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Kiro runs a tool-less agent over ACP and has no channel for handing tool
// calls back to the client. Client tools are therefore emulated in text: the
// tool catalog and a call format go into the agent prompt, and the reply is
// scanned for one <tool_calls> block, which becomes OpenAI tool_calls. A
// block that does not parse is passed through as plain content so a
// misbehaving model degrades to a visible text answer, never a silent drop.
const (
	kiroToolOpen  = "<tool_calls>"
	kiroToolClose = "</tool_calls>"

	kiroToolBasePrompt = "You are a helpful assistant answering through an API."
)

// kiroToolSet is the resolved tool offer for one request.
type kiroToolSet struct {
	tools    []CCTool
	required bool // tool_choice "required" or a named function
}

func (s *kiroToolSet) active() bool { return s != nil && len(s.tools) > 0 }

func (s *kiroToolSet) has(name string) bool {
	for _, t := range s.tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

// kiroResolveTools applies tool_choice exactly like the Command Code path so
// both backends accept and reject the same requests.
func kiroResolveTools(req *ChatRequest) (*kiroToolSet, error) {
	if len(req.Tools) == 0 {
		return nil, nil
	}
	for _, t := range req.Tools {
		if strings.TrimSpace(t.Function.Name) == "" {
			return nil, &invalidRequestError{message: "every tool requires a function name"}
		}
	}
	tools, err := applyToolChoice(toolsToCC(req.Tools), req.ToolChoice)
	if err != nil {
		return nil, err
	}
	if len(tools) == 0 {
		return nil, nil
	}
	set := &kiroToolSet{tools: tools}
	raw := bytes.TrimSpace(req.ToolChoice)
	var mode string
	if json.Unmarshal(raw, &mode) == nil {
		set.required = strings.EqualFold(strings.TrimSpace(mode), "required")
	} else if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		set.required = true // a named function: applyToolChoice validated it
	}
	return set, nil
}

// kiroToolInstructions renders the tool catalog and call protocol appended
// to the agent prompt.
func kiroToolInstructions(set *kiroToolSet) string {
	var b strings.Builder
	b.WriteString("# Tools\n\n")
	b.WriteString("You can call the tools below. You cannot run them yourself: the caller runs them and sends the results back in a later message.\n\n<tools>\n")
	for _, t := range set.tools {
		line, _ := json.Marshal(struct {
			Name        string         `json:"name"`
			Description string         `json:"description,omitempty"`
			Parameters  map[string]any `json:"parameters"`
		}{t.Name, t.Description, t.InputSchema})
		b.Write(line)
		b.WriteByte('\n')
	}
	b.WriteString("</tools>\n\n")
	b.WriteString("To call tools, end your reply with exactly one block in this format and write nothing after it:\n")
	b.WriteString(kiroToolOpen + "\n[{\"name\": \"tool_name\", \"arguments\": {\"param\": \"value\"}}]\n" + kiroToolClose + "\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- The block holds a JSON array; list several objects to call several tools at once.\n")
	b.WriteString("- \"arguments\" is a JSON object that matches the tool's parameters schema.\n")
	b.WriteString("- Use only the tool names listed above.\n")
	b.WriteString("- After the block, stop. Never write tool results yourself; wait for them.\n")
	b.WriteString("- Results of earlier calls appear in the transcript as \"Tool result\" sections.\n")
	switch {
	case len(set.tools) == 1 && set.required:
		fmt.Fprintf(&b, "- You must call the tool %q in this reply.\n", set.tools[0].Name)
	case set.required:
		b.WriteString("- You must call at least one tool in this reply.\n")
	default:
		b.WriteString("- If no tool is needed, answer normally without the block.\n")
	}
	return b.String()
}

// kiroSystemWithTools appends the tool instructions to the client's system
// prompt. The default prompt is not used here because it tells the model it
// has no tools.
func kiroSystemWithTools(system string, set *kiroToolSet) string {
	if !set.active() {
		return system
	}
	if strings.TrimSpace(system) == "" {
		system = kiroToolBasePrompt
	}
	return system + "\n\n" + kiroToolInstructions(set)
}

// kiroRenderToolCalls renders an assistant turn's tool calls in the same
// format the model is asked to produce, so replayed history teaches it.
func kiroRenderToolCalls(calls []ToolCall) string {
	type call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	out := make([]call, 0, len(calls))
	for _, c := range calls {
		args := json.RawMessage(strings.TrimSpace(c.Function.Arguments))
		if len(args) == 0 || !json.Valid(args) {
			// Keep the transcript valid JSON even if a client stored
			// malformed arguments.
			quoted, _ := json.Marshal(c.Function.Arguments)
			args = quoted
		}
		out = append(out, call{Name: c.Function.Name, Arguments: args})
	}
	data, _ := json.Marshal(out)
	return kiroToolOpen + "\n" + string(data) + "\n" + kiroToolClose
}

// kiroToolFilter splits streamed reply text into content that is safe to
// emit at once and a held-back <tool_calls> block. Text that might be the
// start of the marker is held until it is decided, so no marker fragment
// ever reaches the client.
type kiroToolFilter struct {
	pending string
	block   strings.Builder
	inBlock bool
}

// Push takes one text delta and returns the part that can be emitted now.
func (f *kiroToolFilter) Push(text string) string {
	if f.inBlock {
		f.block.WriteString(text)
		return ""
	}
	f.pending += text
	if i := strings.Index(f.pending, kiroToolOpen); i >= 0 {
		out := f.pending[:i]
		f.block.WriteString(f.pending[i+len(kiroToolOpen):])
		f.pending = ""
		f.inBlock = true
		return out
	}
	keep := partialSuffixPrefix(f.pending, kiroToolOpen)
	out := f.pending[:len(f.pending)-keep]
	f.pending = f.pending[len(f.pending)-keep:]
	return out
}

// Finish ends the reply. It returns any content still held back and the
// parsed tool calls; when the block does not parse, the raw block comes back
// as content instead.
func (f *kiroToolFilter) Finish(set *kiroToolSet) (string, []ToolCall) {
	if !f.inBlock {
		rest := f.pending
		f.pending = ""
		return rest, nil
	}
	raw := f.block.String()
	body := raw
	if i := strings.Index(body, kiroToolClose); i >= 0 {
		body = body[:i]
	}
	calls, err := parseKiroToolCalls(body, set)
	if err != nil || len(calls) == 0 {
		return kiroToolOpen + raw, nil
	}
	return "", calls
}

// partialSuffixPrefix returns the length of the longest suffix of s that is
// a proper prefix of marker.
func partialSuffixPrefix(s, marker string) int {
	n := len(marker) - 1
	if n > len(s) {
		n = len(s)
	}
	for ; n > 0; n-- {
		if strings.HasSuffix(s, marker[:n]) {
			return n
		}
	}
	return 0
}

// parseKiroToolCalls is tolerant about framing (code fences, a bare object
// instead of an array, OpenAI-style "function" wrappers) but strict about
// content: every call must name an offered tool and carry JSON-object
// arguments, otherwise the whole block is rejected.
func parseKiroToolCalls(body string, set *kiroToolSet) ([]ToolCall, error) {
	body = strings.TrimSpace(body)
	if strings.HasPrefix(body, "```") {
		body = strings.TrimPrefix(body, "```")
		if nl := strings.IndexByte(body, '\n'); nl >= 0 {
			body = body[nl+1:] // drop the fence language tag
		}
		body = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(body), "```"))
	}
	if body == "" {
		return nil, fmt.Errorf("empty tool_calls block")
	}
	type rawCall struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Function  *struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	var items []rawCall
	if body[0] == '{' {
		var one rawCall
		if err := json.Unmarshal([]byte(body), &one); err != nil {
			return nil, err
		}
		items = []rawCall{one}
	} else if err := json.Unmarshal([]byte(body), &items); err != nil {
		return nil, err
	}

	calls := make([]ToolCall, 0, len(items))
	for _, it := range items {
		name, args := it.Name, it.Arguments
		if it.Function != nil {
			name, args = it.Function.Name, it.Function.Arguments
		}
		name = strings.TrimSpace(name)
		if !set.has(name) {
			return nil, fmt.Errorf("unknown tool %q", name)
		}
		argStr, err := kiroToolArguments(args)
		if err != nil {
			return nil, fmt.Errorf("tool %q: %w", name, err)
		}
		id, err := randomHex(12)
		if err != nil {
			return nil, err
		}
		calls = append(calls, ToolCall{ID: "call_" + id, Type: "function", Function: CallFunc{Name: name, Arguments: argStr}})
	}
	return calls, nil
}

// kiroToolArguments normalizes arguments to the JSON-object string OpenAI
// clients expect. Models sometimes emit the object already encoded as a
// string; that is unwrapped once.
func kiroToolArguments(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "{}", nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", err
		}
		raw = bytes.TrimSpace([]byte(s))
		if len(raw) == 0 {
			return "{}", nil
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", fmt.Errorf("arguments must be a JSON object")
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return "", err
	}
	return buf.String(), nil
}
