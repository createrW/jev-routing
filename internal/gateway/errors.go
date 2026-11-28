package gateway

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/maximhq/bifrost/core/schemas"
)

// 网关错误码（OpenAI 风格错误体中的 error.code）。
const (
	CodeInvalidAPIKey        = "invalid_api_key"
	CodeKeyRevoked           = "key_revoked"
	CodeKeyExpired           = "key_expired"
	CodeModelNotPermitted    = "model_not_permitted"
	CodeEndpointNotPermitted = "endpoint_not_permitted"
	CodeNoCapableModel       = "no_capable_model"
	CodeInvalidRequest       = "invalid_request"
	CodeBudgetInsufficient   = "budget_insufficient"
	// CodeDailyQuotaExhausted：当日额度放不下这个请求（计划 003 的 R9）。
	CodeDailyQuotaExhausted = "daily_quota_exhausted"
	// CodeNoDailyQuota：Key 的所有者不属于任何部门，没有每日额度可以约束它（只可能来自 v0.2 遗留数据）。
	CodeNoDailyQuota = "no_daily_quota"
	CodeLedgerUnavailable    = "ledger_unavailable"
	CodeRouteNotApproved     = "route_not_approved"
	CodeRateLimited          = "rate_limited"
	CodeDraining             = "gateway_draining"
	CodeInternal             = "internal_error"
)

// gwError 是 Gate 返回给客户端的错误。
type gwError struct {
	Status  int
	Code    string
	Message string
	// Extra 合并进 error 对象（例如 402 的剩余额、冻结额与所需 W）。
	Extra map[string]any
	// RetryAfter 大于 0 时写入 Retry-After 响应头（秒）：限流、排空与暂时不可用的 429/503（计划 003 的 KTD15）。
	RetryAfter int
}

func (e *gwError) Error() string { return e.Code + ": " + e.Message }

func (e *gwError) body() []byte {
	typ := "invalid_request_error"
	switch {
	case e.Status == http.StatusUnauthorized:
		typ = "authentication_error"
	case e.Status == http.StatusForbidden:
		typ = "permission_error"
	case e.Status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case e.Status >= 500:
		typ = "server_error"
	}
	obj := map[string]any{"message": e.Message, "type": typ, "code": e.Code, "param": nil}
	for k, v := range e.Extra {
		obj[k] = v
	}
	b, _ := json.Marshal(map[string]any{"error": obj})
	return b
}

func (e *gwError) response() *schemas.HTTPResponse {
	headers := map[string]string{"Content-Type": "application/json"}
	if e.RetryAfter > 0 {
		headers["Retry-After"] = strconv.Itoa(e.RetryAfter)
	}
	return &schemas.HTTPResponse{StatusCode: e.Status, Headers: headers, Body: e.body()}
}

func errInvalidAPIKey(msg string) *gwError {
	return &gwError{Status: http.StatusUnauthorized, Code: CodeInvalidAPIKey, Message: msg}
}

func errInvalidRequest(msg string) *gwError {
	return &gwError{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Message: msg}
}

func errLedgerUnavailable(msg string) *gwError {
	return &gwError{Status: http.StatusServiceUnavailable, Code: CodeLedgerUnavailable, Message: msg, RetryAfter: 1}
}
