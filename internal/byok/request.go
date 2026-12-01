package byok

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"jevrouting/internal/pricing"
)

const maxModelBytes = 128

// ChatMessage 表示规范化后的一条对话消息。
type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
}

// ToolCall 表示 assistant 发起的工具调用。
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ContentPart 表示多模态消息内容片段。
type ContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail,omitempty"`
	} `json:"image_url,omitempty"`
}

// CanonicalRequest 是解析与校验后的 OpenAI chat completions 请求。
type CanonicalRequest struct {
	RawPassthrough  map[string]json.RawMessage
	Model           string
	Messages        []ChatMessage
	Stream          bool
	ClientMaxOutput int64
	Shape           pricing.PromptShape
	NeedsTools      bool
	NeedsVision     bool
	NeedsJSON       bool
	LastUserMessage string
	HasImages       bool
	PromptBytes     int
}

var validRoles = map[string]bool{
	"system": true, "developer": true, "user": true, "assistant": true, "tool": true,
}

var passthroughFields = map[string]bool{
	"temperature": true, "top_p": true, "stop": true,
	"presence_penalty": true, "frequency_penalty": true, "logit_bias": true,
	"logprobs": true, "top_logprobs": true, "user": true,
	"tools": true, "tool_choice": true, "parallel_tool_calls": true,
	"response_format": true, "seed": true, "reasoning_effort": true,
}

var promptBearingFields = []string{"response_format", "tool_choice", "stop", "logit_bias", "user"}

var rejectedFields = map[string]string{
	"modalities":         "audio/multimodal output is not supported",
	"audio":              "audio output is not supported",
	"prediction":         "predicted outputs change billing and are not supported",
	"web_search_options": "built-in web search is billed separately and is not supported",
	"functions":          "use tools instead of the legacy functions field",
	"function_call":      "use tool_choice instead of the legacy function_call field",
}

// ParseChatRequest 解析并校验 OpenAI /v1/chat/completions 请求体。
func ParseChatRequest(body []byte) (*CanonicalRequest, *ValidationError) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: "request body is required"}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: "request body must be a JSON object"}
	}
	cr := &CanonicalRequest{
		RawPassthrough: make(map[string]json.RawMessage),
		PromptBytes:    len(body),
	}
	for k, v := range raw {
		if why, bad := rejectedFields[k]; bad {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: fmt.Sprintf("field %q: %s", k, why)}
		}
		if passthroughFields[k] {
			cr.RawPassthrough[k] = v
		}
	}
	for _, k := range promptBearingFields {
		if v, ok := raw[k]; ok && string(v) != "null" {
			cr.Shape.PassthroughBytes += int64(len(v))
		}
	}
	if v, ok := raw["service_tier"]; ok && string(v) != "null" {
		var tier string
		if json.Unmarshal(v, &tier) != nil || (tier != "auto" && tier != "default") {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: "service_tier other than auto/default is not supported"}
		}
	}
	if err := json.Unmarshal(raw["model"], &cr.Model); err != nil || strings.TrimSpace(cr.Model) == "" {
		return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: `model is required ("auto", "<model>", or "<connection_id>/<model>")`}
	}
	cr.Model = strings.TrimSpace(cr.Model)
	if len(cr.Model) > maxModelBytes {
		return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: fmt.Sprintf("model is too long (max %d bytes)", maxModelBytes)}
	}
	if v, ok := raw["n"]; ok && string(v) != "null" {
		var n int
		if json.Unmarshal(v, &n) != nil || n != 1 {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: "n must be 1"}
		}
	}
	if v, ok := raw["stream"]; ok && string(v) != "null" {
		if json.Unmarshal(v, &cr.Stream) != nil {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: "stream must be a boolean"}
		}
	}
	for _, f := range []string{"max_tokens", "max_completion_tokens"} {
		v, ok := raw[f]
		if !ok || string(v) == "null" {
			continue
		}
		var n int64
		if json.Unmarshal(v, &n) != nil || n < 1 {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: f + " must be a positive integer"}
		}
		if cr.ClientMaxOutput == 0 || n < cr.ClientMaxOutput {
			cr.ClientMaxOutput = n
		}
	}
	if v, ok := raw["response_format"]; ok && string(v) != "null" {
		var rf struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(v, &rf) == nil && (rf.Type == "json_object" || rf.Type == "json_schema") {
			cr.NeedsJSON = true
		}
	}
	if v, ok := raw["tools"]; ok && string(v) != "null" {
		var tools []json.RawMessage
		if json.Unmarshal(v, &tools) != nil {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: "tools must be an array"}
		}
		if len(tools) > 0 {
			cr.NeedsTools = true
			cr.Shape.ToolsJSONBytes = int64(len(v))
		}
	}
	var msgs []ChatMessage
	if err := json.Unmarshal(raw["messages"], &msgs); err != nil || len(msgs) == 0 {
		return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: "messages must be a non-empty array"}
	}
	cr.Messages = msgs
	cr.Shape.Messages = int64(len(msgs))
	for i, m := range msgs {
		if !validRoles[m.Role] {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: fmt.Sprintf("messages[%d]: invalid role %q", i, m.Role)}
		}
		text, images, err := parseMessageParts(m.Content)
		if err != nil {
			return nil, &ValidationError{Status: 400, Code: "invalid_request", Message: fmt.Sprintf("messages[%d]: %v", i, err)}
		}
		cr.Shape.TextBytes += int64(len(text))
		cr.Shape.Images += int64(images)
		for _, tc := range m.ToolCalls {
			cr.Shape.TextBytes += int64(len(tc.Function.Name) + len(tc.Function.Arguments))
		}
		if m.Role == "user" {
			cr.LastUserMessage = text
		}
	}
	cr.HasImages = cr.Shape.Images > 0
	cr.NeedsVision = cr.HasImages
	return cr, nil
}

func parseMessageParts(raw json.RawMessage) (string, int, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return "", 0, nil
	}
	var s string
	if json.Unmarshal(t, &s) == nil {
		return s, 0, nil
	}
	var parts []ContentPart
	if err := json.Unmarshal(t, &parts); err != nil {
		return "", 0, fmt.Errorf("content must be a string or an array of parts")
	}
	var b strings.Builder
	images := 0
	for _, p := range parts {
		switch p.Type {
		case "text":
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		case "image_url":
			images++
		default:
			return "", 0, fmt.Errorf("content part type %q is not supported", p.Type)
		}
	}
	return b.String(), images, nil
}
