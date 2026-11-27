// Package policy 用纯函数实现 KTD7 的路由决策顺序：权限与能力过滤、可行性预检查、
// 按期望档位排序候选、为每个候选生成 fallback 链并计算预留额 W。
// 它对期望档位的来源（jev、static、fixed）一视同仁，不做任何 I/O。
package policy

import "fmt"

// 排除原因的类别（KTD7）；控制台按类别分组，评测校验器按类别比对。
const (
	CategoryPermission = "permission"
	CategoryCapability = "capability"
	CategoryBudget     = "budget"
	CategoryCostCeil   = "cost_ceiling"
)

// 子码。
const (
	SubScopeLimited   = "scope_limited"
	SubContext        = "context"
	SubOutput         = "output"
	SubTools          = "tools"
	SubVision         = "vision"
	SubJSON           = "json"
	SubStream         = "stream"
	SubInsufficient   = "insufficient"
	SubAboveDesired   = "above_desired_tier"
	SubPolicyRejected = "budget_policy_reject"
)

// Exclusion 是一个被排除的模型及原因。
type Exclusion struct {
	Model    string `json:"model"`
	Category string `json:"category"`
	Subcode  string `json:"subcode"`
	Detail   string `json:"detail,omitempty"`
}

// Reason 返回“类别/子码”形式的原因码。
func (e Exclusion) Reason() string { return e.Category + "/" + e.Subcode }

// 拒绝原因码（对外的 error code）。
const (
	CodeModelNotPermitted  = "model_not_permitted"
	CodeNoCapableModel     = "no_capable_model"
	CodeBudgetInsufficient = "budget_insufficient"
)

// Rejection 是在调用策略或准入之前就能确定的拒绝结论。
type Rejection struct {
	Status   int    `json:"status"`
	Code     string `json:"code"`
	Category string `json:"category"`
	Subcode  string `json:"subcode,omitempty"`
	Message  string `json:"message"`
	// RequiredMicros 与 RemainingMicros 只用于预算不足（402 响应体）。
	RequiredMicros  int64 `json:"required_micros,omitempty"`
	RemainingMicros int64 `json:"remaining_micros,omitempty"`
}

func (r *Rejection) Error() string {
	return fmt.Sprintf("policy: %s (%s/%s): %s", r.Code, r.Category, r.Subcode, r.Message)
}

func permissionRejection(msg string) *Rejection {
	return &Rejection{Status: 403, Code: CodeModelNotPermitted, Category: CategoryPermission, Subcode: SubScopeLimited, Message: msg}
}

func capabilityRejection(sub, msg string) *Rejection {
	return &Rejection{Status: 400, Code: CodeNoCapableModel, Category: CategoryCapability, Subcode: sub, Message: msg}
}

func budgetRejection(required, remaining int64) *Rejection {
	return &Rejection{Status: 402, Code: CodeBudgetInsufficient, Category: CategoryBudget, Subcode: SubInsufficient,
		Message:        fmt.Sprintf("remaining budget %d micro-USD cannot cover the required reserve %d micro-USD", remaining, required),
		RequiredMicros: required, RemainingMicros: remaining}
}
