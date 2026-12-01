package mockllm

import (
	"encoding/json"
	"strings"
)

// 确定性 usage 公式（docs/dev/mockllm.md）：
//
//	prompt_tokens     = ceil(文本字节数 / 4) + PerMessageTokens × 消息数 + ImageTokens × 图片数
//	completion_tokens = 实际生成的 token 数
//
// 文本字节数统计：字符串 content、text 片段、assistant tool_calls 的名称与参数、
// 其他未知片段的原始 JSON，以及请求 tools 数组的原始 JSON。
const (
	PerMessageTokens = 3
	ImageTokens      = 765
)

// ChatRequest 是 mockllm 理解的 OpenAI chat completions 请求子集。
type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []ChatMessage   `json:"messages"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	Tools               json.RawMessage `json:"tools,omitempty"`
}

// StreamOptions 对应 OpenAI 的 stream_options。
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatMessage 是一条对话消息；Content 可以是字符串、片段数组或 null。
type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}

// ToolCall 是 assistant 消息里的工具调用。
type ToolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// messageText 返回消息中的文本与图片数；未知片段按原始 JSON 计入文本。
func messageText(raw json.RawMessage) (text string, images int) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", 0
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, 0
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		// 结构未知：整体按原始字节计入。
		return trimmed, 0
	}
	var b strings.Builder
	for _, p := range parts {
		var cp contentPart
		if err := json.Unmarshal(p, &cp); err != nil {
			b.Write(p)
			continue
		}
		switch cp.Type {
		case "text":
			b.WriteString(cp.Text)
		case "image_url":
			images++
		default:
			b.Write(p)
		}
	}
	return b.String(), images
}

// lastUserText 返回最后一条 user 消息的文本，用于解析故障标记。
func lastUserText(msgs []ChatMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			t, _ := messageText(msgs[i].Content)
			return t
		}
	}
	return ""
}

// PromptTokens 按确定性公式计算请求的 prompt token 数。
func PromptTokens(req *ChatRequest) int {
	textBytes := 0
	images := 0
	for _, m := range req.Messages {
		t, n := messageText(m.Content)
		textBytes += len(t)
		images += n
		for _, tc := range m.ToolCalls {
			textBytes += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	if tools := strings.TrimSpace(string(req.Tools)); tools != "" && tools != "null" {
		textBytes += len(tools)
	}
	return ceilDiv(textBytes, 4) + PerMessageTokens*len(req.Messages) + ImageTokens*images
}

func ceilDiv(a, b int) int {
	if a <= 0 {
		return 0
	}
	return (a + b - 1) / b
}

// AnthropicRequest 是 mockllm 理解的 Anthropic /v1/messages 请求子集。
type AnthropicRequest struct {
	Model     string             `json:"model"`
	System    json.RawMessage    `json:"system,omitempty"`
	Messages  []AnthropicMessage `json:"messages"`
	MaxTokens int                `json:"max_tokens"`
	Stream    bool               `json:"stream,omitempty"`
	Tools     json.RawMessage    `json:"tools,omitempty"`
}

// AnthropicMessage 是一条 Anthropic 对话消息。
type AnthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text,omitempty"`
	Name    string          `json:"name,omitempty"`
	Input   json.RawMessage `json:"input,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
}

func anthropicContentText(raw json.RawMessage) (text string, images int) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", 0
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, 0
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return trimmed, 0
	}
	var b strings.Builder
	for _, blk := range blocks {
		var ab anthropicBlock
		if err := json.Unmarshal(blk, &ab); err != nil {
			b.Write(blk)
			continue
		}
		switch ab.Type {
		case "text":
			b.WriteString(ab.Text)
		case "image":
			images++
		case "tool_use":
			b.WriteString(ab.Name)
			b.Write(ab.Input)
		case "tool_result":
			t, img := anthropicContentText(ab.Content)
			b.WriteString(t)
			images += img
		default:
			b.Write(blk)
		}
	}
	return b.String(), images
}

func anthropicLastUserText(msgs []AnthropicMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			t, _ := anthropicContentText(msgs[i].Content)
			return t
		}
	}
	return ""
}

// AnthropicPromptTokens 按与 OpenAI 路径一致的确定性公式估算 Anthropic 请求的 input_tokens。
func AnthropicPromptTokens(req *AnthropicRequest) int {
	textBytes := 0
	images := 0
	msgCount := len(req.Messages)
	if sys := strings.TrimSpace(string(req.System)); sys != "" && sys != "null" {
		t, n := anthropicContentText(req.System)
		textBytes += len(t)
		images += n
		msgCount++
	}
	for _, m := range req.Messages {
		t, n := anthropicContentText(m.Content)
		textBytes += len(t)
		images += n
	}
	if tools := strings.TrimSpace(string(req.Tools)); tools != "" && tools != "null" {
		textBytes += len(tools)
	}
	return ceilDiv(textBytes, 4) + PerMessageTokens*msgCount + ImageTokens*images
}
