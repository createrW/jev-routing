package byok

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"jevrouting/internal/ledger"
	"jevrouting/internal/ssrf"
)

const (
	maxUpstreamRespBytes  = 16 << 20
	maxUpstreamErrorBytes = 64 << 10
	anthropicVersion      = "2023-06-01"
)

type attemptOutcome struct {
	UsageState      string
	Outcome         string
	StatusCode      int
	ErrorCode       string
	ErrorMessage    string
	PromptTokens    int64
	CompletionTokens int64
	DeliveredBytes  int64
	FirstContentAt  time.Time
	CompletedAt     time.Time
	// Retryable 仅在未向客户端输出任何字节、未取消且上游状态明确失败（如建连拒绝或 HTTP 4xx/5xx）时为 true。
	Retryable bool
	// ResponseBody 为非流式 200 时转换后的 OpenAI JSON 响应体。
	ResponseBody []byte
}

func openAIChatURL(baseURL string) string {
	u := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(u, "/chat/completions") {
		return u
	}
	if strings.HasSuffix(u, "/v1") {
		return u + "/chat/completions"
	}
	return u + "/v1/chat/completions"
}

func anthropicMessagesURL(baseURL string) string {
	u := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(u, "/v1/messages") {
		return u
	}
	if strings.HasSuffix(u, "/v1") {
		return u + "/messages"
	}
	return u + "/v1/messages"
}

func buildUpstreamRequest(ctx context.Context, conn RuntimeConnection, secret, bareModel string, cr *CanonicalRequest, maxOut int64, reqID string) (*http.Request, error) {
	switch conn.Protocol {
	case ProtocolAnthropicMessages:
		payload, err := buildAnthropicPayload(bareModel, cr, maxOut)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, anthropicMessagesURL(conn.BaseURL), bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", secret)
		req.Header.Set("anthropic-version", anthropicVersion)
		req.Header.Set("x-jev-request-id", reqID)
		if cr.Stream {
			req.Header.Set("Accept", "text/event-stream")
		}
		return req, nil

	case ProtocolOpenAIChatCompletions:
		payload, err := buildOpenAIPayload(bareModel, cr, maxOut)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, openAIChatURL(conn.BaseURL), bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		req.Header.Set("x-jev-request-id", reqID)
		if cr.Stream {
			req.Header.Set("Accept", "text/event-stream")
		}
		return req, nil

	default:
		return nil, fmt.Errorf("unsupported protocol %q", conn.Protocol)
	}
}

func buildOpenAIPayload(bareModel string, cr *CanonicalRequest, maxOut int64) ([]byte, error) {
	out := make(map[string]any, len(cr.RawPassthrough)+6)
	for k, v := range cr.RawPassthrough {
		out[k] = v
	}
	out["model"] = bareModel
	out["messages"] = cr.Messages
	out["max_tokens"] = maxOut
	if cr.Stream {
		out["stream"] = true
		out["stream_options"] = map[string]bool{"include_usage": true}
	} else {
		out["stream"] = false
	}
	return json.Marshal(out)
}

func buildAnthropicPayload(bareModel string, cr *CanonicalRequest, maxOut int64) ([]byte, error) {
	var systemParts []string
	type anthMessage struct {
		Role    string `json:"role"`
		Content []any  `json:"content"`
	}
	var anthMsgs []anthMessage
	appendMsg := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if len(anthMsgs) > 0 && anthMsgs[len(anthMsgs)-1].Role == role {
			anthMsgs[len(anthMsgs)-1].Content = append(anthMsgs[len(anthMsgs)-1].Content, blocks...)
			return
		}
		anthMsgs = append(anthMsgs, anthMessage{Role: role, Content: blocks})
	}

	for _, m := range cr.Messages {
		switch m.Role {
		case "system", "developer":
			txt, _, _ := parseMessageParts(m.Content)
			if txt != "" {
				systemParts = append(systemParts, txt)
			}
		case "user":
			blocks, err := openAIContentToAnthropic(m.Content)
			if err != nil {
				return nil, err
			}
			appendMsg("user", blocks)
		case "assistant":
			var blocks []any
			txt, _, _ := parseMessageParts(m.Content)
			if txt != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": txt})
			}
			for _, tc := range m.ToolCalls {
				var input any = map[string]any{}
				if strings.TrimSpace(tc.Function.Arguments) != "" {
					var parsed any
					if err := json.Unmarshal([]byte(tc.Function.Arguments), &parsed); err == nil {
						input = parsed
					}
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Function.Name,
					"input": input,
				})
			}
			appendMsg("assistant", blocks)
		case "tool":
			txt, _, _ := parseMessageParts(m.Content)
			appendMsg("user", []any{map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     txt,
			}})
		}
	}

	payload := map[string]any{
		"model":      bareModel,
		"max_tokens": maxOut,
		"messages":   anthMsgs,
		"stream":     cr.Stream,
	}
	if len(systemParts) > 0 {
		payload["system"] = strings.Join(systemParts, "\n\n")
	}
	if v, ok := cr.RawPassthrough["temperature"]; ok {
		payload["temperature"] = v
	}
	if v, ok := cr.RawPassthrough["top_p"]; ok {
		payload["top_p"] = v
	}
	if v, ok := cr.RawPassthrough["stop"]; ok {
		var s string
		var arr []string
		if json.Unmarshal(v, &s) == nil && s != "" {
			payload["stop_sequences"] = []string{s}
		} else if json.Unmarshal(v, &arr) == nil && len(arr) > 0 {
			payload["stop_sequences"] = arr
		}
	}
	if v, ok := cr.RawPassthrough["tools"]; ok && string(v) != "null" {
		var openTools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if json.Unmarshal(v, &openTools) == nil && len(openTools) > 0 {
			anthTools := make([]map[string]any, 0, len(openTools))
			for _, t := range openTools {
				schema := t.Function.Parameters
				if len(bytes.TrimSpace(schema)) == 0 {
					schema = json.RawMessage(`{"type":"object","properties":{}}`)
				}
				entry := map[string]any{
					"name":         t.Function.Name,
					"input_schema": schema,
				}
				if t.Function.Description != "" {
					entry["description"] = t.Function.Description
				}
				anthTools = append(anthTools, entry)
			}
			payload["tools"] = anthTools
		}
	}
	if v, ok := cr.RawPassthrough["tool_choice"]; ok && string(v) != "null" {
		var strChoice string
		if json.Unmarshal(v, &strChoice) == nil {
			switch strChoice {
			case "auto":
				payload["tool_choice"] = map[string]any{"type": "auto"}
			case "required":
				payload["tool_choice"] = map[string]any{"type": "any"}
			case "none":
				payload["tool_choice"] = map[string]any{"type": "none"}
			}
		} else {
			var objChoice struct {
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if json.Unmarshal(v, &objChoice) == nil && objChoice.Function.Name != "" {
				payload["tool_choice"] = map[string]any{"type": "tool", "name": objChoice.Function.Name}
			}
		}
	}
	return json.Marshal(payload)
}

func openAIContentToAnthropic(raw json.RawMessage) ([]any, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(t, &s) == nil {
		return []any{map[string]any{"type": "text", "text": s}}, nil
	}
	var parts []ContentPart
	if err := json.Unmarshal(t, &parts); err != nil {
		return nil, err
	}
	var blocks []any
	for _, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
		case "image_url":
			if p.ImageURL == nil || p.ImageURL.URL == "" {
				continue
			}
			u := p.ImageURL.URL
			if strings.HasPrefix(u, "data:") {
				meta, data, ok := strings.Cut(strings.TrimPrefix(u, "data:"), ",")
				if ok {
					mediaType, _, _ := strings.Cut(meta, ";")
					if mediaType == "" {
						mediaType = "image/png"
					}
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mediaType,
							"data":       data,
						},
					})
					continue
				}
			}
			blocks = append(blocks, map[string]any{
				"type":   "image",
				"source": map[string]any{"type": "url", "url": u},
			})
		}
	}
	return blocks, nil
}

// classifyDialError 区分“建连前明确失败（可安全 fallback）”与“状态不明超时/断连（严禁盲目重试）”。
func classifyDialError(ctx context.Context, err error, now time.Time) attemptOutcome {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return attemptOutcome{
				UsageState:   ledger.UsageAmbiguous,
				Outcome:      "timeout",
				StatusCode:   http.StatusGatewayTimeout,
				ErrorCode:    "upstream_timeout",
				ErrorMessage: "upstream request timed out",
				CompletedAt:  now,
				Retryable:    false,
			}
		}
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "client_disconnect",
			StatusCode:   499,
			ErrorCode:    "request_cancelled",
			ErrorMessage: "request was cancelled",
			CompletedAt:  now,
			Retryable:    false,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "timeout",
			StatusCode:   http.StatusGatewayTimeout,
			ErrorCode:    "upstream_timeout",
			ErrorMessage: "upstream request timed out",
			CompletedAt:  now,
			Retryable:    false,
		}
	}
	if errors.Is(err, ssrf.ErrBlockedHost) || errors.Is(err, ssrf.ErrInvalidURL) {
		return attemptOutcome{
			UsageState:   ledger.UsageNoneDefinitive,
			Outcome:      "provider_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "ssrf_blocked",
			ErrorMessage: err.Error(),
			CompletedAt:  now,
			Retryable:    true,
		}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return attemptOutcome{
			UsageState:   ledger.UsageNoneDefinitive,
			Outcome:      "provider_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "upstream_unreachable",
			ErrorMessage: "failed to connect to upstream",
			CompletedAt:  now,
			Retryable:    true,
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return attemptOutcome{
			UsageState:   ledger.UsageNoneDefinitive,
			Outcome:      "provider_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "upstream_dns_error",
			ErrorMessage: "upstream DNS resolution failed",
			CompletedAt:  now,
			Retryable:    true,
		}
	}
	// 其他传输层错误可能已向对端发出了请求，按状态不明处理，禁止盲目重试。
	return attemptOutcome{
		UsageState:   ledger.UsageAmbiguous,
		Outcome:      "midstream_error",
		StatusCode:   http.StatusBadGateway,
		ErrorCode:    "upstream_transport_error",
		ErrorMessage: err.Error(),
		CompletedAt:  now,
		Retryable:    false,
	}
}

func handleNonOKResponse(resp *http.Response, now time.Time) attemptOutcome {
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxUpstreamErrorBytes))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return attemptOutcome{
			UsageState:   ledger.UsageNoneDefinitive,
			Outcome:      "provider_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "upstream_redirect_rejected",
			ErrorMessage: fmt.Sprintf("upstream returned redirect %d which is not allowed", resp.StatusCode),
			CompletedAt:  now,
			Retryable:    true,
		}
	}
	if resp.StatusCode == http.StatusGatewayTimeout || resp.StatusCode == http.StatusRequestTimeout {
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "timeout",
			StatusCode:   resp.StatusCode,
			ErrorCode:    "upstream_timeout",
			ErrorMessage: fmt.Sprintf("upstream returned status %d", resp.StatusCode),
			CompletedAt:  now,
			Retryable:    false,
		}
	}
	return attemptOutcome{
		UsageState:   ledger.UsageNoneDefinitive,
		Outcome:      "provider_error",
		StatusCode:   resp.StatusCode,
		ErrorCode:    fmt.Sprintf("upstream_%d", resp.StatusCode),
		ErrorMessage: fmt.Sprintf("upstream returned status %d", resp.StatusCode),
		CompletedAt:  now,
		Retryable:    true,
	}
}

func handleNonStreamSuccess(conn RuntimeConnection, bareModel, reqID string, resp *http.Response, now time.Time) attemptOutcome {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamRespBytes+1))
	if err != nil {
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "midstream_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "upstream_read_error",
			ErrorMessage: err.Error(),
			CompletedAt:  now,
			Retryable:    false,
		}
	}
	if len(raw) > maxUpstreamRespBytes {
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "midstream_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "response_too_large",
			ErrorMessage: "upstream response exceeded size limit",
			CompletedAt:  now,
			Retryable:    false,
		}
	}

	switch conn.Protocol {
	case ProtocolAnthropicMessages:
		return parseAnthropicNonStream(bareModel, reqID, raw, now)
	case ProtocolOpenAIChatCompletions:
		return parseOpenAINonStream(bareModel, reqID, raw, now)
	default:
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "midstream_error",
			StatusCode:   http.StatusInternalServerError,
			ErrorCode:    "unsupported_protocol",
			ErrorMessage: "unsupported protocol",
			CompletedAt:  now,
		}
	}
}

func parseOpenAINonStream(bareModel, reqID string, raw []byte, now time.Time) attemptOutcome {
	var parsed struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content   *string `json:"content"`
				Reasoning *string `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "midstream_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "invalid_upstream_json",
			ErrorMessage: "invalid JSON from upstream",
			CompletedAt:  now,
			Retryable:    false,
		}
	}
	out := attemptOutcome{
		StatusCode:   http.StatusOK,
		CompletedAt:  now,
		ResponseBody: raw,
	}
	for _, ch := range parsed.Choices {
		if ch.Message.Content != nil && *ch.Message.Content != "" {
			out.DeliveredBytes += int64(len(*ch.Message.Content))
		}
		if ch.Message.Reasoning != nil && *ch.Message.Reasoning != "" {
			out.DeliveredBytes += int64(len(*ch.Message.Reasoning))
		}
	}
	if out.DeliveredBytes > 0 {
		out.FirstContentAt = now
	}
	if parsed.Usage != nil && (parsed.Usage.PromptTokens > 0 || parsed.Usage.CompletionTokens > 0) {
		out.UsageState = ledger.UsageReported
		out.Outcome = "success"
		out.PromptTokens = parsed.Usage.PromptTokens
		out.CompletionTokens = parsed.Usage.CompletionTokens
	} else {
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "no_usage"
	}
	return out
}

func parseAnthropicNonStream(bareModel, reqID string, raw []byte, now time.Time) attemptOutcome {
	var anth struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      *struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &anth); err != nil {
		return attemptOutcome{
			UsageState:   ledger.UsageAmbiguous,
			Outcome:      "midstream_error",
			StatusCode:   http.StatusBadGateway,
			ErrorCode:    "invalid_upstream_json",
			ErrorMessage: "invalid Anthropic JSON response",
			CompletedAt:  now,
			Retryable:    false,
		}
	}

	var textBuf strings.Builder
	var toolCalls []map[string]any
	for _, blk := range anth.Content {
		switch blk.Type {
		case "text":
			textBuf.WriteString(blk.Text)
		case "tool_use":
			args := "{}"
			if len(bytes.TrimSpace(blk.Input)) > 0 {
				args = string(bytes.TrimSpace(blk.Input))
			}
			toolCalls = append(toolCalls, map[string]any{
				"index": len(toolCalls),
				"id":    blk.ID,
				"type":  "function",
				"function": map[string]any{
					"name":      blk.Name,
					"arguments": args,
				},
			})
		}
	}

	msg := map[string]any{"role": "assistant"}
	text := textBuf.String()
	if text != "" || len(toolCalls) == 0 {
		msg["content"] = text
	} else {
		msg["content"] = nil
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}

	id := anth.ID
	if id == "" {
		id = reqID
	}
	model := anth.Model
	if model == "" {
		model = bareModel
	}

	var promptTok, compTok int64
	if anth.Usage != nil {
		promptTok = anth.Usage.InputTokens + anth.Usage.CacheCreationInputTokens + anth.Usage.CacheReadInputTokens
		compTok = anth.Usage.OutputTokens
	}
	oai := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": now.Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": mapAnthropicStopReason(anth.StopReason),
		}},
		"usage": map[string]any{
			"prompt_tokens":     promptTok,
			"completion_tokens": compTok,
			"total_tokens":      promptTok + compTok,
		},
	}
	oaiBytes, _ := json.Marshal(oai)
	out := attemptOutcome{
		StatusCode:     http.StatusOK,
		CompletedAt:    now,
		ResponseBody:   oaiBytes,
		DeliveredBytes: int64(len(text)),
	}
	if out.DeliveredBytes > 0 || len(toolCalls) > 0 {
		out.FirstContentAt = now
	}
	if promptTok > 0 || compTok > 0 {
		out.UsageState = ledger.UsageReported
		out.Outcome = "success"
		out.PromptTokens = promptTok
		out.CompletionTokens = compTok
	} else {
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "no_usage"
	}
	return out
}

func mapAnthropicStopReason(r string) string {
	switch r {
	case "end_turn", "stop_sequence", "":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return "stop"
	}
}

type sseEvent struct {
	Event string
	Data  string
}

// readSSEEvent 从流中读取单个 SSE 事件块（按空行分隔）。
func readSSEEvent(br *bufio.Reader) (sseEvent, error) {
	var ev sseEvent
	var dataLines []string
	hasContent := false
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				if hasContent {
					ev.Data = strings.Join(dataLines, "\n")
					return ev, nil
				}
				continue
			}
			if strings.HasPrefix(trimmed, ":") {
				// SSE 注释行（如 keep-alive），跳过
				if err != nil {
					return ev, err
				}
				continue
			}
			hasContent = true
			if strings.HasPrefix(trimmed, "event:") {
				ev.Event = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			} else if strings.HasPrefix(trimmed, "data:") {
				val := strings.TrimPrefix(trimmed, "data:")
				if strings.HasPrefix(val, " ") {
					val = val[1:]
				}
				dataLines = append(dataLines, val)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) && hasContent {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			return ev, err
		}
	}
}

func streamOpenAIToOpenAI(
	ctx context.Context,
	cancel context.CancelFunc,
	resp *http.Response,
	w *bufio.Writer,
	idleTimeout time.Duration,
	nowFn func() time.Time,
) attemptOutcome {
	defer resp.Body.Close()
	out := attemptOutcome{StatusCode: http.StatusOK}
	br := bufio.NewReaderSize(resp.Body, 32*1024)

	idleTimer := newIdleWatchdog(idleTimeout, cancel)
	defer idleTimer.Stop()

	cleanDone := false
	clientDisconnected := false
	midstreamErr := false

	writeChunk := func(rawLine string) bool {
		if _, err := fmt.Fprintf(w, "data: %s\n\n", rawLine); err != nil {
			clientDisconnected = true
			cancel()
			return false
		}
		if err := w.Flush(); err != nil {
			clientDisconnected = true
			cancel()
			return false
		}
		return true
	}

	for {
		idleTimer.Reset()
		ev, err := readSSEEvent(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if ctx.Err() != nil {
				break
			}
			midstreamErr = true
			break
		}
		if ev.Data == "" {
			continue
		}
		if ev.Data == "[DONE]" {
			cleanDone = true
			if !writeChunk("[DONE]") {
				break
			}
			break
		}
		var chunk struct {
			Error any `json:"error"`
			Choices []struct {
				Delta *struct {
					Content   *string `json:"content"`
					Reasoning *string `json:"reasoning"`
					Refusal   *string `json:"refusal"`
					ToolCalls []any   `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(ev.Data), &chunk) == nil {
			if chunk.Error != nil {
				midstreamErr = true
				_ = writeChunk(ev.Data)
				break
			}
			for _, ch := range chunk.Choices {
				if ch.Delta == nil {
					continue
				}
				n := ptrStrLen(ch.Delta.Content) + ptrStrLen(ch.Delta.Reasoning) + ptrStrLen(ch.Delta.Refusal)
				hasTools := len(ch.Delta.ToolCalls) > 0
				if n > 0 || hasTools {
					out.DeliveredBytes += int64(n)
					if out.FirstContentAt.IsZero() {
						out.FirstContentAt = nowFn()
					}
				}
			}
			if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
				out.PromptTokens = chunk.Usage.PromptTokens
				out.CompletionTokens = chunk.Usage.CompletionTokens
			}
		}
		if !writeChunk(ev.Data) {
			break
		}
	}

	out.CompletedAt = nowFn()
	switch {
	case clientDisconnected || errors.Is(ctx.Err(), context.Canceled):
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "client_disconnect"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "timeout"
	case midstreamErr || !cleanDone:
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "midstream_error"
	case out.PromptTokens == 0 && out.CompletionTokens == 0:
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "no_usage"
	default:
		out.UsageState = ledger.UsageReported
		out.Outcome = "success"
	}
	return out
}

func streamAnthropicToOpenAI(
	ctx context.Context,
	cancel context.CancelFunc,
	resp *http.Response,
	bareModel string,
	reqID string,
	w *bufio.Writer,
	idleTimeout time.Duration,
	nowFn func() time.Time,
) attemptOutcome {
	defer resp.Body.Close()
	out := attemptOutcome{StatusCode: http.StatusOK}
	br := bufio.NewReaderSize(resp.Body, 32*1024)

	idleTimer := newIdleWatchdog(idleTimeout, cancel)
	defer idleTimer.Stop()

	msgID := reqID
	modelName := bareModel
	created := nowFn().Unix()
	blockToToolIdx := map[int]int{}
	nextToolIdx := 0

	cleanStop := false
	clientDisconnected := false
	midstreamErr := false

	writeJSONChunk := func(v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			clientDisconnected = true
			cancel()
			return false
		}
		if err := w.Flush(); err != nil {
			clientDisconnected = true
			cancel()
			return false
		}
		return true
	}

	writeDone := func() bool {
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			clientDisconnected = true
			cancel()
			return false
		}
		if err := w.Flush(); err != nil {
			clientDisconnected = true
			cancel()
			return false
		}
		return true
	}

	makeChunk := func(delta map[string]any, finishReason any) map[string]any {
		return map[string]any{
			"id":      msgID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelName,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishReason,
			}},
		}
	}

	for {
		idleTimer.Reset()
		ev, err := readSSEEvent(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if ctx.Err() != nil {
				break
			}
			midstreamErr = true
			break
		}
		if ev.Data == "" {
			continue
		}

		var base struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(ev.Data), &base) != nil {
			continue
		}
		evType := base.Type
		if evType == "" {
			evType = ev.Event
		}

		switch evType {
		case "ping":
			// 忽略 Anthropic ping 心跳帧，绝不计入 TTFT
			continue

		case "message_start":
			var ms struct {
				Message struct {
					ID    string `json:"id"`
					Model string `json:"model"`
					Usage *struct {
						InputTokens              int64 `json:"input_tokens"`
						OutputTokens             int64 `json:"output_tokens"`
						CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
						CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal([]byte(ev.Data), &ms) == nil {
				if ms.Message.ID != "" {
					msgID = ms.Message.ID
				}
				if ms.Message.Model != "" {
					modelName = ms.Message.Model
				}
				if ms.Message.Usage != nil {
					out.PromptTokens = ms.Message.Usage.InputTokens +
						ms.Message.Usage.CacheCreationInputTokens +
						ms.Message.Usage.CacheReadInputTokens
					if ms.Message.Usage.OutputTokens > 0 {
						out.CompletionTokens = ms.Message.Usage.OutputTokens
					}
				}
			}
			if !writeJSONChunk(makeChunk(map[string]any{"role": "assistant"}, nil)) {
				goto done
			}

		case "content_block_start":
			var cbs struct {
				Index        int `json:"index"`
				ContentBlock struct {
					Type string `json:"type"`
					Text string `json:"text"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
			}
			if json.Unmarshal([]byte(ev.Data), &cbs) == nil {
				switch cbs.ContentBlock.Type {
				case "tool_use":
					tcIdx := nextToolIdx
					nextToolIdx++
					blockToToolIdx[cbs.Index] = tcIdx
					if out.FirstContentAt.IsZero() {
						out.FirstContentAt = nowFn()
					}
					if !writeJSONChunk(makeChunk(map[string]any{
						"tool_calls": []map[string]any{{
							"index": tcIdx,
							"id":    cbs.ContentBlock.ID,
							"type":  "function",
							"function": map[string]any{
								"name":      cbs.ContentBlock.Name,
								"arguments": "",
							},
						}},
					}, nil)) {
						goto done
					}
				case "text":
					if cbs.ContentBlock.Text != "" {
						out.DeliveredBytes += int64(len(cbs.ContentBlock.Text))
						if out.FirstContentAt.IsZero() {
							out.FirstContentAt = nowFn()
						}
						if !writeJSONChunk(makeChunk(map[string]any{"content": cbs.ContentBlock.Text}, nil)) {
							goto done
						}
					}
				}
			}

		case "content_block_delta":
			var cbd struct {
				Index int `json:"index"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					PartialJSON string `json:"partial_json"`
					Thinking    string `json:"thinking"`
				} `json:"delta"`
			}
			if json.Unmarshal([]byte(ev.Data), &cbd) == nil {
				switch cbd.Delta.Type {
				case "text_delta":
					if cbd.Delta.Text != "" {
						out.DeliveredBytes += int64(len(cbd.Delta.Text))
						if out.FirstContentAt.IsZero() {
							out.FirstContentAt = nowFn()
						}
						if !writeJSONChunk(makeChunk(map[string]any{"content": cbd.Delta.Text}, nil)) {
							goto done
						}
					}
				case "input_json_delta":
					if cbd.Delta.PartialJSON != "" {
						tcIdx := blockToToolIdx[cbd.Index]
						out.DeliveredBytes += int64(len(cbd.Delta.PartialJSON))
						if out.FirstContentAt.IsZero() {
							out.FirstContentAt = nowFn()
						}
						if !writeJSONChunk(makeChunk(map[string]any{
							"tool_calls": []map[string]any{{
								"index": tcIdx,
								"function": map[string]any{
									"arguments": cbd.Delta.PartialJSON,
								},
							}},
						}, nil)) {
							goto done
						}
					}
				case "thinking_delta":
					if cbd.Delta.Thinking != "" {
						out.DeliveredBytes += int64(len(cbd.Delta.Thinking))
						if out.FirstContentAt.IsZero() {
							out.FirstContentAt = nowFn()
						}
						if !writeJSONChunk(makeChunk(map[string]any{"reasoning": cbd.Delta.Thinking}, nil)) {
							goto done
						}
					}
				}
			}

		case "message_delta":
			var md struct {
				Delta struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
				Usage *struct {
					InputTokens  int64 `json:"input_tokens"`
					OutputTokens int64 `json:"output_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal([]byte(ev.Data), &md) == nil {
				if md.Usage != nil {
					if md.Usage.InputTokens > 0 {
						out.PromptTokens = md.Usage.InputTokens
					}
					if md.Usage.OutputTokens > 0 {
						out.CompletionTokens = md.Usage.OutputTokens
					}
				}
				if !writeJSONChunk(makeChunk(map[string]any{}, mapAnthropicStopReason(md.Delta.StopReason))) {
					goto done
				}
			}

		case "message_stop":
			cleanStop = true
			if out.PromptTokens > 0 || out.CompletionTokens > 0 {
				usageChunk := map[string]any{
					"id":      msgID,
					"object":  "chat.completion.chunk",
					"created": created,
					"model":   modelName,
					"choices": []any{},
					"usage": map[string]any{
						"prompt_tokens":     out.PromptTokens,
						"completion_tokens": out.CompletionTokens,
						"total_tokens":      out.PromptTokens + out.CompletionTokens,
					},
				}
				if !writeJSONChunk(usageChunk) {
					goto done
				}
			}
			writeDone()
			goto done

		case "error":
			midstreamErr = true
			var errObj any
			if json.Unmarshal([]byte(ev.Data), &errObj) == nil {
				_ = writeJSONChunk(map[string]any{"error": errObj})
			}
			goto done
		}
	}

done:
	out.CompletedAt = nowFn()
	switch {
	case clientDisconnected || errors.Is(ctx.Err(), context.Canceled):
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "client_disconnect"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "timeout"
	case midstreamErr || !cleanStop:
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "midstream_error"
	case out.PromptTokens == 0 && out.CompletionTokens == 0:
		out.UsageState = ledger.UsageAmbiguous
		out.Outcome = "no_usage"
	default:
		out.UsageState = ledger.UsageReported
		out.Outcome = "success"
	}
	return out
}

func ptrStrLen(s *string) int {
	if s == nil {
		return 0
	}
	return len(*s)
}

type idleWatchdog struct {
	d     time.Duration
	timer *time.Timer
}

func newIdleWatchdog(d time.Duration, cancel context.CancelFunc) *idleWatchdog {
	if d <= 0 {
		return &idleWatchdog{}
	}
	return &idleWatchdog{
		d:     d,
		timer: time.AfterFunc(d, cancel),
	}
}

func (w *idleWatchdog) Reset() {
	if w.timer != nil {
		w.timer.Reset(w.d)
	}
}

func (w *idleWatchdog) Stop() {
	if w.timer != nil {
		w.timer.Stop()
	}
}
