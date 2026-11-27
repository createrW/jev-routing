package bifrostadmin

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// TokenUsage 是日志行中的 token 用量。内容日志关闭时 Bifrost 由列重建该字段，估算标记会丢失（见 docs/dev/bifrost-hook-semantics.md）。
type TokenUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

// LogRow 是 Bifrost 日志 API 返回的一行（只取对账需要的字段）。
type LogRow struct {
	ID              string         `json:"id"`
	ParentRequestID *string        `json:"parent_request_id"`
	FallbackIndex   int            `json:"fallback_index"`
	Provider        string         `json:"provider"`
	Model           string         `json:"model"`
	Status          string         `json:"status"` // processing / success / error
	Timestamp       time.Time      `json:"timestamp"`
	VirtualKeyID    *string        `json:"virtual_key_id"`
	Metadata        map[string]any `json:"metadata"`
	Cost            *float64       `json:"cost"`
	TokenUsage      *TokenUsage    `json:"token_usage"`
}

// ListLogs 查询 Bifrost 日志（GET /api/logs）。常用参数：request_id（日志主键精确匹配）、parent_request_id（fallback 行）。
func (c *Client) ListLogs(ctx context.Context, q url.Values) ([]LogRow, error) {
	var out struct {
		Logs []LogRow `json:"logs"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/logs?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Logs, nil
}
