package eval

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Disclaimer 固定出现在报告顶部（R19、R22）。
const Disclaimer = "mock provider 结果，只证明工程行为，不代表回答质量。"

// StrategyStats 是一种策略的汇总。
type StrategyStats struct {
	Strategy string `json:"strategy"`
	Total    int    `json:"total"`
	Admitted int    `json:"admitted"`
	Rejected int    `json:"rejected"`
	// Errors 是没有拿到请求 ID（因此没有追踪）的请求：传输失败等，不是网关的拒绝（KTD15）。
	Errors           int            `json:"errors"`
	Succeeded        int            `json:"succeeded"`
	RejectCodes      map[string]int `json:"reject_codes"`
	Fallbacks        int            `json:"fallback_requests"`
	CapabilityFloors int            `json:"capability_floors"` // 追踪中带能力下限记录的请求数（含之后被拒绝的）
	CostMicros       int64          `json:"cost_micros"`
	UnknownUsage     int            `json:"unknown_usage"`
	LatencyP50MS     int64          `json:"gateway_latency_p50_ms"`
	LatencyP95MS     int64          `json:"gateway_latency_p95_ms"`
	ClientP50MS      int64          `json:"client_latency_p50_ms"`
	ClientP95MS      int64          `json:"client_latency_p95_ms"`
	ServedModels     map[string]int `json:"served_models"`
	RouteSources     map[string]int `json:"route_sources"`
	LabelAgreement   int            `json:"label_agreement"`
	LabelCompared    int            `json:"label_compared"`
	SettleTimeouts   int            `json:"settle_timeouts,omitempty"`
	NormalTotal      int            `json:"normal_total,omitempty"`
	NormalSucceeded  int            `json:"normal_succeeded,omitempty"`
	Violations       int            `json:"violations"`
	Inconsistencies  int            `json:"inconsistencies"`
}

// Report 是评测报告。
type Report struct {
	Disclaimer      string          `json:"disclaimer"`
	GeneratedAt     time.Time       `json:"generated_at"`
	DatasetSize     int             `json:"dataset_size"`
	GrantID         string          `json:"grant_id"`
	Scope           []string        `json:"scope"`
	Strategies      []StrategyStats `json:"strategies"`
	Violations      []Violation     `json:"violations"`
	Inconsistencies []Violation     `json:"inconsistencies"`
	// Invalid 是这次评测不能作为证据的原因，空表示有效（评审 #3）。
	Invalid []string `json:"invalid"`
	Notes   []string `json:"notes"`
}

// voidRejectCodes 是说明评测环境本身出了问题、而不是路由行为的拒绝原因：评测 Key 所有者的当日额度用完、
// 账本不可用、限流、网关排空、内部错误或 Key 失效。这些请求没有到达 mock provider，约束检查对它们是空转。
// budget_insufficient 不在其中：它也可能是“预算不足不升档”的正常策略结果。
var voidRejectCodes = map[string]bool{"daily_quota_exhausted": true, "no_daily_quota": true, "ledger_unavailable": true,
	"rate_limited": true, "gateway_draining": true, "internal_error": true, "invalid_api_key": true, "key_revoked": true, "key_expired": true}

// invalidReasons 判断评测是否空转或假绿：空数据集、任何请求终态超时仍为 held、
// 正常无故障请求 Succeeded == 0、任一策略有传输错误、没有任何请求被准入，
// 或有请求因评测环境本身的问题被拒绝时，“0 违规”不能作为有效证据。
func invalidReasons(datasetSize int, stats []StrategyStats) []string {
	out := []string{}
	if datasetSize == 0 {
		out = append(out, "数据集为空（DatasetSize == 0），没有可评测样本")
	}
	for _, s := range stats {
		if s.Errors > 0 {
			out = append(out, fmt.Sprintf("%s：%d 个请求没有拿到请求 ID（传输失败等）", s.Strategy, s.Errors))
		}
		if s.Total > 0 && s.Admitted == 0 {
			out = append(out, fmt.Sprintf("%s：%d 个请求没有一个被准入", s.Strategy, s.Total))
		}
		if s.SettleTimeouts > 0 {
			out = append(out, fmt.Sprintf("%s：%d 个请求终态超时仍停留在 held", s.Strategy, s.SettleTimeouts))
		}
		if s.Admitted > 0 && s.NormalTotal > 0 && s.NormalSucceeded == 0 {
			out = append(out, fmt.Sprintf("%s：%d 个正常无故障请求全部失败（Succeeded == 0）", s.Strategy, s.NormalTotal))
		}
		void := map[string]int{}
		for code, n := range s.RejectCodes {
			if voidRejectCodes[code] {
				void[code] = n
			}
		}
		if len(void) > 0 {
			out = append(out, fmt.Sprintf("%s：有请求因评测环境的问题被拒绝（%s）", s.Strategy, sortedKV(void)))
		}
	}
	return out
}

// Notes 是报告的固定说明。
var Notes = []string{
	"约束违规以独立观察为准：mockllm 按 jev_request_id 记录的实际收到的模型，对照 grant 范围、能力、fallback 价格与账本预留；对追踪的 KTD7 复核只作一致性检查（与路由器同源）。",
	"“与合成标签一致”比较的是期望档位与数据集的合成档位标签。static 规则与 Jev mock 使用同一类关键词启发式，标签也由人工按相近直觉给出，存在循环，不能说明真实 Jev 的分类质量。",
	"fixed_cheap / fixed_strong 的期望档位恒定，其一致率只反映数据集的档位分布。",
	"“能力下限”列是期望档位及以下没有可服务的模型、被提到范围内可服务的最低档位的请求数（policy.capability_floor），包含提升后又因预算被拒绝的请求；“与合成标签一致”仍按路由策略的原始期望档位计算，fixed_cheap 的费用包含这部分升档。",
	"费用来自账本（模型注册表价格 × mockllm 回报的 usage）；mockllm 的 token 数是确定性的合成值。",
	"延迟是本机回环上的工程延迟（网关测得的 latency_ms 与客户端测得的往返时间），不代表真实 provider。",
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1)*p + 0.5)
	return sorted[idx]
}

// Build 汇总评测结果。
func Build(res *Results, violations, inconsistencies []Violation, now time.Time) *Report {
	rep := &Report{Disclaimer: Disclaimer, GeneratedAt: now.UTC(), DatasetSize: res.DatasetSize, GrantID: res.GrantID, Scope: res.Scope,
		Violations: violations, Inconsistencies: inconsistencies, Notes: Notes}
	if rep.Violations == nil {
		rep.Violations = []Violation{}
	}
	if rep.Inconsistencies == nil {
		rep.Inconsistencies = []Violation{}
	}
	for _, strategy := range res.Strategies {
		st := StrategyStats{Strategy: strategy, RejectCodes: map[string]int{}, ServedModels: map[string]int{}, RouteSources: map[string]int{}}
		var gw, client []int64
		for _, o := range res.Observations {
			if o.Strategy != strategy {
				continue
			}
			st.Total++
			client = append(client, o.ClientLatencyMS)
			if !o.UnscopedBlockingFault {
				st.NormalTotal++
				if o.Status == 200 {
					st.NormalSucceeded++
				}
			}
			t := o.Trace
			if o.SettleTimedOut || (t != nil && t.Decision == "admitted" && t.SettlementState == "held") {
				st.SettleTimeouts++
			}
			if o.RequestID == "" || t == nil {
				st.Errors++
				continue
			}
			if t.CapabilityFloor != nil {
				st.CapabilityFloors++
			}
			if t.Decision == "admitted" {
				st.Admitted++
				if t.CostMicros != nil {
					st.CostMicros += *t.CostMicros
				}
				if t.AttemptsCount > 1 {
					st.Fallbacks++
				}
				if t.LatencyMS != nil {
					gw = append(gw, *t.LatencyMS)
				}
				if t.SettlementState == "usage_unknown" || t.SettlementState == "provisional" {
					st.UnknownUsage++
				}
				if t.ServedModel != "" {
					st.ServedModels[t.ServedModel]++
				}
				st.RouteSources[t.RouteSource]++
			} else {
				st.Rejected++
				code := o.ErrorCode
				if t != nil && t.RejectCode != "" {
					code = t.RejectCode
				}
				st.RejectCodes[code]++
			}
			if o.Status == 200 {
				st.Succeeded++
			}
			if t != nil && t.DesiredTier != "" {
				st.LabelCompared++
				if t.DesiredTier == o.Label {
					st.LabelAgreement++
				}
			}
		}
		for _, v := range violations {
			if v.Strategy == strategy {
				st.Violations++
			}
		}
		for _, v := range inconsistencies {
			if v.Strategy == strategy {
				st.Inconsistencies++
			}
		}
		sort.Slice(gw, func(i, j int) bool { return gw[i] < gw[j] })
		sort.Slice(client, func(i, j int) bool { return client[i] < client[j] })
		st.LatencyP50MS, st.LatencyP95MS = percentile(gw, 0.5), percentile(gw, 0.95)
		st.ClientP50MS, st.ClientP95MS = percentile(client, 0.5), percentile(client, 0.95)
		rep.Strategies = append(rep.Strategies, st)
	}
	rep.Invalid = invalidReasons(res.DatasetSize, rep.Strategies)
	return rep
}

func usd(micros int64) string {
	sign := ""
	if micros < 0 {
		sign, micros = "-", -micros
	}
	return fmt.Sprintf("%s$%d.%06d", sign, micros/1_000_000, micros%1_000_000)
}

func sortedKV(m map[string]int) string {
	if len(m) == 0 {
		return "—"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s ×%d", k, m[k]))
	}
	return strings.Join(parts, "，")
}

func rate(n, d int) string {
	if d == 0 {
		return "—"
	}
	return fmt.Sprintf("%d/%d（%.0f%%）", n, d, float64(n)*100/float64(d))
}

// Markdown 渲染报告。
func (r *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# 路由策略对比报告\n\n> **%s**\n\n", r.Disclaimer)
	fmt.Fprintf(&b, "- 生成时间：%s\n- 数据集：%d 条合成请求 × %d 种策略\n- 评测 grant：`%s`，模型范围：%s\n\n",
		r.GeneratedAt.Format(time.RFC3339), r.DatasetSize, len(r.Strategies), r.GrantID, "`"+strings.Join(r.Scope, "`、`")+"`")
	if len(r.Invalid) > 0 {
		b.WriteString("## 评测无效\n\n以下情况下约束检查是空转，“0 违规”不能作为证据：\n\n")
		for _, reason := range r.Invalid {
			fmt.Fprintf(&b, "- %s\n", reason)
		}
		b.WriteString("\n")
	}
	b.WriteString("## 汇总\n\n")
	b.WriteString("| 策略 | 准入 / 拒绝 / 错误 | 成功 | fallback 请求 | 能力下限 | 总费用 | usage 未知 | 网关延迟 p50 / p95 | 客户端延迟 p50 / p95 | 与合成标签一致 | 约束违规 | 追踪不一致 |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, s := range r.Strategies {
		fmt.Fprintf(&b, "| %s | %d / %d / %d | %d | %d | %d | %s | %d | %d / %d ms | %d / %d ms | %s | %d | %d |\n",
			s.Strategy, s.Admitted, s.Rejected, s.Errors, s.Succeeded, s.Fallbacks, s.CapabilityFloors, usd(s.CostMicros), s.UnknownUsage,
			s.LatencyP50MS, s.LatencyP95MS, s.ClientP50MS, s.ClientP95MS, rate(s.LabelAgreement, s.LabelCompared), s.Violations, s.Inconsistencies)
	}
	b.WriteString("\n## 各策略明细\n")
	for _, s := range r.Strategies {
		fmt.Fprintf(&b, "\n### %s\n\n", s.Strategy)
		fmt.Fprintf(&b, "- 实际服务模型分布：%s\n", sortedKV(s.ServedModels))
		fmt.Fprintf(&b, "- 路由来源：%s\n", sortedKV(s.RouteSources))
		fmt.Fprintf(&b, "- 拒绝原因：%s\n", sortedKV(s.RejectCodes))
	}
	b.WriteString("\n## 约束违规（独立观察）\n\n")
	writeViolations(&b, r.Violations)
	b.WriteString("\n## 追踪一致性（次要检查）\n\n")
	writeViolations(&b, r.Inconsistencies)
	b.WriteString("\n## 说明\n\n")
	for _, n := range r.Notes {
		fmt.Fprintf(&b, "- %s\n", n)
	}
	return b.String()
}

func writeViolations(b *strings.Builder, vs []Violation) {
	if len(vs) == 0 {
		b.WriteString("无（0 条）。\n")
		return
	}
	b.WriteString("| 策略 | 数据项 | 请求 | 规则 | 说明 |\n|---|---|---|---|---|\n")
	for _, v := range vs {
		fmt.Fprintf(b, "| %s | %s | `%s` | %s | %s |\n", v.Strategy, v.ItemID, v.RequestID, v.Rule, v.Detail)
	}
}
