package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/jev"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/pricing"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
)

// ChatCompletionsPath 是 grant Key 唯一允许的推理端点（KTD17）。
const ChatCompletionsPath = "/v1/chat/completions"

// dev 模式下允许的控制头（KTD11）。
const (
	HeaderStrategy  = "x-jev-strategy"
	HeaderMockFault = "x-jev-mock-fault"
)

// credentialHeaders 与 Bifrost 识别 VK 的请求头一致（上游 lib/virtualkey.go）。
var credentialHeaders = []string{"x-bf-vk", "authorization", "x-api-key", "x-goog-api-key", "api-key", "xi-api-key"}

// HTTPTransportPreHook 是 Gate：每个请求运行一次，可短路（KTD3）。
func (p *Plugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	id := store.NewID()
	ctx.SetValue(ctxKeyRequestID, id)
	// 覆盖 Bifrost 的 request id：日志行与 attempt 都使用服务端生成的 jev_request_id（KTD13，U4 实测生效）。
	ctx.SetValue(schemas.BifrostContextKeyRequestID, id)
	if req.CaseInsensitiveHeaderLookup("baggage") != "" {
		// baggage 中的会话 id 会被上游当作 parent request id；插件不能删除请求头，置空即可。
		setHeader(req, "baggage", "")
	}
	return p.gate(ctx, req, id), nil
}

func setHeader(req *schemas.HTTPRequest, name, value string) {
	for k := range req.Headers {
		if strings.EqualFold(k, name) {
			req.Headers[k] = value
			return
		}
	}
	if req.Headers == nil {
		req.Headers = map[string]string{}
	}
	req.Headers[name] = value
}

func (p *Plugin) gate(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, id string) *schemas.HTTPResponse {
	if p.draining.Load() {
		return p.reject(ctx, id, nil, &gwError{Status: http.StatusServiceUnavailable, Code: CodeDraining,
			Message: "the gateway is shutting down; retry shortly", RetryAfter: 2}, nil)
	}
	now := p.d.Now()
	snap := &traceSnapshot{Endpoint: req.Path, ReceivedAt: now}
	if e := p.checkControlHeaders(req); e != nil {
		return p.reject(ctx, id, nil, e, nil)
	}
	cred, e := extractCredential(req)
	if e != nil {
		return p.reject(ctx, id, nil, e, nil)
	}
	g, err := p.d.Store.GrantByKeyHash(ctx, store.KeyHash(cred))
	if errors.Is(err, store.ErrNotFound) {
		// 没有对应 grant 的 Key（包括在 Bifrost 控制台手工创建的 VK）一律拒绝（KTD4）。
		return p.reject(ctx, id, nil, errInvalidAPIKey("the API key is not a key issued by the platform"), nil)
	}
	if err != nil {
		return p.reject(ctx, id, nil, errLedgerUnavailable("grant lookup failed"), nil)
	}
	if req.Method != http.MethodPost || req.Path != ChatCompletionsPath {
		return p.reject(ctx, id, &g, &gwError{Status: http.StatusForbidden, Code: CodeEndpointNotPermitted,
			Message: "platform keys may only call POST " + ChatCompletionsPath}, snap)
	}
	switch {
	case g.Status == "revoked":
		return p.reject(ctx, id, &g, &gwError{Status: http.StatusForbidden, Code: CodeKeyRevoked, Message: "the key has been revoked"}, snap)
	case g.Status == "expired" || !now.Before(g.ExpiresAt):
		return p.reject(ctx, id, &g, &gwError{Status: http.StatusForbidden, Code: CodeKeyExpired, Message: "the key has expired"}, snap)
	case g.Status != "active":
		return p.reject(ctx, id, &g, errInvalidAPIKey("the key is not active"), snap)
	}
	if req.Body == nil {
		// 大请求体以流式 BodySource 到达时无法检查，fail closed（KTD21）。
		return p.reject(ctx, id, &g, errInvalidRequest("request body is missing or too large to inspect"), snap)
	}
	cr, e := parseCanonical(req.Body)
	if e != nil {
		return p.reject(ctx, id, &g, e, snap)
	}
	snap.Stream, snap.RequestedModel, snap.PromptBytes = cr.Stream, cr.Model, cr.PromptBytes

	strategy, mockFault := p.d.DefaultStrategy, ""
	if p.d.DevMode {
		if s := req.CaseInsensitiveHeaderLookup(HeaderStrategy); s != "" {
			switch router.Strategy(s) {
			case router.StrategyJev, router.StrategyStatic, router.StrategyFixedCheap, router.StrategyFixedStrong:
				if g.AllowStrategyOverride {
					strategy = router.Strategy(s)
				}
			default:
				return p.reject(ctx, id, &g, errInvalidRequest("unknown "+HeaderStrategy+" value"), snap)
			}
		}
		mockFault = req.CaseInsensitiveHeaderLookup(HeaderMockFault)
	}

	// 先占用这个 Key 的在途名额，再做任何昂贵的工作（预检查、Jev 调用）：同一个 Key 的突发请求在调用 Jev 之前就被限流
	// （KTD15）。没有走到准入成功的路径一律归还名额。
	st := &reqState{ID: id, Grant: g, Stream: cr.Stream, ReceivedAt: now}
	if err := p.mgr.Add(st, p.d.MaxInFlightPerGrant); err != nil {
		if errors.Is(err, ErrGrantBusy) {
			return p.reject(ctx, id, &g, &gwError{Status: http.StatusTooManyRequests, Code: CodeRateLimited,
				Message: "too many in-flight requests for this key; retry after an earlier request finishes", RetryAfter: 1}, snap)
		}
		return p.reject(ctx, id, &g, &gwError{Status: http.StatusServiceUnavailable, Code: CodeLedgerUnavailable,
			Message: "gateway is at capacity", RetryAfter: 1}, snap)
	}
	admitted := false
	defer func() {
		if !admitted {
			p.mgr.Remove(id)
		}
	}()

	// 预检查用路径上剩余额度最小的账户：当日额度、授权账户与部门账户（KTD1）。
	pb, err := p.d.Ledger.PathRemaining(ctx, g.ID)
	if err != nil {
		return p.reject(ctx, id, &g, admissionError(err), snap)
	}
	budget := policy.Budget{RemainingMicros: pb.RemainingMicros, Unlimited: pb.Unlimited()}
	features := policy.Features{
		PromptTokensEst: pricing.EstimatePromptTokens(cr.Shape),
		ClientMaxOutput: cr.ClientMaxOutput,
		NeedsTools:      cr.NeedsTools,
		NeedsVision:     cr.NeedsVision,
		NeedsJSON:       cr.NeedsJSON,
		Stream:          cr.Stream,
	}
	grantPolicy := policy.Grant{Models: g.Models, BudgetPolicy: g.BudgetPolicy}
	all := p.d.Registry.Models()
	snap.PromptTokensEst = features.PromptTokensEst

	var cands []policy.Candidate
	var decision router.Decision
	// admitTier 是传给账本准入的期望档位：auto 分支为能力下限之后的生效档位（KTD9），显式模型为该模型的档位。
	var admitTier models.Tier
	if cr.Model == "auto" {
		prep := policy.Prepare(all, grantPolicy, features, p.d.Policy, budget)
		snap.Excluded = prep.Excluded
		if prep.Rejection != nil {
			// 可行性预检查失败：不调用路由策略（也就不调用 Jev）。
			return p.reject(ctx, id, &g, rejectionError(prep.Rejection, pb), snap)
		}
		decision = p.d.Router.Decide(ctx, strategy, router.Signals{PromptTokensEst: features.PromptTokensEst, HasTools: cr.NeedsTools,
			LastUserMessage: cr.LastUserMessage}, jev.Input{LastUserMessage: cr.LastUserMessage, HasAttachments: cr.HasImages, MockFault: mockFault})
		snap.Decision = decision
		// 能力下限：期望档位及以下没有可服务的模型时提高生效档位；追踪的 desired_tier 仍是路由策略的原始档位。
		admitTier, snap.Floor = prep.EffectiveTier(decision.DesiredTier)
		var ex []policy.Exclusion
		cands, ex = prep.Plan(admitTier, grantPolicy)
		snap.Excluded = append(snap.Excluded, ex...)
		if len(cands) == 0 {
			return p.reject(ctx, id, &g, emptyPlanError(admitTier, snap.Excluded, all), snap)
		}
	} else {
		c, rej := policy.PlanExplicit(all, cr.Model, grantPolicy, features, p.d.Policy, budget)
		decision = router.Decision{Strategy: "explicit", Source: "explicit", Reason: "explicit_model"}
		if c != nil {
			decision.DesiredTier, admitTier = c.Tier, c.Tier
		}
		snap.Decision = decision
		if rej != nil {
			return p.reject(ctx, id, &g, rejectionError(rej, pb), snap)
		}
		cands = []policy.Candidate{*c}
	}
	snap.Candidates = cands

	st.mu.Lock()
	st.Decision = decision
	st.mu.Unlock()
	adm, err := p.d.Ledger.Admit(ctx, ledger.AdmitRequest{
		ReservationID:       id,
		GrantID:             g.ID,
		Candidates:          toLedgerCandidates(cands),
		DesiredTier:         string(admitTier),
		PromptTokensEst:     features.PromptTokensEst,
		MaxOutputTokens:     cands[0].Chain[0].MaxOutputTokens,
		TailAllowanceTokens: p.d.Policy.TailAllowanceTokens,
	})
	if err != nil {
		return p.reject(ctx, id, &g, admissionError(err), snap)
	}
	// 准入成功：状态与名额交给后续钩子与结算；准入之后的失败路径由 releaseAfterAdmission 负责清理。
	admitted = true
	chosen := cands[adm.ChosenIndex]
	st.mu.Lock()
	st.Chain, st.Reserve, st.MaxOutput, st.Downgraded, st.Admitted = chosen.Chain, chosen.ReserveMicros, chosen.Chain[0].MaxOutputTokens, adm.Downgraded, true
	st.mu.Unlock()
	snap.Target, snap.Fallbacks, snap.Reserve, snap.MaxOutput, snap.Downgraded = chosen.Model, chosen.Fallbacks(), chosen.ReserveMicros, st.MaxOutput, adm.Downgraded

	body, err := cr.rewrite(chosen.Model, chosen.Fallbacks(), st.MaxOutput)
	if err != nil {
		p.releaseAfterAdmission(id, "rewrite failed")
		return p.reject(ctx, id, &g, &gwError{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "request rewrite failed"}, snap)
	}
	req.Body = body
	if err := p.insertTrace(ctx, id, &g, snap, nil); err != nil {
		p.releaseAfterAdmission(id, "trace write failed")
		return p.reject(ctx, id, nil, errLedgerUnavailable("trace write failed"), nil)
	}
	routeLog := fmt.Sprintf(
		"route_source=%s reason=%s strategy=%s desired=%s target=%s fallbacks=%s reserve_micros=%d budget_downgrade=%t",
		decision.Source, decision.Reason, decision.Strategy, decision.DesiredTier, chosen.Model, strings.Join(chosen.Fallbacks(), ","),
		chosen.ReserveMicros, adm.Downgraded)
	if f := snap.Floor; f != nil {
		// 只在触发能力下限时附带，其余请求的日志行格式不变；否则 desired=cheap target=std-plus 会被误读为升档违规。
		routeLog += fmt.Sprintf(" capability_floor=%s->%s(%s)", f.FromTier, f.ToTier, strings.Join(f.Capabilities, ","))
	}
	ctx.AppendRoutingEngineLog("jev-router", schemas.LogLevelInfo, routeLog)
	return nil
}

// checkControlHeaders 实施 KTD21 与 KTD11 的控制头规则：只允许 x-bf-vk 一个 x-bf-* 头；
// 非 dev 模式下拒绝任何 x-jev-* 头，dev 模式下只放行策略与 mock 故障两个头。
func (p *Plugin) checkControlHeaders(req *schemas.HTTPRequest) *gwError {
	for k, v := range req.Headers {
		lk := strings.ToLower(k)
		if v == "" {
			continue
		}
		switch {
		case strings.HasPrefix(lk, "x-bf-") && lk != "x-bf-vk":
			return errInvalidRequest("control header " + lk + " is not allowed")
		case strings.HasPrefix(lk, "x-jev-"):
			if !p.d.DevMode || (lk != HeaderStrategy && lk != HeaderMockFault) {
				return errInvalidRequest("header " + lk + " is not allowed")
			}
		}
	}
	return nil
}

// extractCredential 收集所有凭证头；没有或出现多个不同的值都返回 401 invalid_api_key（KTD21）。
func extractCredential(req *schemas.HTTPRequest) (string, *gwError) {
	seen := map[string]bool{}
	var value string
	for _, h := range credentialHeaders {
		v := strings.TrimSpace(req.CaseInsensitiveHeaderLookup(h))
		if v == "" {
			continue
		}
		if h == "authorization" {
			scheme, token, ok := strings.Cut(v, " ")
			if !ok || !strings.EqualFold(scheme, "bearer") {
				return "", errInvalidAPIKey("unsupported Authorization scheme")
			}
			v = strings.TrimSpace(token)
		}
		if v != "" && !seen[v] {
			seen[v] = true
			value = v
		}
	}
	switch len(seen) {
	case 0:
		return "", errInvalidAPIKey("an API key is required (Authorization: Bearer <key>)")
	case 1:
		return value, nil
	default:
		return "", errInvalidAPIKey("conflicting credentials in one request")
	}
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

// rejectionError 把 policy 的拒绝结论映射为客户端错误；预算不足时按放不下的账户种类给出 402 响应体（KTD7、计划 003 的 R9）。
func rejectionError(r *policy.Rejection, pb ledger.PathBalance) *gwError {
	if r.Code != policy.CodeBudgetInsufficient {
		return &gwError{Status: r.Status, Code: r.Code, Message: r.Message}
	}
	limit := int64(0)
	if pb.LimitMicros != nil {
		limit = *pb.LimitMicros
	}
	return budgetError(&ledger.BudgetInsufficientError{AccountID: pb.AccountID, Kind: pb.Kind, QuotaDay: pb.QuotaDay, ResetAt: pb.ResetAt,
		LimitMicros: limit, SettledMicros: pb.SettledMicros, HeldMicros: pb.HeldMicros, RemainingMicros: pb.RemainingMicros,
		RequiredMicros: r.RequiredMicros})
}

// budgetError 按账户种类组装 402：
//   - 当日额度：daily_quota_exhausted，附额度日期、上限、已用、冻结、剩余、所需与重置时刻；
//   - 授权账户：budget_insufficient，附这个 Key 的数字；
//   - 部门账户：budget_insufficient，只说明部门预算不足，不向员工暴露部门的上限与余额（KTD15）。
func budgetError(be *ledger.BudgetInsufficientError) *gwError {
	remaining := max(be.RemainingMicros, 0)
	switch be.Kind {
	case ledger.AccountQuota:
		return &gwError{Status: http.StatusPaymentRequired, Code: CodeDailyQuotaExhausted,
			Message: fmt.Sprintf("today's AI quota (%s) cannot cover this request; it resets at %s, or ask for a quota increase",
				be.QuotaDay, be.ResetAt.Format(time.RFC3339)),
			Extra: map[string]any{"quota_day": be.QuotaDay, "limit_micros": be.LimitMicros, "used_micros": be.SettledMicros,
				"held_micros": be.HeldMicros, "remaining_micros": remaining, "required_micros": be.RequiredMicros,
				"reset_at": be.ResetAt.UTC().Format(time.RFC3339)}}
	case ledger.AccountDepartment:
		return &gwError{Status: http.StatusPaymentRequired, Code: CodeBudgetInsufficient,
			Message: "the department budget cannot cover this request; contact your department head",
			Extra:   map[string]any{"scope": "department", "required_micros": be.RequiredMicros}}
	default:
		return &gwError{Status: http.StatusPaymentRequired, Code: CodeBudgetInsufficient,
			Message: "the budget of this key cannot cover this request",
			Extra: map[string]any{"scope": "key", "account": be.AccountID, "limit_micros": be.LimitMicros, "remaining_micros": remaining,
				"held_micros": be.HeldMicros, "required_micros": be.RequiredMicros}}
	}
}

// emptyPlanError 处理 auto 分支在期望档位下没有候选的情况（budget_policy=reject 且期望档位不可用）：
// 期望档位中有模型因能力被排除时报告能力，否则报告权限（错误优先级：权限 → 能力 → 预算）。
func emptyPlanError(desired models.Tier, excluded []policy.Exclusion, all []models.Model) *gwError {
	tier := make(map[string]models.Tier, len(all))
	for _, m := range all {
		tier[m.ID] = m.Tier
	}
	for _, ex := range excluded {
		if ex.Category == policy.CategoryCapability && tier[ex.Model] == desired {
			return &gwError{Status: http.StatusBadRequest, Code: CodeNoCapableModel,
				Message: "no model in the desired tier can serve this request (" + ex.Reason() + ")"}
		}
	}
	return &gwError{Status: http.StatusForbidden, Code: CodeModelNotPermitted,
		Message: "budget_policy=reject and no permitted model is available in the desired tier"}
}

// admissionError 把账本错误映射为客户端错误。
func admissionError(err error) *gwError {
	if be, ok := ledger.IsBudgetInsufficient(err); ok {
		return budgetError(be)
	}
	switch {
	case errors.Is(err, ledger.ErrPrincipalInactive):
		return &gwError{Status: http.StatusForbidden, Code: CodeKeyRevoked, Message: "the key owner is no longer active; the key has been revoked"}
	case errors.Is(err, ledger.ErrNoDepartment):
		return &gwError{Status: http.StatusForbidden, Code: CodeNoDailyQuota,
			Message: "the key owner does not belong to a department and has no daily quota; contact the AI administrator"}
	case errors.Is(err, ledger.ErrKeyRevoked):
		return &gwError{Status: http.StatusForbidden, Code: CodeKeyRevoked, Message: "the key has been revoked"}
	case errors.Is(err, ledger.ErrKeyExpired):
		return &gwError{Status: http.StatusForbidden, Code: CodeKeyExpired, Message: "the key has expired"}
	case errors.Is(err, ledger.ErrGrantNotActive), errors.Is(err, ledger.ErrGrantNotFound):
		return errInvalidAPIKey("the key is not active")
	case errors.Is(err, store.ErrBusy), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return errLedgerUnavailable("ledger is unavailable, retry later")
	}
	return &gwError{Status: http.StatusInternalServerError, Code: CodeInternal, Message: "admission failed"}
}

// reject 返回短路响应；识别出 grant 之后的拒绝写入追踪（未识别 grant 的请求不落库，避免被刷爆）。
func (p *Plugin) reject(ctx *schemas.BifrostContext, id string, g *store.GrantInfo, e *gwError, snap *traceSnapshot) *schemas.HTTPResponse {
	ctx.SetValue(ctxKeyReject, e.Code)
	if g != nil {
		if err := p.insertTrace(ctx, id, g, snap, e); err != nil {
			p.warn("write rejection trace %s: %v", id, err)
		}
	}
	return e.response()
}

// releaseAfterAdmission 在 Gate 准入后自身出错时释放预留（尚未发出任何 attempt）。
func (p *Plugin) releaseAfterAdmission(id, why string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.d.Ledger.Finalize(ctx, ledger.FinalizeRequest{ReservationID: id}); err != nil {
		p.errorf("release reservation %s after %s: %v", id, why, err)
	}
	p.mgr.Remove(id)
}
