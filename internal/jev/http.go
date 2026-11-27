package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// HTTPConfig 配置真实的 Jev HTTP 适配器。
type HTTPConfig struct {
	BaseURL       string
	APIKey        string
	Model         string
	Deadline      time.Duration
	MaxStateChars int
	DevMode       bool
	HostAllowlist []string
	UserAgent     string
}

// HTTPClassifier 按 docs.typesafe.ai 实现 POST {base}/v1/systemone。
type HTTPClassifier struct {
	cfg      HTTPConfig
	endpoint string
	client   *http.Client
}

// maxResponseBytes 限制读取的响应体大小。
const maxResponseBytes = 1 << 20

// NewHTTP 创建适配器并校验出口地址；HTTP 客户端不跟随重定向、不使用环境代理，
// 因此 Authorization 只会发往配置的主机（KTD8）。
func NewHTTP(cfg HTTPConfig) (*HTTPClassifier, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("jev: API key is required for the real adapter")
	}
	if cfg.Model == "" {
		return nil, errors.New("jev: model is required (pin a versioned id such as jev-1.14.0)")
	}
	if err := ValidateEgress(cfg.BaseURL, cfg.HostAllowlist, cfg.DevMode); err != nil {
		return nil, err
	}
	if cfg.Deadline <= 0 {
		cfg.Deadline = 800 * time.Millisecond
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "jevrouting"
	}
	transport := &http.Transport{
		Proxy:                 nil, // 不读取 HTTP(S)_PROXY
		DialContext:           (&net.Dialer{Timeout: cfg.Deadline, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   cfg.Deadline,
		ResponseHeaderTimeout: cfg.Deadline,
	}
	return &HTTPClassifier{
		cfg:      cfg,
		endpoint: strings.TrimRight(cfg.BaseURL, "/") + "/v1/systemone",
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Classify 发送最后一条 user 消息（预过滤、截断后）与两个问题；不重试（KTD8）。
func (c *HTTPClassifier) Classify(ctx context.Context, in Input) (*Result, error) {
	state, err := PrepareState(in, c.cfg.MaxStateChars)
	if err != nil {
		return nil, err
	}
	body, err := BuildRequest(c.cfg.Model, state)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Deadline)
	defer cancel()
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Kind: KindTransport, Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	chars := utf8.RuneCountInString(state)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, markSent(transportError(ctx, err), chars)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, markSent(transportError(ctx, err), chars)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, markSent(&Error{Kind: KindTransport, Status: resp.StatusCode, Detail: "redirect refused"}, chars)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, markSent(statusError(resp.StatusCode, data), chars)
	}
	res, err := ParseResponse(data)
	if err != nil {
		return nil, markSent(err, chars)
	}
	res.Mode = "real"
	res.ContentSent = true
	res.CharsSent = chars
	res.Latency = time.Since(start)
	return res, nil
}

// markSent 给请求发出之后的失败打上外发标记（内容已离开本机，即使调用失败）。
func markSent(err error, chars int) error {
	var e *Error
	if errors.As(err, &e) {
		e.ContentSent, e.CharsSent = true, chars
	}
	return err
}

func transportError(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: KindTimeout, Detail: "deadline exceeded", Err: err}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &Error{Kind: KindTimeout, Detail: "network timeout", Err: err}
	}
	return &Error{Kind: KindTransport, Err: err}
}

// statusError 把非 200 响应映射为类型化错误。只保留错误码与字段位置，绝不携带响应中的自由文本
// （422 的 input 字段可能回显用户内容）。
func statusError(status int, body []byte) error {
	switch status {
	case http.StatusBadRequest:
		if bytes.Contains(body, []byte("max_tokens_exceeded")) {
			return &Error{Kind: KindContextExceeded, Status: status, Detail: "max_tokens_exceeded"}
		}
		return &Error{Kind: KindBadRequest, Status: status}
	case http.StatusUnauthorized:
		return &Error{Kind: KindAuth, Status: status}
	case http.StatusRequestEntityTooLarge:
		return &Error{Kind: KindPayloadTooLarge, Status: status}
	case http.StatusUnsupportedMediaType:
		return &Error{Kind: KindUnsupportedMedia, Status: status}
	case http.StatusUnprocessableEntity:
		return &Error{Kind: KindValidation, Status: status, Detail: validationSummary(body)}
	case http.StatusTooManyRequests:
		return &Error{Kind: KindRateLimited, Status: status}
	case 529:
		return &Error{Kind: KindOverloaded, Status: status}
	}
	if status >= 500 {
		return &Error{Kind: KindServer, Status: status}
	}
	return &Error{Kind: KindBadRequest, Status: status}
}

// validationSummary 只提取 422 的 loc 与 type（形如 body.state:missing）。
func validationSummary(body []byte) string {
	var v struct {
		Detail []struct {
			Loc  []any  `json:"loc"`
			Type string `json:"type"`
		} `json:"detail"`
	}
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	var parts []string
	for _, d := range v.Detail {
		var loc []string
		for _, l := range d.Loc {
			loc = append(loc, fmt.Sprint(l))
		}
		parts = append(parts, strings.Join(loc, ".")+":"+d.Type)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}
