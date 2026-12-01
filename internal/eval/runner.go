package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"jevrouting/internal/mockllm"
)

// ErrSettleTimeout 表示请求在 SettleTimeout 到期后仍停留在 held（或未结算）状态。
var ErrSettleTimeout = errors.New("eval: settlement timed out while trace still held")

// Strategies 是对比的四种策略。
var Strategies = []string{"fixed_cheap", "fixed_strong", "static", "jev"}

// Config 配置一次评测运行。
type Config struct {
	BaseURL        string // jevgw，例如 http://127.0.0.1:8080
	MockURL        string // mockllm，例如 http://127.0.0.1:18080
	ApplicantToken string
	ApproverToken  string
	// TraceToken 读取请求详情（含路由细节）用的 token：路由细节只对开发人员与平台管理员可见（计划 003 的 KTD10）。
	// 为空时用 ApplicantToken（此时读不到路由细节，校验会报告缺失）。
	TraceToken    string
	Strategies    []string
	Models        []string // 评测 grant 的模型范围
	MaxTokens     int
	SettleTimeout time.Duration
	HTTP          *http.Client
	Now           func() time.Time
	// Progress 在每个请求之后被调用（可为 nil）。
	Progress func(done, total int)
}

// ModelInfo 是控制面 /models 返回的模型属性。
type ModelInfo struct {
	ID       string          `json:"id"`
	Tier     string          `json:"tier"`
	Input    int64           `json:"input_micro_usd_per_mtok"`
	Output   int64           `json:"output_micro_usd_per_mtok"`
	Supports map[string]bool `json:"supports"`
}

// Attempt 是追踪中的一次实际调用。
type Attempt struct {
	No         int    `json:"attempt_no"`
	Model      string `json:"model"`
	UsageState string `json:"usage_state"`
}

// Trace 是控制面请求详情中评测需要的部分。
type Trace struct {
	Decision        string    `json:"decision"`
	RouteSource     string    `json:"route_source"`
	RouteReason     string    `json:"route_reason"`
	DesiredTier     string    `json:"desired_tier"`
	TargetModel     string    `json:"target_model"`
	ServedModel     string    `json:"served_model"`
	Fallbacks       []string  `json:"fallbacks"`
	AttemptsCount   int       `json:"attempts_count"`
	LatencyMS       *int64    `json:"latency_ms"`
	CostMicros      *int64    `json:"cost_micros"`
	SettlementState string    `json:"settlement_state"`
	RejectCode      string    `json:"reject_code"`
	HasReservation  bool      `json:"has_reservation"`
	ReserveMicros   int64     `json:"reserve_micros"`
	Attempts        []Attempt `json:"attempts"`
	// CapabilityFloor 来自请求详情的 candidates.capability_floor；未触发时为 nil。
	CapabilityFloor *CapabilityFloor `json:"capability_floor,omitempty"`
}

// CapabilityFloor 是请求追踪中的能力下限记录（计划 2026-11-27-002 KTD6）。
type CapabilityFloor struct {
	FromTier     string   `json:"from_tier"`
	ToTier       string   `json:"to_tier"`
	Capabilities []string `json:"capabilities"`
}

// MockRecord 是 mockllm 按 jev_request_id 记录的实际收到的调用。
type MockRecord struct {
	Seq                  int64  `json:"seq"`
	Protocol             string `json:"protocol,omitempty"`
	CredentialHashPrefix string `json:"credential_hash_prefix,omitempty"`
	Model                string `json:"model"`
	Status               int    `json:"status"`
	Outcome              string `json:"outcome"`
}

// Observation 是一条数据集请求在一种策略下的观察结果。
type Observation struct {
	Strategy              string       `json:"strategy"`
	ItemID                string       `json:"item_id"`
	Label                 string       `json:"label"`
	NeedsTools            bool         `json:"needs_tools"`
	JevFault              string       `json:"jev_fault,omitempty"`
	ExpectedFaultModels   []string     `json:"expected_fault_models,omitempty"`
	UnscopedBlockingFault bool         `json:"unscoped_blocking_fault,omitempty"`
	SettleTimedOut        bool         `json:"settle_timed_out,omitempty"`
	Status                int          `json:"status"`
	ErrorCode             string       `json:"error_code,omitempty"`
	RequestID             string       `json:"request_id,omitempty"`
	ClientLatencyMS       int64        `json:"client_latency_ms"`
	Trace                 *Trace       `json:"trace,omitempty"`
	Mock                  []MockRecord `json:"mock"`
}

// Results 是一次评测运行的全部原始观察。
type Results struct {
	GrantID      string               `json:"grant_id"`
	Scope        []string             `json:"scope"`
	Models       map[string]ModelInfo `json:"models"`
	Strategies   []string             `json:"strategies"`
	DatasetSize  int                  `json:"dataset_size"`
	StartedAt    time.Time            `json:"started_at"`
	FinishedAt   time.Time            `json:"finished_at"`
	Observations []Observation        `json:"observations"`
}

type client struct {
	cfg Config
}

func (c *client) do(ctx context.Context, method, url string, headers map[string]string, body any, out any) (int, http.Header, []byte, error) {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	if out != nil && resp.StatusCode/100 == 2 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, resp.Header, data, fmt.Errorf("decode %s %s: %w", method, url, err)
		}
	}
	return resp.StatusCode, resp.Header, data, nil
}

func (c *client) api(ctx context.Context, token, method, path string, body, out any) (int, error) {
	code, _, data, err := c.do(ctx, method, c.cfg.BaseURL+"/jev/api/v1"+path, map[string]string{"Authorization": "Bearer " + token}, body, out)
	if err == nil && code/100 != 2 {
		err = fmt.Errorf("%s %s: HTTP %d: %s", method, path, code, truncate(string(data), 300))
	}
	return code, err
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// Run 申请并批准一个评测 grant（allow_strategy_override，需要 dev 模式），领取 Key，
// 按策略依次发送数据集，等待结算后拉取追踪与 mockllm 的观察记录。
func Run(ctx context.Context, cfg Config, items []Item) (*Results, error) {
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{Proxy: nil}}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if len(cfg.Strategies) == 0 {
		cfg.Strategies = Strategies
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 256
	}
	if cfg.SettleTimeout <= 0 {
		cfg.SettleTimeout = 30 * time.Second
	}
	c := &client{cfg: cfg}
	res := &Results{Strategies: cfg.Strategies, DatasetSize: len(items), StartedAt: cfg.Now().UTC(), Models: map[string]ModelInfo{}}

	var models struct {
		Items []ModelInfo `json:"items"`
	}
	if _, err := c.api(ctx, cfg.ApplicantToken, "GET", "/models", nil, &models); err != nil {
		return nil, err
	}
	for _, m := range models.Items {
		res.Models[m.ID] = m
	}
	scope := cfg.Models
	if len(scope) == 0 {
		for _, m := range models.Items {
			if strings.HasPrefix(m.ID, "mockllm/") {
				scope = append(scope, m.ID)
			}
		}
	}
	res.Scope = scope

	key, grantID, err := c.setupGrant(ctx, scope)
	if err != nil {
		return nil, err
	}
	res.GrantID = grantID

	total := len(items) * len(cfg.Strategies)
	for _, strategy := range cfg.Strategies {
		for _, it := range items {
			obs := c.send(ctx, key, strategy, it)
			res.Observations = append(res.Observations, obs)
			if cfg.Progress != nil {
				cfg.Progress(len(res.Observations), total)
			}
		}
	}
	for i := range res.Observations {
		o := &res.Observations[i]
		if o.RequestID == "" {
			continue
		}
		tr, err := c.trace(ctx, o.RequestID)
		if err != nil {
			if errors.Is(err, ErrSettleTimeout) {
				o.SettleTimedOut = true
				o.Trace = tr
				if o.Mock, err = c.mockRecords(ctx, o.RequestID); err != nil {
					return nil, err
				}
				continue
			}
			return nil, err
		}
		o.Trace = tr
		if o.Mock, err = c.mockRecords(ctx, o.RequestID); err != nil {
			return nil, err
		}
	}
	res.FinishedAt = cfg.Now().UTC()
	return res, nil
}

// setupGrant 申请一个允许覆盖路由策略的评测 Key（只有 dev 模式接受），由审批人通过后等它签发完成并查看。
// 评测 Key 与其他 Key 一样不设上限，花费受申请人的每日额度约束（计划 003 的 KTD5）。
func (c *client) setupGrant(ctx context.Context, scope []string) (string, string, error) {
	var req struct {
		ID string `json:"id"`
	}
	if _, err := c.api(ctx, c.cfg.ApplicantToken, "POST", "/approval-requests", map[string]any{
		"kind": "new_key", "reason": "jevctl eval：四策略对比（合成数据集，mock provider）",
		"payload": map[string]any{"models": scope, "validity_days": 1, "budget_policy": "downgrade",
			"purpose": "路由评测", "allow_strategy_override": true},
	}, &req); err != nil {
		return "", "", fmt.Errorf("request the evaluation key (jevgw must run with JEV_DEV_MODE=1): %w", err)
	}
	var approved struct {
		Status string `json:"status"`
		Result struct {
			GrantID string `json:"grant_id"`
		} `json:"result"`
	}
	if _, err := c.api(ctx, c.cfg.ApproverToken, "POST", "/approval-requests/"+req.ID+"/approve", map[string]any{"comment": "eval"}, &approved); err != nil {
		return "", "", fmt.Errorf("approve the evaluation key (the approver must be the applicant's team lead): %w", err)
	}
	if approved.Status != "approved" || approved.Result.GrantID == "" {
		return "", "", fmt.Errorf("the evaluation key request needs more approval levels (status %s); use a one-level request", approved.Status)
	}
	gid := approved.Result.GrantID
	deadline := c.cfg.Now().Add(30 * time.Second)
	for status := ""; status != "active"; {
		if c.cfg.Now().After(deadline) {
			return "", "", fmt.Errorf("evaluation grant %s did not become active (status %s)", gid, status)
		}
		time.Sleep(200 * time.Millisecond)
		var g struct {
			Status string `json:"status"`
		}
		if _, err := c.api(ctx, c.cfg.ApplicantToken, "GET", "/grants/"+gid, nil, &g); err != nil {
			return "", "", err
		}
		status = g.Status
	}
	var revealed struct {
		Key string `json:"key"`
	}
	if _, err := c.api(ctx, c.cfg.ApplicantToken, "POST", "/grants/"+gid+"/reveal", nil, &revealed); err != nil {
		return "", "", fmt.Errorf("reveal the evaluation key: %w", err)
	}
	return revealed.Key, gid, nil
}

var lookupTool = []any{map[string]any{"type": "function", "function": map[string]any{
	"name": "lookup_order", "description": "按订单号查询订单状态",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"order_id": map[string]any{"type": "string"}}, "required": []string{"order_id"}},
}}}

func (c *client) send(ctx context.Context, key, strategy string, it Item) Observation {
	text := it.Text()
	obs := Observation{
		Strategy:              strategy,
		ItemID:                it.ID,
		Label:                 it.Tier,
		NeedsTools:            it.Tools,
		ExpectedFaultModels:   mockllm.ExtractStatusFaultModels(text),
		UnscopedBlockingFault: mockllm.HasUnscopedBlockingFault(text),
		Mock:                  []MockRecord{},
	}
	if strategy == "jev" {
		obs.JevFault = it.JevFault
	}
	body := map[string]any{"model": "auto", "messages": []any{map[string]any{"role": "user", "content": text}}, "max_tokens": c.cfg.MaxTokens}
	if it.Stream {
		body["stream"] = true
	}
	if it.Tools {
		body["tools"] = lookupTool
	}
	headers := map[string]string{"Authorization": "Bearer " + key, "x-jev-strategy": strategy}
	if strategy == "jev" && it.JevFault != "" {
		headers["x-jev-mock-fault"] = it.JevFault
	}
	start := time.Now()
	code, hdr, data, err := c.do(ctx, "POST", c.cfg.BaseURL+"/v1/chat/completions", headers, body, nil)
	obs.ClientLatencyMS = time.Since(start).Milliseconds()
	obs.Status = code
	if err != nil {
		obs.ErrorCode = "client_error: " + err.Error()
		return obs
	}
	obs.RequestID = hdr.Get("x-jev-request-id")
	if code/100 != 2 {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		obs.ErrorCode = e.Error.Code
		if obs.ErrorCode == "" {
			obs.ErrorCode = fmt.Sprintf("http_%d", code)
		}
	}
	return obs
}

func (c *client) trace(ctx context.Context, id string) (*Trace, error) {
	deadline := c.cfg.Now().Add(c.cfg.SettleTimeout)
	for {
		var d struct {
			Trace       Trace `json:"trace"`
			Reservation *struct {
				State         string `json:"state"`
				ReserveMicros int64  `json:"reserve_micros"`
			} `json:"reservation"`
			Attempts   []Attempt `json:"attempts"`
			Candidates struct {
				CapabilityFloor *CapabilityFloor `json:"capability_floor"`
			} `json:"candidates"`
		}
		tok := c.cfg.TraceToken
		if tok == "" {
			tok = c.cfg.ApplicantToken
		}
		if _, err := c.api(ctx, tok, "GET", "/requests/"+url.PathEscape(id), nil, &d); err != nil {
			return nil, err
		}
		t := d.Trace
		t.Attempts, t.CapabilityFloor = d.Attempts, d.Candidates.CapabilityFloor
		if d.Reservation != nil {
			t.HasReservation, t.ReserveMicros = true, d.Reservation.ReserveMicros
		}
		if t.Decision == "rejected" || (t.SettlementState != "" && t.SettlementState != "held") {
			return &t, nil
		}
		if c.cfg.Now().After(deadline) {
			return &t, ErrSettleTimeout
		}
		select {
		case <-ctx.Done():
			return &t, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *client) mockRecords(ctx context.Context, id string) ([]MockRecord, error) {
	var out struct {
		Requests []MockRecord `json:"requests"`
	}
	code, _, _, err := c.do(ctx, "GET", c.cfg.MockURL+"/_mock/requests?jev_request_id="+url.QueryEscape(id), nil, nil, &out)
	if err != nil {
		return nil, fmt.Errorf("mockllm records: %w", err)
	}
	if code != 200 {
		return nil, fmt.Errorf("mockllm records: HTTP %d", code)
	}
	if out.Requests == nil {
		out.Requests = []MockRecord{}
	}
	return out.Requests, nil
}
