// Package controlplane 提供 /jev/api/v1：按角色分工的企业 AI 门户（计划 003）——个人的额度、用量、Key 与申请，
// 分级审批与团队用量，AI 管理员的 Key 分配与异常处理，请求追踪、对账、审计与部门成本。
//
// 鉴权使用每个 principal 的 bearer token（只在内存中保留哈希）；角色与可见性集中在 roles.go。
// 所有响应带 Cache-Control: no-store；请求体拒绝未知字段。
package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"jevrouting/internal/approval"
	"jevrouting/internal/byok"
	"jevrouting/internal/config"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/ratelimit"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
	"jevrouting/internal/support"
)

// APIPrefix 是控制面 API 的路径前缀。
const APIPrefix = "/jev/api/v1"

// maxBodyBytes 是单个控制面请求体的上限（外层 bifrostboot 另有总上限）。
const maxBodyBytes = 64 << 10

// Robot 是控制面需要的机器人能力。
type Robot interface {
	IssueNow(ctx context.Context, grantID string) error
	RevokeNow(ctx context.Context, grantID string) error
	RequestRevocation(ctx context.Context, grantID string, actor robot.Actor, reason string) (bool, error)
	Reveal(ctx context.Context, grantID, principalID string) (string, error)
	RevealHistories(ctx context.Context, grantIDs []string) (map[string]robot.RevealHistory, error)
	Suspend(ctx context.Context, principalID string, actor robot.Actor, reason string) (robot.SuspendResult, error)
	Reprovision(ctx context.Context, principalID string, actor robot.Actor, reason string) ([]string, error)
	ProvisionPrincipal(ctx context.Context, principalID string) (robot.ProvisionReport, error)
}

// Reconciler 是控制面手动触发对账所需的能力。
type Reconciler interface {
	// TryRunOnce 执行一轮对账；已有一轮在运行时立即返回 reconcile.ErrRunning。
	TryRunOnce(ctx context.Context) (reconcile.Report, error)
}

// DevStatus 提供开发者看板（只读，带缓存）。
type DevStatus interface {
	Overview(ctx context.Context) (any, error)
}

// Logger 是控制面使用的日志接口。
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

// RequestCanceller 提供主动取消在途 BYOK 推理请求的能力。
type RequestCanceller interface {
	Cancel(requestID, principalID string) bool
}

// Deps 是控制面的依赖。
type Deps struct {
	Store      *store.Store
	Ledger     *ledger.Ledger
	Registry   *models.Registry
	Robot      Robot
	Reconciler Reconciler
	Policy     config.Policy
	Tokens     *Tokens
	// Byok 是每用户 BYOK 连接管理服务。
	Byok *byok.Service
	// Canceller 用于主动取消本人在途的 BYOK 请求。
	Canceller RequestCanceller
	// AuthLimiter 限制认证失败频率（默认每分钟 10 次）。
	AuthLimiter *ratelimit.Limiter
	// Approvals 是分级审批引擎（计划 003 的 KTD7）。
	Approvals *approval.Engine
	// Support 是问答机器人（计划 003 的 KTD12）；为 nil 时问答接口返回 503。
	Support *support.Service
	// DevStatus 是开发者看板的数据来源（计划 003 的 KTD11）；为 nil 时看板返回 503。
	DevStatus DevStatus
	// HeavyConcurrency 与 HeavyTimeout 限制重查询（成本、用量、异常、审计、开发者看板）：默认 4 个并发、10 秒（KTD15）。
	HeavyConcurrency int
	HeavyTimeout     time.Duration
	// DevMode 为 true 时允许申请评测用的 allow_strategy_override grant（KTD11、KTD16）。
	DevMode bool
	// Location 是企业时区（每日额度与用量按它划分日期）；为空时用 UTC。
	Location *time.Location
	Now      func() time.Time
	Logger   Logger
}

// Server 实现 http.Handler。
type Server struct {
	d      Deps
	mux    *http.ServeMux
	routes []string
	// allowed 记录每条路由声明的允许角色（"METHOD /jev/api/v1/..." → 角色集合），供矩阵测试核对。
	allowed     map[string]roleSet
	authLimiter *ratelimit.Limiter
	// heavy 是重查询共享的并发名额。
	heavy chan struct{}
}

// New 创建控制面并注册路由。
func New(d Deps) *Server {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.HeavyConcurrency <= 0 {
		d.HeavyConcurrency = 4
	}
	if d.HeavyTimeout <= 0 {
		d.HeavyTimeout = 10 * time.Second
	}
	authLim := d.AuthLimiter
	if authLim == nil {
		authLim = ratelimit.New(10, time.Minute, d.Now)
	}
	s := &Server{d: d, mux: http.NewServeMux(), allowed: map[string]roleSet{}, authLimiter: authLim, heavy: make(chan struct{}, d.HeavyConcurrency)}
	// 身份与个人页面（AI 用户）。
	s.route("GET", "/me", everyone, s.me)
	s.route("GET", "/models", everyone, s.listModels)
	s.route("GET", "/me/quota", aiUserRoles, s.myQuota)
	s.route("GET", "/me/usage", aiUserRoles, s.myUsage)
	s.route("GET", "/me/keys", aiUserRoles, s.myKeys)
	s.route("POST", "/grants/{id}/reveal", aiUserRoles, s.revealGrant)
	// BYOK 连接管理与用量聚合（所有已登录人员均可使用自己的上游凭据）。
	s.route("GET", "/me/connections", everyone, s.listConnections)
	s.route("POST", "/me/connections", everyone, s.createConnection)
	s.route("PATCH", "/me/connections/{id}", everyone, s.updateConnection)
	s.route("POST", "/me/connections/{id}/enable", everyone, s.enableConnection)
	s.route("POST", "/me/connections/{id}/disable", everyone, s.disableConnection)
	s.route("GET", "/me/byok-usage", everyone, s.myByokUsage)
	// 分级审批。
	s.route("POST", "/approval-requests", aiUserRoles, s.submitApproval)
	s.route("GET", "/approval-requests", everyone, s.listApprovals)
	s.route("GET", "/approval-requests/{id}", everyone, s.getApproval)
	s.route("POST", "/approval-requests/{id}/approve", approverRoles, s.approveRequest)
	s.route("POST", "/approval-requests/{id}/reject", approverRoles, s.rejectRequest)
	s.route("POST", "/approval-requests/{id}/cancel", aiUserRoles, s.cancelRequest)
	// 管理层的团队用量。
	s.heavyRoute("GET", "/usage/teams", teamUsageRoles, s.teamUsage)
	// 请求追踪（范围与字段按角色）及本人主动取消。
	s.route("GET", "/requests", everyone, s.listRequests)
	s.route("GET", "/requests/{id}", everyone, s.getRequest)
	s.route("POST", "/requests/{id}/cancel", everyone, s.cancelInFlightRequest)
	// Key 与企业 AI 管理员。
	s.route("GET", "/grants/{id}", everyone, s.getGrant)
	s.route("POST", "/grants/{id}/revoke", opsRoles, s.revokeGrant)
	s.heavyRoute("GET", "/admin/keys", opsRoles, s.adminKeys)
	s.route("POST", "/admin/principals/{id}/suspend", opsRoles, s.suspendPrincipal)
	s.route("POST", "/admin/principals/{id}/reprovision", opsRoles, s.reprovisionPrincipal)
	s.route("POST", "/admin/principals/{id}/revoke-token", opsRoles, s.revokePrincipalToken)
	s.route("POST", "/admin/principals/{id}/issue-token", opsRoles, s.issuePrincipalToken)
	s.heavyRoute("GET", "/admin/anomalies", opsRoles, s.anomalies)
	s.route("GET", "/reconciliation", opsRoles, s.listReconciliation)
	s.route("POST", "/reconciliation/run", opsRoles, s.runReconciliation)
	s.route("POST", "/reconciliation/{id}/accept", opsRoles, s.acceptItem)
	s.route("POST", "/reconciliation/{id}/adjust", opsRoles, s.adjustItem)
	s.heavyRoute("GET", "/audit", opsRoles, s.listAudit)
	// 财务。
	s.heavyRoute("GET", "/costs/departments", costRoles, s.departmentCosts)
	// 开发人员。
	s.heavyRoute("GET", "/dev/overview", devRoles, s.devOverview)
	// 智能助手与转人工。
	s.route("POST", "/support/ask", aiUserRoles, s.supportAsk)
	s.route("GET", "/support/threads", aiUserRoles, s.supportThreads)
	s.route("POST", "/support/threads/{id}/escalate", aiUserRoles, s.supportEscalate)
	s.heavyRoute("GET", "/admin/support", opsRoles, s.adminSupport)
	s.route("POST", "/admin/support/escalations/{id}/handoff", opsRoles, s.adminHandoff)
	s.mux.HandleFunc(APIPrefix+"/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint")
	})
	s.registerConsole()
	return s
}

// Routes 返回已注册的 API 路由（"METHOD /jev/api/v1/..."），供 OpenAPI 覆盖测试使用。
func (s *Server) Routes() []string {
	out := append([]string(nil), s.routes...)
	sort.Strings(out)
	return out
}

// RouteRoles 返回每条路由声明的允许角色（按固定顺序），供角色 × 路由矩阵测试与文档使用。
func (s *Server) RouteRoles() map[string][]string {
	out := make(map[string][]string, len(s.allowed))
	for route, set := range s.allowed {
		out[route] = set.sorted()
	}
	return out
}

// requestIDRe 是可以沿用的传入请求 ID：只允许字母、数字与 ._-，最长 64 个字符（防止日志注入，KTD15）。
var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// HeaderRequestID 是控制面请求 ID 的请求头与响应头。
const HeaderRequestID = "X-Request-Id"

type ctxKey int

const ctxRequestInfo ctxKey = 1

// requestInfo 是一个控制面请求在处理过程中积累的信息（访问日志用）。
type requestInfo struct {
	id        string
	principal string
}

func infoOf(r *http.Request) *requestInfo {
	if ri, ok := r.Context().Value(ctxRequestInfo).(*requestInfo); ok {
		return ri
	}
	return &requestInfo{}
}

// statusRecorder 记录响应状态码。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// ServeHTTP 给每个控制面请求一个请求 ID（合法的传入 ID 沿用，否则重新生成），写进响应头与访问日志（KTD15）。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, APIPrefix+"/") {
		s.mux.ServeHTTP(w, r)
		return
	}
	id := r.Header.Get(HeaderRequestID)
	if !requestIDRe.MatchString(id) {
		id = store.NewID()
	}
	ri := &requestInfo{id: id}
	w.Header().Set(HeaderRequestID, id)
	rec := &statusRecorder{ResponseWriter: w}
	start := time.Now()
	s.mux.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), ctxRequestInfo, ri)))
	if s.d.Logger != nil {
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		principal := ri.principal
		if principal == "" {
			principal = "-"
		}
		s.d.Logger.Info("[controlplane] %s %s status=%d duration_ms=%d principal=%s request_id=%s",
			r.Method, r.URL.Path, status, time.Since(start).Milliseconds(), principal, id)
	}
}

// heavyRoute 注册一条重查询路由：与其他重查询共享并发名额，名额用尽时立即返回 503 与 Retry-After，处理时限为 HeavyTimeout。
func (s *Server) heavyRoute(method, path string, allowed roleSet, h handlerFunc) {
	s.route(method, path, allowed, func(w http.ResponseWriter, r *http.Request, p store.Principal) {
		select {
		case s.heavy <- struct{}{}:
		default:
			w.Header().Set("Retry-After", "2")
			s.fail(w, r, errf(http.StatusServiceUnavailable, "busy", "too many heavy queries are running; retry shortly"))
			return
		}
		defer func() { <-s.heavy }()
		ctx, cancel := context.WithTimeout(r.Context(), s.d.HeavyTimeout)
		defer cancel()
		h(w, r.WithContext(ctx), p)
	})
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, p store.Principal)

// route 注册一条路由。allowed 是允许的角色集合（不得为空）：认证之后、处理函数之前检查，
// 不在集合里的角色返回 403（KTD3 的默认拒绝）。数据范围仍由处理函数检查。
func (s *Server) route(method, path string, allowed roleSet, h handlerFunc) {
	full := APIPrefix + path
	if len(allowed) == 0 {
		panic("controlplane: route " + method + " " + full + " declares no roles")
	}
	for r := range allowed {
		if !everyone[r] {
			panic("controlplane: route " + method + " " + full + " declares unknown role " + r)
		}
	}
	s.routes = append(s.routes, method+" "+full)
	s.allowed[method+" "+full] = allowed
	// 写操作接入通用幂等存储；含明文凭证的响应（领取 Key / 签发 token）不进入幂等表落盘（KTD12）。
	idempotent := method == http.MethodPost && path != "/grants/{id}/reveal" && path != "/admin/principals/{id}/issue-token"
	s.mux.HandleFunc(method+" "+full, func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticate(w, r)
		if !ok {
			return
		}
		infoOf(r).principal = p.ID
		if !allowed[p.Role] {
			s.fail(w, r, errForbidden)
			return
		}
		if key := r.Header.Get("Idempotency-Key"); idempotent && key != "" {
			s.idempotent(w, r, p, key, h)
			return
		}
		h(w, r, p)
	})
}

// location 返回企业时区。
func (s *Server) location() *time.Location {
	if s.d.Location == nil {
		return time.UTC
	}
	return s.d.Location
}

// ownerVisible 报告范围是否包含某人员名下、属于某部门的资源；团队范围按人员当前的团队归属判断
// （申请与 Key 没有团队快照）。
func (s *Server) ownerVisible(ctx context.Context, sc requestScope, ownerID, deptID string) bool {
	if sc.contains(ownerID, "", deptID) {
		return true
	}
	if sc.teamID == "" {
		return false
	}
	var team sql.NullString
	if err := s.d.Store.R.QueryRowContext(ctx, `SELECT team_id FROM principals WHERE id = ?`, ownerID).Scan(&team); err != nil {
		return false
	}
	return team.Valid && team.String == sc.teamID
}

func (s *Server) warn(format string, args ...any) {
	if s.d.Logger != nil {
		s.d.Logger.Warn("[controlplane] "+format, args...)
	}
}

// apiError 是 API 错误体 {"error": {"code", "message"}}。
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func errf(status int, code, format string, args ...any) *apiError {
	return &apiError{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// retryAfterSeconds 把等待时间换算成 Retry-After 的整秒数：向上取整且至少为 1，
// 避免不足一秒的等待被截成 0、让客户端立即重试（评审 #6）。
func retryAfterSeconds(d time.Duration) int {
	if secs := int((d + time.Second - 1) / time.Second); secs > 1 {
		return secs
	}
	return 1
}

var (
	errForbidden = &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "your role does not allow this action"}
	errNotFound  = &apiError{Status: http.StatusNotFound, Code: "not_found", Message: "resource not found"}
	errNotAIUser = &apiError{Status: http.StatusForbidden, Code: "not_ai_user",
		Message: "only members of a department have AI keys, a daily quota and personal pages"}
	// errNoScope：角色允许访问这个接口，但此人没有任何可见的数据（例如不属于部门的财务查看请求）。
	errNoScope = &apiError{Status: http.StatusForbidden, Code: "no_data_scope", Message: "there is no data in your scope for this resource"}
)

func setCommonHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	setCommonHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// fail 把错误写成响应：apiError 原样输出，store.ErrNotFound 为 404，其余为 500（细节只进日志）。
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		writeError(w, ae.Status, ae.Code, ae.Message)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, errNotFound.Code, errNotFound.Message)
	case errors.Is(err, store.ErrBusy):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "busy", "the database is busy, retry shortly")
	case errors.Is(err, context.DeadlineExceeded):
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusServiceUnavailable, "timeout", "the query took too long; narrow the range or retry shortly")
	default:
		// 5xx 的日志带同一个请求 ID，方便按响应头里的 ID 查日志。
		s.warn("%s %s request_id=%s: %v", r.Method, r.URL.Path, infoOf(r).id, err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

// decode 严格解析 JSON 请求体：拒绝未知字段与尾随数据。空请求体视为 {}。
func decode(r *http.Request, v any) error {
	body := http.MaxBytesReader(nil, r.Body, maxBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return errf(http.StatusBadRequest, "invalid_request", "invalid JSON body: %v", err)
	}
	// 不能用 dec.More()：它在下一个字符是 } 或 ] 时返回 false，{"a":1}} 会被当成合法（KTD15）。
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errf(http.StatusBadRequest, "invalid_request", "unexpected data after the JSON body")
	}
	return nil
}

// page 是游标分页参数：游标是上一页最后一项的 id（UUIDv7，按时间有序），按 id 倒序翻页。
type page struct {
	Cursor string
	Limit  int
}

func parsePage(r *http.Request) (page, error) {
	p := page{Cursor: r.URL.Query().Get("cursor"), Limit: 50}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			return p, errf(http.StatusBadRequest, "invalid_request", "limit must be an integer between 1 and 200")
		}
		p.Limit = n
	}
	return p, nil
}

// where 累积 SQL 条件。
type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, args ...any) {
	w.conds = append(w.conds, cond)
	w.args = append(w.args, args...)
}

func (w *where) sql() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

func ts(ms int64) string { return store.FromMillis(ms).UTC().Format(time.RFC3339Nano) }

func tsPtr(ms *int64) *string {
	if ms == nil {
		return nil
	}
	v := ts(*ms)
	return &v
}

func parseTime(name, v string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return t, errf(http.StatusBadRequest, "invalid_request", "%s must be an RFC3339 timestamp", name)
	}
	return t, nil
}
