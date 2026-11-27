package gateway

import (
	"encoding/json"
	"net/http"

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
	return &schemas.HTTPResponse{
		StatusCode: e.Status,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       e.body(),
	}
}

func errInvalidAPIKey(msg string) *gwError {
	return &gwError{Status: http.StatusUnauthorized, Code: CodeInvalidAPIKey, Message: msg}
}

func errInvalidRequest(msg string) *gwError {
	return &gwError{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Message: msg}
}

func errLedgerUnavailable(msg string) *gwError {
	return &gwError{Status: http.StatusServiceUnavailable, Code: CodeLedgerUnavailable, Message: msg}
}
