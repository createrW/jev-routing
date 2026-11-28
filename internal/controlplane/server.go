// Package controlplane 提供 /jev/api/v1：申请与审批、grant 管理、请求追踪与部门成本（U13、KTD11）。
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
	"sort"
	"strconv"
	"strings"
	"time"

	"jevrouting/internal/config"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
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
	ResetReveal(ctx context.Context, grantID string, actor robot.Actor, reason string) (bool, error)
}

// Reconciler 是控制面手动触发对账所需的能力。
type Reconciler interface {
	RunOnce(ctx context.Context) (reconcile.Report, error)
}

// Logger 是控制面使用的日志接口。
type Logger interface {
	Warn(msg string, args ...any)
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
	allowed map[string]roleSet
}

// New 创建控制面并注册路由。
func New(d Deps) *Server {
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &Server{d: d, mux: http.NewServeMux(), allowed: map[string]roleSet{}}
	s.route("GET", "/me", everyone, s.me)
	s.route("GET", "/models", everyone, s.listModels)
	s.route("POST", "/applications", aiUserRoles, s.createApplication)
	s.route("GET", "/applications", everyone, s.listApplications)
	s.route("GET", "/applications/{id}", everyone, s.getApplication)
	s.route("POST", "/applications/{id}/approve", rolesOf(roleDeptHead), s.approveApplication)
	s.route("POST", "/applications/{id}/reject", rolesOf(roleDeptHead), s.rejectApplication)
	s.route("GET", "/grants", everyone, s.listGrants)
	s.route("GET", "/grants/{id}", everyone, s.getGrant)
	s.route("POST", "/grants/{id}/reveal", aiUserRoles, s.revealGrant)
	s.route("POST", "/grants/{id}/revoke", opsRoles, s.revokeGrant)
	s.route("GET", "/requests", everyone, s.listRequests)
	s.route("GET", "/requests/{id}", everyone, s.getRequest)
	s.route("POST", "/grants/{id}/reset-reveal", opsRoles, s.resetReveal)
	s.route("GET", "/costs/departments", costRoles, s.departmentCosts)
	s.route("GET", "/reconciliation", opsRoles, s.listReconciliation)
	s.route("POST", "/reconciliation/run", opsRoles, s.runReconciliation)
	s.route("POST", "/reconciliation/{id}/accept", opsRoles, s.acceptItem)
	s.route("POST", "/reconciliation/{id}/adjust", opsRoles, s.adjustItem)
	s.route("GET", "/audit", opsRoles, s.listAudit)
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

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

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
	// 写操作接入通用幂等存储；领取 Key 的响应含明文，不进入存储（KTD12）。
	idempotent := method == http.MethodPost && path != "/grants/{id}/reveal"
	s.mux.HandleFunc(method+" "+full, func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticate(w, r)
		if !ok {
			return
		}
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
		writeError(w, http.StatusServiceUnavailable, "busy", "the database is busy, retry shortly")
	default:
		s.warn("%s %s: %v", r.Method, r.URL.Path, err)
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
	if dec.More() {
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
