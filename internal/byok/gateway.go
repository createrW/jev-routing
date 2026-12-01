package byok

import (
	"bufio"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/pricing"
	"jevrouting/internal/ratelimit"
	"jevrouting/internal/router"
	"jevrouting/internal/ssrf"
	"jevrouting/internal/store"
)

// TokenLookup 是静态环境变量 token 表的只读查询接口（由 controlplane.Tokens 实现）。
type TokenLookup interface {
	Lookup(token string) (principalID string, ok bool)
}

// Logger 是网关使用的日志接口。
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// GatewayDeps 是 BYOK 推理网关的依赖。
type GatewayDeps struct {
	Service                    *Service
	Store                      *store.Store
	Ledger                     *ledger.Ledger
	Router                     *router.Router
	Policy                     policy.Settings
	DefaultStrategy            router.Strategy
	Tokens                     TokenLookup
	DevMode                    bool
	Logger                     Logger
	Reconcile                  config.Reconcile
	AllowedPrivate             []netip.Prefix
	AllowHTTPForAllowedPrivate bool
	Resolver                   ssrf.Resolver
	TLSClientConfig            *tls.Config
	AuthLimiter                *ratelimit.Limiter
	MaxInFlightGlobal          int
	MaxInFlightPerConn         int
	Now                        func() time.Time
}

// StageTimings 记录 BYOK 推理请求各阶段耗时（毫秒），落库到 request_traces.stage_timings_json。
type StageTimings struct {
	AuthMS  int64  `json:"auth_ms"`
	RouteMS int64  `json:"route_ms"`
	AdmitMS int64  `json:"admit_ms"`
	TTFTMS  *int64 `json:"ttft_ms"`
	TotalMS int64  `json:"total_ms"`
}

// Gateway 实现 BYOK 推理路径（/v1/models 与 /v1/chat/completions）。
type Gateway struct {
	d           GatewayDeps
	httpClient  *http.Client
	tracker     *InFlightTracker
	authLimiter *ratelimit.Limiter
	now         func() time.Time
	draining    atomic.Bool
	wg          sync.WaitGroup
}

// NewGateway 创建 BYOK 推理网关并绑定防 SSRF 与防 DNS 重绑定的 HTTP 客户端。
func NewGateway(d GatewayDeps) *Gateway {
	now := d.Now
	if now == nil {
		if d.Store != nil {
			now = d.Store.Now
		} else {
			now = time.Now
		}
	}
	if d.DefaultStrategy == "" {
		d.DefaultStrategy = router.StrategyStatic
	}
	authLim := d.AuthLimiter
	if authLim == nil {
		authLim = ratelimit.New(10, time.Minute, now)
	}
	reqTimeout := d.Reconcile.ProviderRequestTimeout.D()
	if reqTimeout <= 0 {
		reqTimeout = 120 * time.Second
	}
	client := ssrf.NewClient(ssrf.ClientOptions{
		AllowedPrivate:             d.AllowedPrivate,
		AllowHTTPForAllowedPrivate: d.AllowHTTPForAllowedPrivate,
		Resolver:                   d.Resolver,
		DialTimeout:                10 * time.Second,
		TLSHandshakeTimeout:        10 * time.Second,
		ResponseHeaderTimeout:      reqTimeout,
		TLSClientConfig:            d.TLSClientConfig,
	})
	return &Gateway{
		d:           d,
		httpClient:  client,
		tracker:     NewInFlightTracker(d.MaxInFlightGlobal, d.MaxInFlightPerConn),
		authLimiter: authLim,
		now:         now,
	}
}

// SetDraining 进入排空模式，拒绝新的推理请求。
func (g *Gateway) SetDraining() { g.draining.Store(true) }

// Drain 取消在途 BYOK 请求并等待它们完成结算，直到 ctx 超时。
func (g *Gateway) Drain(ctx context.Context) {
	g.SetDraining()
	g.tracker.CancelAll()
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Cancel 主动取消属于 principalID 的在途请求。
func (g *Gateway) Cancel(requestID, principalID string) bool {
	return g.tracker.Cancel(requestID, principalID)
}

// ActiveCount 返回当前在途请求数（测试观测）。
func (g *Gateway) ActiveCount() int { return g.tracker.ActiveCount() }

// IsInFlight 报告指定 requestID 是否仍处于 BYOK 网关在途状态（供 Reconciler 清扫器避让）。
func (g *Gateway) IsInFlight(requestID string) bool { return g.tracker.HasRequest(requestID) }

// ConnInFlight 返回指定连接当前在途请求数（测试观测）。
func (g *Gateway) ConnInFlight(connID string) int { return g.tracker.ConnCount(connID) }

// HandleFastHTTP 处理 /v1/models 与 /v1/chat/completions。
func (g *Gateway) HandleFastHTTP(ctx *fasthttp.RequestCtx) {
	reqID := store.NewID()
	ctx.Response.Header.Set("X-Jev-Request-Id", reqID)
	ctx.Response.Header.Set("X-Request-Id", reqID)

	defer func() {
		if r := recover(); r != nil {
			if g.d.Logger != nil {
				g.d.Logger.Error("[byok] panic recovered request_id=%s: %v", reqID, r)
			}
			writeFastError(ctx, http.StatusInternalServerError, "server_error", "internal_error", "internal gateway error", 0)
		}
	}()

	path := string(ctx.Path())
	method := string(ctx.Method())

	if path == "/v1/models" {
		if method != http.MethodGet {
			writeFastError(ctx, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "only GET /v1/models is supported", 0)
			return
		}
		g.handleModels(ctx, reqID)
		return
	}

	if path != "/v1/chat/completions" {
		writeFastError(ctx, http.StatusNotFound, "invalid_request_error", "not_found", "no such endpoint", 0)
		return
	}
	if method != http.MethodPost {
		writeFastError(ctx, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "only POST /v1/chat/completions is supported", 0)
		return
	}
	g.handleChat(ctx, reqID)
}

func (g *Gateway) handleModels(ctx *fasthttp.RequestCtx, _ string) {
	dbCtx, dbCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dbCancel()

	p, errResp := g.authenticate(dbCtx, ctx)
	if errResp != nil {
		errResp.write(ctx)
		return
	}
	conns, err := g.d.Service.LoadActiveConnections(dbCtx, p.ID)
	if err != nil {
		writeFastError(ctx, http.StatusInternalServerError, "server_error", "internal_error", "failed to load models", 0)
		return
	}
	type modelEntry struct {
		ID             string   `json:"id"`
		Object         string   `json:"object"`
		Created        int64    `json:"created"`
		OwnedBy        string   `json:"owned_by"`
		ConnectionID   string   `json:"connection_id"`
		ConnectionName string   `json:"connection_name"`
		Model          string   `json:"model"`
		Tier           string   `json:"tier"`
		PricingKnown   bool     `json:"pricing_known"`
		Supports       Supports `json:"supports"`
	}
	var items []modelEntry
	for _, c := range conns {
		for _, m := range c.Models {
			items = append(items, modelEntry{
				ID:             c.ID + "/" + m,
				Object:         "model",
				Created:        0,
				OwnedBy:        c.Kind,
				ConnectionID:   c.ID,
				ConnectionName: c.Name,
				Model:          m,
				Tier:           c.ModelTiers[m],
				PricingKnown:   c.PricingKnown,
				Supports:       c.Supports,
			})
		}
	}
	if items == nil {
		items = []modelEntry{}
	}
	writeFastJSON(ctx, http.StatusOK, map[string]any{"object": "list", "data": items})
}

func (g *Gateway) handleChat(ctx *fasthttp.RequestCtx, reqID string) {
	reqStart := g.now()
	if g.draining.Load() {
		writeFastError(ctx, http.StatusServiceUnavailable, "server_error", "gateway_draining", "the gateway is shutting down; retry shortly", 2)
		return
	}

	// 1. 认证阶段
	authStart := time.Now()
	dbCtx, dbCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dbCancel()

	p, errResp := g.authenticate(dbCtx, ctx)
	if errResp != nil {
		errResp.write(ctx)
		return
	}
	if err := g.checkControlHeaders(ctx); err != nil {
		err.write(ctx)
		return
	}
	cr, vErr := ParseChatRequest(ctx.PostBody())
	if vErr != nil {
		writeFastError(ctx, vErr.Status, "invalid_request_error", vErr.Code, vErr.Message, 0)
		return
	}
	grantID, err := g.d.Service.EnsureByokGrant(dbCtx, p.ID)
	if err != nil {
		var ve *ValidationError
		if errors.As(err, &ve) {
			writeFastError(ctx, ve.Status, errorTypeForStatus(ve.Status), ve.Code, ve.Message, 0)
			return
		}
		writeFastError(ctx, http.StatusServiceUnavailable, "server_error", "ledger_unavailable", "failed to prepare BYOK ledger binding", 1)
		return
	}
	authDur := time.Since(authStart)
	authMs := authDur.Milliseconds()

	// 2. 登记全局在途与可取消上下文
	overallTimeout := g.d.Reconcile.ProviderRequestTimeout.D()
	if cr.Stream {
		overallTimeout = g.d.Reconcile.MaxStreamDuration.D()
	}
	if overallTimeout <= 0 {
		overallTimeout = 120 * time.Second
	}
	reqCtx, reqCancel := context.WithTimeout(context.Background(), overallTimeout)
	if !g.tracker.RegisterRequest(reqID, p.ID, reqCancel) {
		reqCancel()
		writeFastError(ctx, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "gateway concurrency limit reached; retry shortly", 1)
		return
	}
	handedOff := false
	defer func() {
		if !handedOff {
			reqCancel()
			g.tracker.UnregisterRequest(reqID)
		}
	}()

	// 3. 路由与候选规划阶段
	routeStart := time.Now()
	conns, err := g.d.Service.LoadActiveConnections(dbCtx, p.ID)
	if err != nil {
		writeFastError(ctx, http.StatusServiceUnavailable, "server_error", "ledger_unavailable", "failed to load connections", 1)
		return
	}

	cands, decision, admitTier, floor, excluded, connByID, modelByID, rejErr := g.planRoute(reqCtx, ctx, p.ID, conns, cr)
	routeDur := time.Since(routeStart)
	routeMs := routeDur.Milliseconds()
	if rejErr != nil {
		timings := StageTimings{AuthMS: authMs, RouteMS: routeMs, AdmitMS: 0, TotalMS: time.Since(reqStart).Milliseconds()}
		_ = g.insertRejectedTrace(context.Background(), reqID, grantID, p, cr, decision, rejErr, timings)
		rejErr.write(ctx)
		return
	}

	// 4. 账本准入阶段（复用真实 ledger.Admit）
	admitStart := time.Now()
	adm, err := g.d.Ledger.Admit(context.Background(), ledger.AdmitRequest{
		ReservationID:       reqID,
		GrantID:             grantID,
		Candidates:          toLedgerCandidates(cands),
		DesiredTier:         string(admitTier),
		PromptTokensEst:     pricing.EstimatePromptTokens(cr.Shape),
		MaxOutputTokens:     cands[0].Chain[0].MaxOutputTokens,
		TailAllowanceTokens: g.d.Policy.TailAllowanceTokens,
	})
	admitDur := time.Since(admitStart)
	admitMs := admitDur.Milliseconds()
	if err != nil {
		rej := &fastError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "ledger_unavailable", Message: err.Error(), RetryAfter: 1}
		timings := StageTimings{AuthMS: authMs, RouteMS: routeMs, AdmitMS: admitMs, TotalMS: time.Since(reqStart).Milliseconds()}
		_ = g.insertRejectedTrace(context.Background(), reqID, grantID, p, cr, decision, rej, timings)
		rej.write(ctx)
		return
	}

	chosen := cands[adm.ChosenIndex]
	primaryConnID := modelByID[chosen.Model].connID
	timings := StageTimings{AuthMS: authMs, RouteMS: routeMs, AdmitMS: admitMs}
	if err := g.insertAdmittedTrace(context.Background(), reqID, grantID, p, cr, decision, chosen, floor, excluded, primaryConnID, timings); err != nil {
		// 追踪写入失败时释放预留并返回 503
		_, _ = g.d.Ledger.Finalize(context.Background(), ledger.FinalizeRequest{ReservationID: reqID})
		writeFastError(ctx, http.StatusServiceUnavailable, "server_error", "ledger_unavailable", "failed to record trace", 1)
		return
	}

	// 5. 逐个尝试 Chain（每次发起前重新查库确认 active；不盲目重试已输出/已取消/状态不明请求）
	ctx.Response.Header.Set("X-Jev-Route-Source", decision.Source)
	ctx.Response.Header.Set("X-Jev-Target-Model", chosen.Model)
	ctx.Response.Header.Set("X-Jev-Auth-Ms", strconv.FormatFloat(float64(authDur.Microseconds())/1000.0, 'f', 3, 64))
	ctx.Response.Header.Set("X-Jev-Route-Ms", strconv.FormatFloat(float64(routeDur.Microseconds())/1000.0, 'f', 3, 64))
	ctx.Response.Header.Set("X-Jev-Admit-Ms", strconv.FormatFloat(float64(admitDur.Microseconds())/1000.0, 'f', 3, 64))

	var evidences []ledger.AttemptEvidence
	var lastErr *fastError
	var servedModel, servedConnID string
	var firstContentAt time.Time

	for attemptNo, item := range chosen.Chain {
		if reqCtx.Err() != nil {
			lastErr = &fastError{Status: 499, Type: "invalid_request_error", Code: "request_cancelled", Message: "request was cancelled"}
			break
		}
		meta := modelByID[item.Model]
		// 每次发起 attempt 前重新查库确认连接仍为 active 且模型仍在列表中。
		freshConn, loadErr := g.d.Service.LoadActiveConnection(context.Background(), p.ID, meta.connID)
		if loadErr != nil || !containsString(freshConn.Models, meta.bareModel) {
			if loadErr == nil {
				_ = connByID // keep reference clear
			}
			lastErr = &fastError{Status: http.StatusBadGateway, Type: "server_error", Code: "connection_disabled",
				Message: fmt.Sprintf("connection %s is no longer active for model %s", meta.connID, meta.bareModel)}
			continue
		}
		secret, decErr := g.d.Service.DecryptSecret(freshConn)
		if decErr != nil {
			lastErr = &fastError{Status: http.StatusInternalServerError, Type: "server_error", Code: "internal_error", Message: "failed to decrypt connection credentials"}
			continue
		}
		if !g.tracker.AcquireConn(freshConn.ID) {
			lastErr = &fastError{Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: "rate_limited",
				Message: "too many in-flight requests for this connection; retry shortly", RetryAfter: 1}
			continue
		}

		if err := g.d.Ledger.RegisterAttempt(context.Background(), ledger.AttemptStart{
			ReservationID: reqID,
			AttemptNo:     attemptNo,
			Model:         item.Model,
			ConnectionID:  freshConn.ID,
		}); err != nil {
			g.tracker.ReleaseConn(freshConn.ID)
			lastErr = &fastError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "ledger_unavailable", Message: "failed to register attempt", RetryAfter: 1}
			break
		}

		upReq, buildErr := buildUpstreamRequest(reqCtx, freshConn, secret, meta.bareModel, cr, item.MaxOutputTokens, reqID)
		if buildErr != nil {
			g.tracker.ReleaseConn(freshConn.ID)
			evidences = append(evidences, ledger.AttemptEvidence{
				AttemptNo:   attemptNo,
				UsageState:  ledger.UsageNoneDefinitive,
				Outcome:     "provider_error",
				StatusCode:  http.StatusBadRequest,
				ErrorCode:   "invalid_request",
				CompletedAt: ptrTime(g.now()),
			})
			lastErr = &fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_request", Message: buildErr.Error()}
			continue
		}

		resp, doErr := g.httpClient.Do(upReq)
		if doErr != nil {
			g.tracker.ReleaseConn(freshConn.ID)
			out := classifyDialError(reqCtx, doErr, g.now())
			evidences = append(evidences, toAttemptEvidence(attemptNo, out))
			lastErr = &fastError{Status: out.StatusCode, Type: errorTypeForStatus(out.StatusCode), Code: out.ErrorCode, Message: out.ErrorMessage}
			if !out.Retryable {
				break
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			out := handleNonOKResponse(resp, g.now())
			g.tracker.ReleaseConn(freshConn.ID)
			evidences = append(evidences, toAttemptEvidence(attemptNo, out))
			lastErr = &fastError{Status: out.StatusCode, Type: errorTypeForStatus(out.StatusCode), Code: out.ErrorCode, Message: out.ErrorMessage}
			if !out.Retryable {
				break
			}
			continue
		}

		// 流式响应：交由 SetBodyStreamWriter 流式写出并监管 Flush 错误与完成结算。
		if cr.Stream {
			handedOff = true
			g.wg.Add(1)
			ctx.SetStatusCode(http.StatusOK)
			ctx.Response.Header.Set("Content-Type", "text/event-stream; charset=utf-8")
			ctx.Response.Header.Set("Cache-Control", "no-cache")
			ctx.Response.Header.Set("Connection", "keep-alive")
			ctx.Response.Header.Set("X-Jev-Served-Model", item.Model)

			idleTimeout := g.d.Reconcile.StreamIdleTimeout.D()
			if idleTimeout <= 0 {
				idleTimeout = 60 * time.Second
			}
			priorEvidences := append([]ledger.AttemptEvidence(nil), evidences...)
			connID := freshConn.ID
			proto := freshConn.Protocol
			bareModel := meta.bareModel
			fullModel := item.Model

			ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
				defer g.wg.Done()
				defer g.tracker.ReleaseConn(connID)
				defer g.tracker.UnregisterRequest(reqID)
				defer reqCancel()

				var out attemptOutcome
				if proto == ProtocolAnthropicMessages {
					out = streamAnthropicToOpenAI(reqCtx, reqCancel, resp, bareModel, reqID, w, idleTimeout, g.now)
				} else {
					out = streamOpenAIToOpenAI(reqCtx, reqCancel, resp, w, idleTimeout, g.now)
				}
				allEv := append(priorEvidences, toAttemptEvidence(attemptNo, out))
				streamServed := ""
				if out.DeliveredBytes > 0 || out.UsageState == ledger.UsageReported {
					streamServed = fullModel
				}
				g.finalizeAndTrace(reqID, reqStart, timings, allEv, streamServed, connID, out.FirstContentAt)
			})
			return
		}

		// 非流式 200 响应
		out := handleNonStreamSuccess(freshConn, meta.bareModel, reqID, resp, g.now())
		g.tracker.ReleaseConn(freshConn.ID)
		evidences = append(evidences, toAttemptEvidence(attemptNo, out))
		if len(out.ResponseBody) > 0 {
			servedModel = item.Model
			servedConnID = freshConn.ID
			firstContentAt = out.FirstContentAt
			ctx.Response.Header.Set("X-Jev-Served-Model", item.Model)
			g.finalizeAndTrace(reqID, reqStart, timings, evidences, servedModel, servedConnID, firstContentAt)
			ctx.SetStatusCode(http.StatusOK)
			ctx.SetContentType("application/json; charset=utf-8")
			ctx.SetBody(out.ResponseBody)
			return
		}
		lastErr = &fastError{Status: out.StatusCode, Type: errorTypeForStatus(out.StatusCode), Code: out.ErrorCode, Message: out.ErrorMessage}
		if !out.Retryable {
			break
		}
	}

	// 所有候选均未成功返回：完成结算并写入追踪，返回最后一个错误。
	g.finalizeAndTrace(reqID, reqStart, timings, evidences, servedModel, servedConnID, firstContentAt)
	if lastErr == nil {
		lastErr = &fastError{Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_failed", Message: "no active BYOK upstream succeeded"}
	}
	lastErr.write(ctx)
}

func (g *Gateway) finalizeAndTrace(reqID string, reqStart time.Time, timings StageTimings, evidences []ledger.AttemptEvidence, servedModel, servedConnID string, firstContentAt time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var res *ledger.FinalizeResult
	var err error
	backoff := 50 * time.Millisecond
	for i := 0; i < 6; i++ {
		res, err = g.d.Ledger.Finalize(ctx, ledger.FinalizeRequest{ReservationID: reqID, Attempts: evidences})
		if err == nil {
			break
		}
		if errors.Is(err, store.ErrBusy) {
			time.Sleep(backoff)
			backoff *= 2
			continue
		}
		break
	}
	if err != nil {
		if g.d.Logger != nil {
			g.d.Logger.Error("[byok] finalize %s failed: %v", reqID, err)
		}
		return
	}

	now := g.now()
	totalMs := now.Sub(reqStart).Milliseconds()
	if totalMs < 0 {
		totalMs = 0
	}
	timings.TotalMS = totalMs
	var ttftAny any
	if !firstContentAt.IsZero() {
		ttft := firstContentAt.Sub(reqStart).Milliseconds()
		if ttft < 0 {
			ttft = 0
		}
		timings.TTFTMS = &ttft
		ttftAny = ttft
	}
	timingsJSON, _ := json.Marshal(timings)

	// 检查是否存在未定价（pricing_known = 0）或已知价格但成本为 0 之外的未知成本场景。
	var unpricedReported, pricedReported int
	_ = g.d.Store.R.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN usage_state = 'reported' AND pricing_known = 0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN usage_state = 'reported' AND pricing_known = 1 THEN 1 ELSE 0 END), 0)
		FROM attempts WHERE reservation_id = ?`, reqID).Scan(&unpricedReported, &pricedReported)

	costUnknown := 0
	var costMicros any
	if unpricedReported > 0 || res.State == ledger.StateUsageUnknown {
		costUnknown = 1
	}
	switch {
	case res.State == ledger.StateUsageUnknown:
		costMicros = nil
	case costUnknown == 1 && pricedReported == 0:
		// 未配置单价且没有其他已计价 attempt：严禁填 0 冒充免费，写入 NULL
		costMicros = nil
	case res.State == ledger.StateSettled || res.State == ledger.StateReleased:
		costMicros = res.SettledMicros
	}

	var servedAny any
	if servedModel != "" {
		servedAny = servedModel
	}
	var connAny any
	if servedConnID != "" {
		connAny = servedConnID
	}

	_, err = g.d.Store.W.ExecContext(ctx, `UPDATE request_traces SET
		served_model = ?,
		connection_id = COALESCE(?, connection_id),
		attempts_count = ?,
		latency_ms = ?,
		ttft_ms = ?,
		cost_micros = ?,
		cost_unknown = ?,
		settlement_state = ?,
		stage_timings_json = ?,
		completed_at = ?
		WHERE jev_request_id = ?`,
		servedAny, connAny, len(evidences), totalMs, ttftAny, costMicros, costUnknown, res.State, string(timingsJSON), store.Millis(now), reqID)
	if err != nil && g.d.Logger != nil {
		g.d.Logger.Warn("[byok] update trace %s failed: %v", reqID, err)
	}
}

type modelMeta struct {
	connID    string
	bareModel string
}

func (g *Gateway) planRoute(
	reqCtx context.Context,
	fastCtx *fasthttp.RequestCtx,
	principalID string,
	conns []RuntimeConnection,
	cr *CanonicalRequest,
) (
	cands []policy.Candidate,
	decision router.Decision,
	admitTier models.Tier,
	floor *policy.Floor,
	excluded []policy.Exclusion,
	connByID map[string]RuntimeConnection,
	modelByID map[string]modelMeta,
	errResp *fastError,
) {
	connByID = make(map[string]RuntimeConnection, len(conns))
	modelByID = make(map[string]modelMeta)
	for _, c := range conns {
		connByID[c.ID] = c
	}

	features := policy.Features{
		PromptTokensEst: pricing.EstimatePromptTokens(cr.Shape),
		ClientMaxOutput: cr.ClientMaxOutput,
		NeedsTools:      cr.NeedsTools,
		NeedsVision:     cr.NeedsVision,
		NeedsJSON:       cr.NeedsJSON,
		Stream:          cr.Stream,
	}
	budget := policy.Budget{Unlimited: true}

	if cr.Model != "auto" {
		var matchedConn RuntimeConnection
		var matchedBare string
		matchedCount := 0

		if prefix, rest, hasSlash := strings.Cut(cr.Model, "/"); hasSlash {
			if c, ok := connByID[prefix]; ok {
				if containsString(c.Models, rest) {
					matchedConn = c
					matchedBare = rest
					matchedCount = 1
				} else {
					return nil, router.Decision{Strategy: "explicit", Source: "explicit", Reason: "model_not_permitted"}, "", nil, nil, connByID, modelByID,
						&fastError{Status: http.StatusForbidden, Type: "permission_error", Code: "model_not_permitted",
							Message: fmt.Sprintf("model %q is not configured on connection %s", rest, prefix)}
				}
			}
		}
		if matchedCount == 0 {
			for _, c := range conns {
				if containsString(c.Models, cr.Model) {
					matchedConn = c
					matchedBare = cr.Model
					matchedCount++
				}
			}
		}
		if matchedCount == 0 {
			return nil, router.Decision{Strategy: "explicit", Source: "explicit", Reason: "model_not_permitted"}, "", nil, nil, connByID, modelByID,
				&fastError{Status: http.StatusForbidden, Type: "permission_error", Code: "model_not_permitted",
					Message: fmt.Sprintf("model %q is not available in your active BYOK connections", cr.Model)}
		}
		if matchedCount > 1 {
			return nil, router.Decision{Strategy: "explicit", Source: "explicit", Reason: "ambiguous_model"}, "", nil, nil, connByID, modelByID,
				&fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "ambiguous_model",
					Message: fmt.Sprintf("multiple active connections expose model %q; specify <connection_id>/%s", cr.Model, cr.Model)}
		}

		m := toPolicyModel(matchedConn, matchedBare)
		modelByID[m.ID] = modelMeta{connID: matchedConn.ID, bareModel: matchedBare}
		c, rej := policy.PlanExplicit([]models.Model{m}, m.ID, policy.Grant{Models: []string{m.ID}, BudgetPolicy: "downgrade"}, features, g.d.Policy, budget)
		decision = router.Decision{Strategy: "explicit", Source: "explicit", Reason: "explicit_model", DesiredTier: m.Tier}
		if rej != nil {
			return nil, decision, "", nil, nil, connByID, modelByID, mapPolicyRejection(rej)
		}
		return []policy.Candidate{*c}, decision, c.Tier, nil, nil, connByID, modelByID, nil
	}

	// model == "auto"：只加载本人 status='active' 且 allow_auto=1 的连接模型
	var autoModels []models.Model
	var autoScope []string
	for _, c := range conns {
		if !c.AllowAuto {
			continue
		}
		for _, bm := range c.Models {
			pm := toPolicyModel(c, bm)
			autoModels = append(autoModels, pm)
			autoScope = append(autoScope, pm.ID)
			modelByID[pm.ID] = modelMeta{connID: c.ID, bareModel: bm}
		}
	}
	if len(autoModels) == 0 {
		return nil, router.Decision{Strategy: g.d.DefaultStrategy, Source: "rejected", Reason: "no_auto_models"}, "", nil, nil, connByID, modelByID,
			&fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "no_capable_model",
				Message: "no active BYOK connections are enabled for model=auto"}
	}

	grantPol := policy.Grant{Models: autoScope, BudgetPolicy: "downgrade"}
	prep := policy.Prepare(autoModels, grantPol, features, g.d.Policy, budget)
	excluded = prep.Excluded
	if prep.Rejection != nil {
		return nil, router.Decision{Strategy: g.d.DefaultStrategy, Source: "rejected", Reason: prep.Rejection.Code}, "", nil, excluded, connByID, modelByID, mapPolicyRejection(prep.Rejection)
	}

	strategy := g.d.DefaultStrategy
	mockFault := ""
	if g.d.DevMode {
		if s := strings.TrimSpace(string(fastCtx.Request.Header.Peek("x-jev-strategy"))); s != "" {
			switch router.Strategy(s) {
			case router.StrategyJev, router.StrategyStatic, router.StrategyFixedCheap, router.StrategyFixedStrong:
				strategy = router.Strategy(s)
			default:
				return nil, router.Decision{}, "", nil, excluded, connByID, modelByID,
					&fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_request", Message: "unknown x-jev-strategy value"}
			}
		}
		mockFault = strings.TrimSpace(string(fastCtx.Request.Header.Peek("x-jev-mock-fault")))
	}

	decision = g.d.Router.Decide(reqCtx, strategy,
		router.Signals{PromptTokensEst: features.PromptTokensEst, HasTools: cr.NeedsTools, LastUserMessage: cr.LastUserMessage},
		jev.Input{LastUserMessage: cr.LastUserMessage, HasAttachments: cr.HasImages, MockFault: mockFault})
	admitTier, floor = prep.EffectiveTier(decision.DesiredTier)
	cands, planEx := prep.Plan(admitTier, grantPol)
	excluded = append(excluded, planEx...)
	if len(cands) == 0 {
		return nil, decision, admitTier, floor, excluded, connByID, modelByID,
			&fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "no_capable_model",
				Message: fmt.Sprintf("no BYOK model can serve desired tier %s", admitTier)}
	}
	return cands, decision, admitTier, floor, excluded, connByID, modelByID, nil
}

func toPolicyModel(c RuntimeConnection, bareModel string) models.Model {
	tier := models.Tier(c.ModelTiers[bareModel])
	if tier.Rank() < 0 {
		tier = models.TierStd
	}
	return models.Model{
		ID:       c.ID + "/" + bareModel,
		Provider: c.ID,
		Name:     bareModel,
		Tier:     tier,
		Price:    c.priceForModel(bareModel),
		ContextWindow:   c.ContextWindow,
		MaxOutputTokens: c.MaxOutputTokens,
		Supports: models.Supports{
			Stream: c.Supports.Stream,
			Tools:  c.Supports.Tools,
			Vision: c.Supports.Vision,
			JSON:   c.Supports.JSON,
		},
	}
}

func (g *Gateway) authenticate(dbCtx context.Context, ctx *fasthttp.RequestCtx) (store.Principal, *fastError) {
	ip := remoteClientIP(ctx)
	deny := func() (store.Principal, *fastError) {
		if g.authLimiter != nil {
			if allowed, wait := g.authLimiter.Allow(ip); !allowed {
				secs := int((wait + time.Second - 1) / time.Second)
				if secs < 1 {
					secs = 1
				}
				return store.Principal{}, &fastError{Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: "rate_limited",
					Message: "too many failed authentication attempts; retry shortly", RetryAfter: secs}
			}
		}
		return store.Principal{}, &fastError{Status: http.StatusUnauthorized, Type: "authentication_error", Code: "invalid_api_key",
			Message: "a valid bearer token is required"}
	}

	auth := strings.TrimSpace(string(ctx.Request.Header.Peek("Authorization")))
	scheme, rawTok, ok := strings.Cut(auth, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return deny()
	}
	tok := strings.TrimSpace(rawTok)
	if tok == "" {
		return deny()
	}
	shaHex := store.KeyHash(tok)

	// 检查撤销表
	var revoked int
	if err := g.d.Store.R.QueryRowContext(dbCtx, `SELECT 1 FROM gateway_token_revocations WHERE token_sha256 = ?`, shaHex).Scan(&revoked); err == nil {
		return deny()
	} else if !errors.Is(err, sql.ErrNoRows) {
		return store.Principal{}, &fastError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "ledger_unavailable", Message: "auth store unavailable", RetryAfter: 1}
	}

	var principalID string
	found := false
	if g.d.Tokens != nil {
		principalID, found = g.d.Tokens.Lookup(tok)
	}
	if !found {
		err := g.d.Store.R.QueryRowContext(dbCtx, `SELECT principal_id FROM issued_gateway_tokens WHERE token_sha256 = ? AND status = 'active'`, shaHex).Scan(&principalID)
		if err == nil {
			found = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return store.Principal{}, &fastError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "ledger_unavailable", Message: "auth store unavailable", RetryAfter: 1}
		}
	}
	if !found {
		return deny()
	}

	p, err := g.d.Store.GetPrincipal(dbCtx, principalID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !p.Active) {
		return deny()
	}
	if err != nil {
		return store.Principal{}, &fastError{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "ledger_unavailable", Message: "principal lookup failed", RetryAfter: 1}
	}
	if p.AISuspended {
		return store.Principal{}, &fastError{Status: http.StatusForbidden, Type: "permission_error", Code: "ai_suspended",
			Message: "AI access for this principal has been suspended"}
	}
	return p, nil
}

func (g *Gateway) checkControlHeaders(ctx *fasthttp.RequestCtx) *fastError {
	for k, v := range ctx.Request.Header.All() {
		if len(v) == 0 {
			continue
		}
		lk := strings.ToLower(string(k))
		if strings.HasPrefix(lk, "x-bf-") {
			return &fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_request", Message: "control header " + lk + " is not allowed"}
		}
		if strings.HasPrefix(lk, "x-jev-") {
			if !g.d.DevMode || (lk != "x-jev-strategy" && lk != "x-jev-mock-fault") {
				return &fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_request", Message: "header " + lk + " is not allowed"}
			}
		}
	}
	return nil
}

func (g *Gateway) insertRejectedTrace(ctx context.Context, reqID, grantID string, p store.Principal, cr *CanonicalRequest, d router.Decision, rej *fastError, timings StageTimings) error {
	timingsJSON, _ := json.Marshal(timings)
	stream := 0
	if cr.Stream {
		stream = 1
	}
	sent := 0
	if d.JevContentSent {
		sent = 1
	}
	var jevJSON any
	if d.Jev != nil {
		b, _ := json.Marshal(d.Jev)
		jevJSON = string(b)
	}
	_, err := g.d.Store.W.ExecContext(ctx, `INSERT INTO request_traces (
		jev_request_id, grant_id, principal_id, team_id, department_id, received_at,
		endpoint, stream, requested_model, strategy, route_source, route_reason, desired_tier,
		jev_json, jev_content_sent, jev_chars_sent, routing_cost_micros,
		prompt_bytes, prompt_tokens_est, decision, reject_status, reject_code,
		bifrost_request_id, content_logged, stage_timings_json, completed_at
	) VALUES (?, ?, ?, ?, ?, ?, '/v1/chat/completions', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'rejected', ?, ?, ?, 0, ?, ?)`,
		reqID, grantID, p.ID, nullStrVal(p.TeamID), nullStrVal(p.DepartmentID), store.Millis(g.now()),
		stream, truncateUTF8(cr.Model, maxModelBytes), nullStrVal(string(d.Strategy)), nullStrVal(d.Source), nullStrVal(d.Reason), nullStrVal(string(d.DesiredTier)),
		jevJSON, sent, d.JevCharsSent, d.RoutingCostMicros,
		cr.PromptBytes, pricing.EstimatePromptTokens(cr.Shape), rej.Status, rej.Code,
		reqID, string(timingsJSON), store.Millis(g.now()))
	return err
}

func (g *Gateway) insertAdmittedTrace(
	ctx context.Context,
	reqID, grantID string,
	p store.Principal,
	cr *CanonicalRequest,
	d router.Decision,
	chosen policy.Candidate,
	floor *policy.Floor,
	excluded []policy.Exclusion,
	connID string,
	timings StageTimings,
) error {
	candsJSON, _ := json.Marshal(map[string]any{
		"candidates":       []any{map[string]any{"model": chosen.Model, "tier": string(chosen.Tier), "reserve_micros": chosen.ReserveMicros, "fallbacks": chosen.Fallbacks()}},
		"excluded":         excluded,
		"capability_floor": floor,
	})
	fb := chosen.Fallbacks()
	if fb == nil {
		fb = []string{}
	}
	fbJSON, _ := json.Marshal(fb)
	var jevJSON any
	if d.Jev != nil {
		b, _ := json.Marshal(d.Jev)
		jevJSON = string(b)
	}
	timingsJSON, _ := json.Marshal(timings)
	stream := 0
	if cr.Stream {
		stream = 1
	}
	sent := 0
	if d.JevContentSent {
		sent = 1
	}
	_, err := g.d.Store.W.ExecContext(ctx, `INSERT INTO request_traces (
		jev_request_id, grant_id, principal_id, team_id, department_id, received_at,
		endpoint, stream, requested_model, strategy, route_source, route_reason, desired_tier,
		target_model, fallbacks_json, candidates_json, jev_json, jev_content_sent, jev_chars_sent,
		routing_cost_micros, reserve_micros, prompt_bytes, prompt_tokens_est, max_output_tokens,
		decision, bifrost_request_id, content_logged, connection_id, stage_timings_json
	) VALUES (?, ?, ?, ?, ?, ?, '/v1/chat/completions', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'admitted', ?, 0, ?, ?)`,
		reqID, grantID, p.ID, nullStrVal(p.TeamID), nullStrVal(p.DepartmentID), store.Millis(g.now()),
		stream, truncateUTF8(cr.Model, maxModelBytes), nullStrVal(string(d.Strategy)), nullStrVal(d.Source), nullStrVal(d.Reason), nullStrVal(string(d.DesiredTier)),
		chosen.Model, string(fbJSON), string(candsJSON), jevJSON, sent, d.JevCharsSent,
		d.RoutingCostMicros, chosen.ReserveMicros, cr.PromptBytes, pricing.EstimatePromptTokens(cr.Shape), chosen.Chain[0].MaxOutputTokens,
		reqID, nullStrVal(connID), string(timingsJSON))
	return err
}

func toAttemptEvidence(attemptNo int, out attemptOutcome) ledger.AttemptEvidence {
	e := ledger.AttemptEvidence{
		AttemptNo:        attemptNo,
		UsageState:       out.UsageState,
		Outcome:          out.Outcome,
		StatusCode:       out.StatusCode,
		ErrorCode:        out.ErrorCode,
		PromptTokens:     out.PromptTokens,
		CompletionTokens: out.CompletionTokens,
	}
	if out.UsageState == ledger.UsageAmbiguous {
		d := (out.DeliveredBytes + 1) / 2
		e.DeliveredOutputTokensEst = &d
	}
	if !out.FirstContentAt.IsZero() {
		t := out.FirstContentAt
		e.FirstContentAt = &t
	}
	if !out.CompletedAt.IsZero() {
		t := out.CompletedAt
		e.CompletedAt = &t
	}
	return e
}

func toLedgerCandidates(cs []policy.Candidate) []ledger.Candidate {
	out := make([]ledger.Candidate, len(cs))
	for i, c := range cs {
		chain := make([]ledger.ChainAttempt, len(c.Chain))
		for j, a := range c.Chain {
			chain[j] = ledger.ChainAttempt{Model: a.Model, Price: a.Price, MaxOutputTokens: a.MaxOutputTokens}
		}
		out[i] = ledger.Candidate{Model: c.Model, Tier: string(c.Tier), Chain: chain, ReserveMicros: c.ReserveMicros}
	}
	return out
}

func mapPolicyRejection(r *policy.Rejection) *fastError {
	if r == nil {
		return &fastError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_request", Message: "request rejected"}
	}
	status := http.StatusBadRequest
	switch r.Code {
	case policy.CodeModelNotPermitted:
		status = http.StatusForbidden
	case policy.CodeBudgetInsufficient:
		status = http.StatusPaymentRequired
	}
	return &fastError{Status: status, Type: errorTypeForStatus(status), Code: r.Code, Message: r.Message}
}

type fastError struct {
	Status     int
	Type       string
	Code       string
	Message    string
	RetryAfter int
}

func (e *fastError) write(ctx *fasthttp.RequestCtx) {
	writeFastError(ctx, e.Status, e.Type, e.Code, e.Message, e.RetryAfter)
}

func writeFastError(ctx *fasthttp.RequestCtx, status int, typ, code, msg string, retryAfter int) {
	if retryAfter > 0 {
		ctx.Response.Header.Set("Retry-After", strconv.Itoa(retryAfter))
	}
	if status == http.StatusUnauthorized {
		ctx.Response.Header.Set("WWW-Authenticate", `Bearer realm="jev"`)
	}
	writeFastJSON(ctx, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    typ,
			"code":    code,
			"param":   nil,
		},
	})
}

func writeFastJSON(ctx *fasthttp.RequestCtx, status int, v any) {
	b, _ := json.Marshal(v)
	ctx.SetStatusCode(status)
	ctx.SetContentType("application/json; charset=utf-8")
	ctx.SetBody(b)
}

func errorTypeForStatus(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

func remoteClientIP(ctx *fasthttp.RequestCtx) string {
	if ip := ctx.RemoteIP(); ip != nil {
		return ip.String()
	}
	if addr := ctx.RemoteAddr(); addr != nil {
		if h, _, err := net.SplitHostPort(addr.String()); err == nil {
			return h
		}
		return addr.String()
	}
	return "unknown"
}

func containsString(xs []string, target string) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}

func nullStrVal(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ptrTime(t time.Time) *time.Time { return &t }

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && (s[maxBytes]&0xC0) == 0x80 {
		maxBytes--
	}
	return s[:maxBytes]
}
