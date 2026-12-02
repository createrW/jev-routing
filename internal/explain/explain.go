// Package explain 把请求的结果翻译成白话（计划 003 的 KTD9）：异常列表、请求详情与问答机器人共用同一套说法，
// 控制台只显示服务端给出的文字。解释只依据追踪里的元数据，从不包含 prompt、输出或任何密钥。
package explain

import (
	"fmt"
	"strings"
	"time"
)

// 异常类别（R19）。
const (
	CategoryQuotaExhausted   = "quota_exhausted"     // 当日额度用完
	CategoryBudget           = "budget_insufficient" // Key 或部门预算不足
	CategoryModelNotAllowed  = "model_not_permitted" // 模型不在 Key 的范围内
	CategoryKeyInvalid       = "key_revoked_or_expired"
	CategoryRateLimited      = "rate_limited"       // 同一个 Key 的在途请求太多
	CategoryUpstreamFailed   = "upstream_failed"    // 上游全部失败
	CategoryServedByFallback = "served_by_fallback" // 由 fallback 模型完成
	CategoryJevFallback      = "jev_fallback"       // Jev 不可用，回退到静态规则
	CategoryUsageUnknown     = "usage_unknown"      // 用量未知，等待对账
	CategoryOtherRejected    = "other_rejected"     // 其他拒绝（请求不合法、能力不满足等）
	CategoryNormal           = "normal"
)

// Categories 是异常类别的固定顺序（看板按它展示）。
var Categories = []string{CategoryQuotaExhausted, CategoryBudget, CategoryModelNotAllowed, CategoryKeyInvalid, CategoryRateLimited,
	CategoryUpstreamFailed, CategoryServedByFallback, CategoryJevFallback, CategoryUsageUnknown, CategoryOtherRejected}

// CategoryTitles 是类别的中文名称。
var CategoryTitles = map[string]string{
	CategoryQuotaExhausted:   "当日额度用完",
	CategoryBudget:           "预算不足",
	CategoryModelNotAllowed:  "模型不在范围内",
	CategoryKeyInvalid:       "Key 已撤销或过期",
	CategoryRateLimited:      "请求过于频繁",
	CategoryUpstreamFailed:   "上游全部失败",
	CategoryServedByFallback: "由备用模型完成",
	CategoryJevFallback:      "智能路由回退到静态规则",
	CategoryUsageUnknown:     "用量未知，等待对账",
	CategoryOtherRejected:    "请求被拒绝",
	CategoryNormal:           "正常完成",
}

// CategoryTitlesEN is the English category title map used when Accept-Language starts with "en".
var CategoryTitlesEN = map[string]string{
	CategoryQuotaExhausted:   "Daily quota exhausted",
	CategoryBudget:           "Insufficient budget",
	CategoryModelNotAllowed:  "Model not permitted",
	CategoryKeyInvalid:       "Key revoked or expired",
	CategoryRateLimited:      "Rate limited",
	CategoryUpstreamFailed:   "All upstreams failed",
	CategoryServedByFallback: "Completed via fallback",
	CategoryJevFallback:      "Router fell back to static rules",
	CategoryUsageUnknown:     "Usage unknown, pending reconciliation",
	CategoryOtherRejected:    "Request rejected",
	CategoryNormal:           "Completed normally",
}

// CategoryTitlesFor returns category titles matching the requested language ("en" vs default Chinese).
func CategoryTitlesFor(lang string) map[string]string {
	if isEnglish(lang) {
		return CategoryTitlesEN
	}
	return CategoryTitles
}

func isEnglish(lang string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(lang)), "en")
}

// Facts 是解释一个请求需要的追踪元数据。
type Facts struct {
	Decision        string // admitted / rejected
	RejectCode      string
	TargetModel     string
	ServedModel     string
	AttemptsCount   int64
	SettlementState string
	RouteSource     string
	CostMicros      int64
	// ResetAt 是当日额度的刷新时刻（只对额度用完有意义，可为零值）。
	ResetAt time.Time
	// Location 是企业时区，用来把刷新时刻写成当地时间（为空时用 UTC）。
	Location *time.Location
}

// Explanation 是一个请求的白话解释。
type Explanation struct {
	Category string `json:"category"`
	Title    string `json:"title"`
	Text     string `json:"text"`
}

// Anomalous 报告类别是否算异常。
func (e Explanation) Anomalous() bool { return e.Category != CategoryNormal }

// USD 把 micro-USD 写成美元（两位小数；不足一分时保留到 6 位）。
func USD(micros int64) string {
	if micros != 0 && micros < 10_000 && micros > -10_000 {
		return fmt.Sprintf("$%.6f", float64(micros)/1e6)
	}
	return fmt.Sprintf("$%.2f", float64(micros)/1e6)
}

func clock(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format("01-02 15:04")
}

// Request 解释一个请求的结果（默认中文）。
func Request(f Facts) Explanation {
	return RequestLang(f, "zh")
}

// RequestLang returns a plain-language explanation localized for lang ("en" for English; default Simplified Chinese).
func RequestLang(f Facts, lang string) Explanation {
	if isEnglish(lang) {
		return requestEN(f)
	}
	return requestZH(f)
}

func requestZH(f Facts) Explanation {
	e := func(category, text string) Explanation {
		return Explanation{Category: category, Title: CategoryTitles[category], Text: text}
	}
	if f.Decision == "rejected" {
		switch f.RejectCode {
		case "daily_quota_exhausted":
			text := "今天的 AI 额度已经不够这个请求使用。"
			if !f.ResetAt.IsZero() {
				text += "额度将在 " + clock(f.ResetAt, f.Location) + " 刷新"
				if f.Location != nil {
					text += "（" + f.Location.String() + "）"
				}
				text += "。"
			}
			return e(CategoryQuotaExhausted, text+"急需更多额度可以在“我的申请”里提交提额申请，由团队负责人审批。")
		case "budget_insufficient":
			return e(CategoryBudget, "这个 Key 或所在部门的预算不够这个请求使用。请联系部门负责人或 AI 管理员。")
		case "model_not_permitted":
			return e(CategoryModelNotAllowed, "请求的模型不在这个 Key 的允许范围内。可以改用 model=auto，或申请一个包含该模型的新 Key。")
		case "key_revoked", "key_expired", "invalid_api_key":
			return e(CategoryKeyInvalid, "这个 Key 已被撤销、已过期或无效。默认 Key 会自动换发，请到“我的 AI”查看并复制新的 Key。")
		case "rate_limited":
			return e(CategoryRateLimited, "同一个 Key 同时进行的请求太多，请等前面的请求完成后再试。")
		case "no_daily_quota":
			return e(CategoryOtherRejected, "Key 的所有者不属于任何部门，没有每日额度。请联系 AI 管理员。")
		case "no_capable_model":
			return e(CategoryOtherRejected, "Key 范围内没有模型能处理这个请求（例如需要工具调用或识图），请调整请求或申请包含合适模型的 Key。")
		case "invalid_request", "endpoint_not_permitted":
			return e(CategoryOtherRejected, "请求格式不被接受（字段不合法或调用了不允许的接口），请检查请求内容。")
		case "ledger_unavailable", "gateway_draining":
			return e(CategoryOtherRejected, "网关暂时繁忙或正在重启，请稍后重试。")
		}
		return e(CategoryOtherRejected, "请求被网关拒绝（"+f.RejectCode+"）。")
	}
	switch {
	case f.SettlementState == "usage_unknown" || f.SettlementState == "provisional":
		return e(CategoryUsageUnknown, "上游没有返回准确的用量，费用暂按保守估算记录，AI 管理员核对后会修正。")
	case f.ServedModel == "" && f.SettlementState != "" && f.SettlementState != "held":
		return e(CategoryUpstreamFailed, "所有可用的模型都没有成功返回结果，这次请求没有收费。可以稍后重试。")
	case f.AttemptsCount > 1 && f.ServedModel != "" && f.ServedModel != f.TargetModel:
		return e(CategoryServedByFallback, fmt.Sprintf("首选模型 %s 没有成功，由备用模型 %s 完成，按实际使用的模型计费。", f.TargetModel, f.ServedModel))
	case f.RouteSource == "static_fallback":
		return e(CategoryJevFallback, "智能路由暂时不可用，这次按静态规则选择了模型，结果不受影响。")
	}
	text := "请求已完成。"
	if f.CostMicros > 0 {
		text = "请求已完成，费用 " + USD(f.CostMicros) + "，已计入当天额度。"
	}
	return e(CategoryNormal, text)
}

func requestEN(f Facts) Explanation {
	e := func(category, text string) Explanation {
		return Explanation{Category: category, Title: CategoryTitlesEN[category], Text: text}
	}
	if f.Decision == "rejected" {
		switch f.RejectCode {
		case "daily_quota_exhausted":
			text := "Your remaining daily AI quota is insufficient for this request."
			if !f.ResetAt.IsZero() {
				text += " Quota resets at " + clock(f.ResetAt, f.Location)
				if f.Location != nil {
					text += " (" + f.Location.String() + ")"
				}
				text += "."
			}
			return e(CategoryQuotaExhausted, text+" You can submit a temporary quota increase in My Requests for approval.")
		case "budget_insufficient":
			return e(CategoryBudget, "This key or department lacks sufficient remaining budget. Contact your department head or AI admin.")
		case "model_not_permitted":
			return e(CategoryModelNotAllowed, "The requested model is outside this key's allowed model scope. Use model=auto or request a new key with access.")
		case "key_revoked", "key_expired", "invalid_api_key":
			return e(CategoryKeyInvalid, "This key has been revoked, expired, or is invalid. Default keys auto-reissue; copy your active key in My AI.")
		case "rate_limited":
			return e(CategoryRateLimited, "Too many in-flight requests on this key. Wait for active requests to finish and retry.")
		case "no_daily_quota":
			return e(CategoryOtherRejected, "The key owner does not belong to a department and has no managed daily quota. Contact an AI admin.")
		case "no_capable_model":
			return e(CategoryOtherRejected, "No model within key scope supports the required capabilities (e.g., tools or vision). Adjust the request or apply for a capable key.")
		case "invalid_request", "endpoint_not_permitted":
			return e(CategoryOtherRejected, "The request format or endpoint was rejected. Inspect the payload and try again.")
		case "ledger_unavailable", "gateway_draining":
			return e(CategoryOtherRejected, "The gateway is temporarily busy or draining for restart. Please retry shortly.")
		}
		return e(CategoryOtherRejected, "Request rejected by gateway ("+f.RejectCode+").")
	}
	switch {
	case f.SettlementState == "usage_unknown" || f.SettlementState == "provisional":
		return e(CategoryUsageUnknown, "Upstream did not return exact token usage. A provisional estimate was recorded pending AI admin reconciliation.")
	case f.ServedModel == "" && f.SettlementState != "" && f.SettlementState != "held":
		return e(CategoryUpstreamFailed, "All candidate upstream models failed. Zero cost was charged; please retry shortly.")
	case f.AttemptsCount > 1 && f.ServedModel != "" && f.ServedModel != f.TargetModel:
		return e(CategoryServedByFallback, fmt.Sprintf("Primary model %s failed; completed by fallback model %s and billed at the serving model's rate.", f.TargetModel, f.ServedModel))
	case f.RouteSource == "static_fallback":
		return e(CategoryJevFallback, "Intent classifier was unavailable; routed deterministically via static rules with full response integrity.")
	}
	text := "Request completed."
	if f.CostMicros > 0 {
		text = "Request completed; settled cost " + USD(f.CostMicros) + " applied to today's quota."
	}
	return e(CategoryNormal, text)
}
