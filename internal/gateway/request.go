package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"jevrouting/internal/pricing"
)

// keptFields 是原样保留的 OpenAI chat completions 字段（KTD21）。其余字段中：
// model、max_tokens、max_completion_tokens、stream_options、fallbacks 由 Gate 重写或丢弃；
// rejectedFields 中的字段会改变成本且无法在 W 内界定，直接拒绝；未知字段与 provider 专属参数丢弃。
var keptFields = map[string]bool{
	"messages": true, "stream": true, "temperature": true, "top_p": true, "stop": true,
	"presence_penalty": true, "frequency_penalty": true, "logit_bias": true, "logprobs": true, "top_logprobs": true,
	"user": true, "tools": true, "tool_choice": true, "parallel_tool_calls": true, "response_format": true,
	"seed": true, "reasoning_effort": true,
}

// promptBearingFields 是原样转发、内容会进入 prompt 的字段：它们的字节数计入预留估算（PromptShape.PassthroughBytes）。
var promptBearingFields = []string{"response_format", "tool_choice", "stop", "logit_bias", "user"}

var rejectedFields = map[string]string{
	"modalities":         "audio/multimodal output is not supported",
	"audio":              "audio output is not supported",
	"prediction":         "predicted outputs change billing and are not supported",
	"web_search_options": "built-in web search is billed separately and is not supported",
	"functions":          "use tools instead of the legacy functions field",
	"function_call":      "use tool_choice instead of the legacy function_call field",
}

// canonicalRequest 是规范化后的 chat completions 请求。
type canonicalRequest struct {
	kept            map[string]json.RawMessage
	Model           string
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

type chatMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

var validRoles = map[string]bool{"system": true, "developer": true, "user": true, "assistant": true, "tool": true}

// maxModelBytes 是 model 字符串的长度上限：provider/model 标识不会超过它，
// 同时避免客户端把任意长文本经 requested_model 写入追踪库。
const maxModelBytes = 128

// parseCanonical 解析并规范化请求体；任何不能在预留额内界定的输入都返回 400 invalid_request。
func parseCanonical(body []byte) (*canonicalRequest, *gwError) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, errInvalidRequest("request body is missing or too large to inspect")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errInvalidRequest("request body must be a JSON object")
	}
	c := &canonicalRequest{kept: map[string]json.RawMessage{}, PromptBytes: len(body)}
	for k, v := range raw {
		if why, bad := rejectedFields[k]; bad {
			return nil, errInvalidRequest(fmt.Sprintf("field %q: %s", k, why))
		}
		if keptFields[k] {
			c.kept[k] = v
		}
	}
	for _, k := range promptBearingFields {
		if v, ok := raw[k]; ok && string(v) != "null" {
			c.Shape.PassthroughBytes += int64(len(v))
		}
	}
	if v, ok := raw["service_tier"]; ok {
		var tier string
		if json.Unmarshal(v, &tier) != nil || (tier != "auto" && tier != "default") {
			return nil, errInvalidRequest("service_tier other than auto/default changes billing and is not supported")
		}
	}
	if err := json.Unmarshal(raw["model"], &c.Model); err != nil || strings.TrimSpace(c.Model) == "" {
		return nil, errInvalidRequest(`model is required ("auto" or an approved provider/model id)`)
	}
	if len(c.Model) > maxModelBytes {
		return nil, errInvalidRequest(fmt.Sprintf("model is too long (max %d bytes)", maxModelBytes))
	}
	if v, ok := raw["n"]; ok {
		var n int
		if json.Unmarshal(v, &n) != nil || n != 1 {
			return nil, errInvalidRequest("n must be 1 (multiple choices multiply the cost)")
		}
	}
	if v, ok := raw["stream"]; ok {
		if json.Unmarshal(v, &c.Stream) != nil {
			return nil, errInvalidRequest("stream must be a boolean")
		}
	}
	for _, f := range []string{"max_tokens", "max_completion_tokens"} {
		v, ok := raw[f]
		if !ok || string(v) == "null" {
			continue
		}
		var n int64
		if json.Unmarshal(v, &n) != nil || n < 1 {
			return nil, errInvalidRequest(f + " must be a positive integer")
		}
		if c.ClientMaxOutput == 0 || n < c.ClientMaxOutput {
			c.ClientMaxOutput = n
		}
	}
	if v, ok := raw["response_format"]; ok {
		var rf struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(v, &rf) == nil && (rf.Type == "json_object" || rf.Type == "json_schema") {
			c.NeedsJSON = true
		}
	}
	if v, ok := raw["tools"]; ok && string(v) != "null" {
		var tools []json.RawMessage
		if json.Unmarshal(v, &tools) != nil {
			return nil, errInvalidRequest("tools must be an array")
		}
		if len(tools) > 0 {
			c.NeedsTools = true
			c.Shape.ToolsJSONBytes = int64(len(v))
		}
	}
	var msgs []chatMessage
	if err := json.Unmarshal(raw["messages"], &msgs); err != nil || len(msgs) == 0 {
		return nil, errInvalidRequest("messages must be a non-empty array")
	}
	c.Shape.Messages = int64(len(msgs))
	for i, m := range msgs {
		if !validRoles[m.Role] {
			return nil, errInvalidRequest(fmt.Sprintf("messages[%d]: invalid role %q", i, m.Role))
		}
		text, images, err := messageContent(m.Content)
		if err != nil {
			return nil, errInvalidRequest(fmt.Sprintf("messages[%d]: %v", i, err))
		}
		c.Shape.TextBytes += int64(len(text))
		c.Shape.Images += int64(images)
		for _, tc := range m.ToolCalls {
			c.Shape.TextBytes += int64(len(tc.Function.Name) + len(tc.Function.Arguments))
		}
		if m.Role == "user" {
			c.LastUserMessage = text
		}
	}
	c.HasImages = c.Shape.Images > 0
	c.NeedsVision = c.HasImages
	return c, nil
}

// messageContent 返回消息的文本与图片数；只支持字符串、text 与 image_url 片段。
func messageContent(raw json.RawMessage) (string, int, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return "", 0, nil
	}
	var s string
	if json.Unmarshal(t, &s) == nil {
		return s, 0, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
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

// rewrite 生成发给 Bifrost 的请求体：模型与 fallback 来自已批准链；有效输出上限写入
// max_tokens 与 max_completion_tokens 两个字段；流式请求强制 include_usage（KTD5、KTD21）。
func (c *canonicalRequest) rewrite(model string, fallbacks []string, maxOut int64) ([]byte, error) {
	out := make(map[string]any, len(c.kept)+5)
	for k, v := range c.kept {
		out[k] = v
	}
	out["model"] = model
	if len(fallbacks) > 0 {
		out["fallbacks"] = fallbacks
	}
	out["max_tokens"] = maxOut
	out["max_completion_tokens"] = maxOut
	if c.Stream {
		out["stream"] = true
		out["stream_options"] = map[string]bool{"include_usage": true}
	}
	return json.Marshal(out)
}
