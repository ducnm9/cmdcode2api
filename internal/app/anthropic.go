package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// ============================================================================
// Anthropic Messages format (client <-> us): request side
//
// Requests are translated into ChatRequest so rotation, failover, quota, ZDR
// and session affinity stay in one place (CCClient.Send).
// ============================================================================

type anthropicRequest struct {
	Model        string                 `json:"model"`
	MaxTokens    int                    `json:"max_tokens"`
	System       json.RawMessage        `json:"system"`
	Messages     []anthropicMessage     `json:"messages"`
	Stream       bool                   `json:"stream"`
	Temperature  *float64               `json:"temperature"`
	Tools        []anthropicTool        `json:"tools"`
	ToolChoice   *anthropicToolChoice   `json:"tool_choice"`
	Thinking     *anthropicThinking     `json:"thinking"`
	OutputConfig *anthropicOutputConfig `json:"output_config"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type anthropicThinking struct {
	Type    string `json:"type"`
	Display string `json:"display"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

// anthropicBlock is the union of the content block fields the gateway reads.
type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Source    json.RawMessage `json:"source"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func invalidRequestf(format string, args ...any) error {
	return &invalidRequestError{message: fmt.Sprintf(format, args...)}
}

// wantsThinking reports whether reasoning text belongs in the response.
// Clients that never asked for thinking often read content[0] as text, so an
// unsolicited thinking block would break them.
func (r *anthropicRequest) wantsThinking() bool {
	if r.Thinking == nil || (r.Thinking.Type != "enabled" && r.Thinking.Type != "adaptive") {
		return false
	}
	return r.Thinking.Display == "" || r.Thinking.Display == "summarized"
}

func anthropicToChat(req *anthropicRequest) (*ChatRequest, error) {
	out := &ChatRequest{
		Model:       resolveAnthropicModel(req.Model),
		Stream:      req.Stream,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
	}
	out.ReasoningEffort = anthropicEffort(req, out.Model)

	system, err := anthropicText(req.System, "system")
	if err != nil {
		return nil, err
	}
	if system != "" {
		out.Messages = append(out.Messages, Message{Role: "system", Content: TextContent(system)})
	}
	for i, m := range req.Messages {
		msgs, err := anthropicMessageToChat(m, fmt.Sprintf("messages.%d", i))
		if err != nil {
			return nil, err
		}
		out.Messages = append(out.Messages, msgs...)
	}
	if last := len(out.Messages) - 1; last < 0 || out.Messages[last].Role == "system" {
		return nil, invalidRequestf("messages: at least one message with content is required")
	}

	for i, t := range req.Tools {
		if t.Type != "" && t.Type != "custom" {
			// Claude Code drops an unsupported tool and retries when it sees
			// the Claude API's own "Input tag" wording, so keep that wording.
			return nil, invalidRequestf("tools.%d: Input tag '%s' found using 'type' does not match any of the expected tags: 'custom'", i, t.Type)
		}
		if strings.TrimSpace(t.Name) == "" {
			return nil, invalidRequestf("tools.%d.name: Field required", i)
		}
		out.Tools = append(out.Tools, Tool{Type: "function", Function: ToolFunction{
			Name:        t.Name,
			Description: t.Description,
			Parameters:  t.InputSchema,
		}})
	}
	if out.ToolChoice, err = anthropicToolChoiceToChat(req.ToolChoice); err != nil {
		return nil, err
	}
	return out, nil
}

func anthropicToolChoiceToChat(choice *anthropicToolChoice) (json.RawMessage, error) {
	if choice == nil {
		return nil, nil
	}
	switch choice.Type {
	case "auto", "none":
		return json.Marshal(choice.Type)
	case "any":
		return json.Marshal("required")
	case "tool":
		return json.Marshal(map[string]any{
			"type":     "function",
			"function": map[string]string{"name": choice.Name},
		})
	default:
		return nil, invalidRequestf("tool_choice: unsupported type %q (use one of: auto, any, tool, none)", choice.Type)
	}
}

var anthropicDateSuffix = regexp.MustCompile(`-20\d{6}$`)

// resolveAnthropicModel maps a dated snapshot ID (claude-haiku-4-5-20251001)
// to the undated catalog entry when only that one exists. Every other ID is
// returned as is; CCClient.Send already resolves bare and aliased IDs.
func resolveAnthropicModel(model string) string {
	if _, ok := lookupModelInfo(model); ok {
		return model
	}
	if undated := anthropicDateSuffix.ReplaceAllString(model, ""); undated != model {
		if _, ok := lookupModelInfo(undated); ok {
			return undated
		}
	}
	return model
}

// anthropicEffort picks the reasoning effort to forward. Claude Code sends an
// effort with every request, whatever the model, so a level the model does not
// list is lowered to the nearest one it has (or omitted) instead of failing
// the request the way the OpenAI endpoint does.
func anthropicEffort(req *anthropicRequest, model string) string {
	want := ""
	if req.OutputConfig != nil {
		want = strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort))
	}
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		want = "off"
	}
	levels := []string{"off", "low", "medium", "high", "xhigh", "max"}
	rank := -1
	for i, level := range levels {
		if level == want {
			rank = i
		}
	}
	if rank < 0 {
		return ""
	}
	info, ok := lookupModelInfo(model)
	if !ok {
		return want
	}
	supported := make(map[string]bool, len(info.ReasoningEfforts))
	for _, level := range info.ReasoningEfforts {
		supported[strings.ToLower(strings.TrimSpace(level))] = true
	}
	if want == "off" {
		if supported["off"] {
			return "off"
		}
		return ""
	}
	// Stop before "off": lowering an effort must never disable reasoning.
	for i := rank; i > 0; i-- {
		if supported[levels[i]] {
			return levels[i]
		}
	}
	return ""
}

// decodeAnthropicBlocks accepts both content forms: a string or a block array.
func decodeAnthropicBlocks(raw json.RawMessage, path string) ([]anthropicBlock, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []anthropicBlock{{Type: "text", Text: text}}, nil
	}
	var blocks []anthropicBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, invalidRequestf("%s: must be a string or an array of content blocks", path)
	}
	return blocks, nil
}

// anthropicText flattens text-only content. Blocks are separated by a blank
// line because they are independent sections, not fragments of one string.
func anthropicText(raw json.RawMessage, path string) (string, error) {
	blocks, err := decodeAnthropicBlocks(raw, path)
	if err != nil {
		return "", err
	}
	var parts []string
	for i, b := range blocks {
		if b.Type != "text" {
			return "", invalidRequestf("%s.%d: unsupported content type %q", path, i, b.Type)
		}
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func anthropicMessageToChat(m anthropicMessage, path string) ([]Message, error) {
	path += ".content"
	switch m.Role {
	case "user":
		return anthropicUserToChat(m.Content, path)
	case "assistant":
		return anthropicAssistantToChat(m.Content, path)
	case "system":
		// Mid-conversation operator text. Hoisting it into the top-level
		// system prompt would rewrite the prefix on every such message, which
		// defeats upstream prompt caching, so it stays where it was sent.
		text, err := anthropicText(m.Content, path)
		if err != nil || text == "" {
			return nil, err
		}
		return []Message{{Role: "user", Content: TextContent("<system-reminder>\n" + text + "\n</system-reminder>")}}, nil
	default:
		return nil, invalidRequestf("%s: unexpected role %q", strings.TrimSuffix(path, ".content"), m.Role)
	}
}

// anthropicUserToChat splits one user message into tool messages (one per
// tool_result) followed by a user message with everything else, because the
// OpenAI model gives tool results their own role.
func anthropicUserToChat(raw json.RawMessage, path string) ([]Message, error) {
	blocks, err := decodeAnthropicBlocks(raw, path)
	if err != nil {
		return nil, err
	}
	var out []Message
	var parts []ContentPart
	for i, b := range blocks {
		at := fmt.Sprintf("%s.%d", path, i)
		if b.Type != "tool_result" {
			part, err := anthropicPart(b, at)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
			continue
		}
		inner, err := decodeAnthropicBlocks(b.Content, at+".content")
		if err != nil {
			return nil, err
		}
		var result []ContentPart
		if b.IsError {
			// The upstream tool-result part has no error flag.
			result = append(result, ContentPart{Type: "text", Text: "[tool execution failed]\n"})
		}
		for j, ib := range inner {
			part, err := anthropicPart(ib, fmt.Sprintf("%s.content.%d", at, j))
			if err != nil {
				return nil, err
			}
			result = append(result, part)
		}
		out = append(out, Message{Role: "tool", ToolCallID: b.ToolUseID, Content: PartsContent(result...)})
	}
	if len(parts) > 0 {
		out = append(out, Message{Role: "user", Content: PartsContent(parts...)})
	}
	return out, nil
}

// anthropicPart converts a block that carries user-visible input.
func anthropicPart(b anthropicBlock, path string) (ContentPart, error) {
	switch b.Type {
	case "text":
		return ContentPart{Type: "text", Text: b.Text}, nil
	case "image":
		url, err := rawContentPart{Source: b.Source}.anthropicSource()
		if err != nil {
			return ContentPart{}, invalidRequestf("%s: %v", path, err)
		}
		if !strings.HasPrefix(url, "data:") {
			return ContentPart{}, invalidRequestf("%s: only base64 image sources are supported", path)
		}
		return ContentPart{Type: "image_url", ImageURL: &ImageURL{URL: url}}, nil
	case "document":
		var src struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}
		if json.Unmarshal(b.Source, &src) == nil && src.Type == "text" {
			return ContentPart{Type: "text", Text: src.Data}, nil
		}
		return ContentPart{}, invalidRequestf("%s: only plain-text document sources are supported", path)
	default:
		return ContentPart{}, invalidRequestf("%s: unsupported content type %q", path, b.Type)
	}
}

func anthropicAssistantToChat(raw json.RawMessage, path string) ([]Message, error) {
	blocks, err := decodeAnthropicBlocks(raw, path)
	if err != nil {
		return nil, err
	}
	msg := Message{Role: "assistant"}
	var parts []ContentPart
	var reasoning []string
	for i, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, ContentPart{Type: "text", Text: b.Text})
			}
		case "thinking":
			if b.Thinking != "" {
				reasoning = append(reasoning, b.Thinking)
			}
		case "redacted_thinking":
			// Encrypted for the Claude API; there is nothing to forward.
		case "tool_use":
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:       b.ID,
				Type:     "function",
				Function: CallFunc{Name: b.Name, Arguments: string(b.Input)},
			})
		default:
			return nil, invalidRequestf("%s.%d: unsupported content type %q", path, i, b.Type)
		}
	}
	msg.ReasoningContent = strings.Join(reasoning, "\n\n")
	if len(parts) == 0 && msg.ReasoningContent == "" && len(msg.ToolCalls) == 0 {
		return nil, nil
	}
	msg.Content = PartsContent(parts...)
	return []Message{msg}, nil
}

// anthropicSessionKey derives the cache-affinity key from Claude Code's
// identity headers. Subagents share the session ID but run their own
// conversation, so the agent ID is part of the key.
func anthropicSessionKey(h http.Header) string {
	session := strings.TrimSpace(h.Get("X-Claude-Code-Session-Id"))
	agent := strings.TrimSpace(h.Get("X-Claude-Code-Agent-Id"))
	if session == "" || agent == "" {
		return session
	}
	return session + ":" + agent
}
