// Package controlplane 提供 /jev/api/v1：申请与审批、grant 管理、请求追踪与部门成本（U13、KTD11）。
//
// 鉴权使用每个 principal 的 bearer token（只在内存中保留哈希）；角色与可见性集中在 roles.go。
// 所有响应带 Cache-Control: no-store；请求体拒绝未知字段。
package controlplane

import (
	"context"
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
	Now     func() time.Time
	Logger  Logger
}

// Server 实现 http.Handler。
type Server struct {
	d      Deps
	mux    *http.ServeMux
	routes []string
}

// New 创建控制面并注册路由。
func New(d Deps) *Server {
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &Server{d: d, mux: http.NewServeMux()}
	s.route("GET", "/me", s.me)
	s.route("GET", "/models", s.listModels)
	s.route("POST", "/applications", s.createApplication)
	s.route("GET", "/applications", s.listApplications)
	s.route("GET", "/applications/{id}", s.getApplication)
	s.route("POST", "/applications/{id}/approve", s.approveApplication)
	s.route("POST", "/applications/{id}/reject", s.rejectApplication)
	s.route("GET", "/grants", s.listGrants)
	s.route("GET", "/grants/{id}", s.getGrant)
	s.route("POST", "/grants/{id}/reveal", s.revealGrant)
	s.route("POST", "/grants/{id}/revoke", s.revokeGrant)
	s.route("GET", "/requests", s.listRequests)
	s.route("GET", "/requests/{id}", s.getRequest)
	s.route("POST", "/grants/{id}/reset-reveal", s.resetReveal)
	s.route("GET", "/costs/departments", s.departmentCosts)
	s.route("GET", "/reconciliation", s.listReconciliation)
	s.route("POST", "/reconciliation/run", s.runReconciliation)
	s.route("POST", "/reconciliation/{id}/accept", s.acceptItem)
	s.route("POST", "/reconciliation/{id}/adjust", s.adjustItem)
	s.route("GET", "/audit", s.listAudit)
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

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

type handlerFunc func(w http.ResponseWriter, r *http.Request, p store.Principal)

func (s *Server) route(method, path string, h handlerFunc) {
	full := APIPrefix + path
	s.routes = append(s.routes, method+" "+full)
	// 写操作接入通用幂等存储；领取 Key 的响应含明文，不进入存储（KTD12）。
	idempotent := method == http.MethodPost && path != "/grants/{id}/reveal"
	s.mux.HandleFunc(method+" "+full, func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authenticate(w, r)
		if !ok {
			return
		}
		if key := r.Header.Get("Idempotency-Key"); idempotent && key != "" {
			s.idempotent(w, r, p, key, h)
			return
		}
		h(w, r, p)
	})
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
