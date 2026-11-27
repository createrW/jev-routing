// Package jev 是 Jev（TypeSafe System One）分类器的可替换适配器（KTD8）。
//
// Jev 只对输入意图分类：我们定义问题（task_type、complexity），由路由器把答案映射为档位。
// 分类概率表示“输入属于某类的概率”，不代表廉价模型能答对的概率。
package jev

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Classifier 对一次请求的输入做分类。实现必须遵守 ctx 的截止时间。
type Classifier interface {
	Classify(ctx context.Context, in Input) (*Result, error)
}

// Input 是分类器的输入。适配器只发送最后一条 user 消息（截断后），system、tool 消息与附件一律不发送。
type Input struct {
	LastUserMessage string
	// HasAttachments 为 true 时（图片、文件等）不外发内容。
	HasAttachments bool
	// MockFault 是 dev 模式下经 x-jev-mock-fault 请求头注入的故障（只对 mock 生效）。
	MockFault string
}

// ChoiceAnswer 是 choice 问题的答案。
type ChoiceAnswer struct {
	Choice        string             `json:"choice"`
	Confidence    float64            `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

// Probability 返回所选项的概率（信任门槛作用在它上面，而不是 confidence）。
func (c ChoiceAnswer) Probability() float64 { return c.Probabilities[c.Choice] }

// ScoreAnswer 是 score 问题的答案；Score 是按概率加权的期望分值，可能落在两个整数之间。
type ScoreAnswer struct {
	Score         float64            `json:"score"`
	Confidence    float64            `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
	Legend        map[string]string  `json:"legend,omitempty"`
}

// Usage 是 Jev 回报的 token 用量（输入计费，输出目前免费）。
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Result 是一次分类的结果（不含任何用户内容）。
type Result struct {
	// Mode 是 real 或 mock。
	Mode       string       `json:"mode"`
	Model      string       `json:"model"`
	TaskType   ChoiceAnswer `json:"task_type"`
	Complexity ScoreAnswer  `json:"complexity"`
	Usage      Usage        `json:"usage"`
	// ContentSent 表示内容是否真的离开了本机（mock 为 false）。
	ContentSent bool          `json:"content_sent"`
	CharsSent   int           `json:"chars_sent"`
	Latency     time.Duration `json:"latency_ns"`
}

// ErrorKind 是类型化的失败原因；路由器把它映射为回退原因码。
type ErrorKind string

// 失败原因。
const (
	KindTimeout          ErrorKind = "timeout"
	KindRateLimited      ErrorKind = "rate_limited"
	KindOverloaded       ErrorKind = "overloaded"
	KindContextExceeded  ErrorKind = "context_exceeded"
	KindBadRequest       ErrorKind = "bad_request"
	KindAuth             ErrorKind = "auth"
	KindPayloadTooLarge  ErrorKind = "payload_too_large"
	KindUnsupportedMedia ErrorKind = "unsupported_media"
	KindValidation       ErrorKind = "validation"
	KindServer           ErrorKind = "server_error"
	KindTransport        ErrorKind = "transport"
	KindInvalidResponse  ErrorKind = "invalid_response"
	KindNotSendable      ErrorKind = "content_not_sendable"
	KindCircuitOpen      ErrorKind = "circuit_open"
	KindDisabled         ErrorKind = "disabled"
)

// Error 是适配器返回的类型化错误。Detail 不包含用户内容。
type Error struct {
	Kind   ErrorKind
	Status int
	Detail string
	Err    error
	// ContentSent/CharsSent 表示请求已发往 Jev 但随后失败（超时、非 200、无效响应等），
	// 供路由追踪如实记录外发事实；请求未发出时为零值。
	ContentSent bool
	CharsSent   int
}

func (e *Error) Error() string {
	s := "jev: " + string(e.Kind)
	if e.Status != 0 {
		s += fmt.Sprintf(" (HTTP %d)", e.Status)
	}
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// KindOf 返回错误的类型（非适配器错误返回空串）。
func KindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}
