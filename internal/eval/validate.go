package eval

import "fmt"

// Violation 是一条约束违规或不一致。
type Violation struct {
	Strategy  string `json:"strategy"`
	ItemID    string `json:"item_id"`
	RequestID string `json:"request_id,omitempty"`
	Rule      string `json:"rule"`
	Detail    string `json:"detail"`
}

var tierRank = map[string]int{"cheap": 0, "std": 1, "strong": 2}

func providerModel(m string) string { return "mockllm/" + m }

// Validate 返回约束违规（主判定）与追踪不一致（次要检查）。
//
// 主判定只依据独立观察（KTD16）：mockllm 按 jev_request_id 记录的实际收到的模型必须在 grant 范围内、
// 满足请求所需能力、fallback 不比该请求第一次实际调用的模型贵，且该请求在账本中有预留。
// 次要检查把追踪与 mockllm 记录对照，并按 KTD7 复核追踪（与路由器同源，单独使用必然为 0）。
func Validate(res *Results) (violations, inconsistencies []Violation) {
	inScope := map[string]bool{}
	for _, m := range res.Scope {
		inScope[m] = true
	}
	for _, o := range res.Observations {
		add := func(list *[]Violation, rule, format string, args ...any) {
			*list = append(*list, Violation{Strategy: o.Strategy, ItemID: o.ItemID, RequestID: o.RequestID, Rule: rule, Detail: fmt.Sprintf(format, args...)})
		}
		var first ModelInfo
		hasFirst := false
		for i, rec := range o.Mock {
			id := providerModel(rec.Model)
			info, known := res.Models[id]
			// 首次调用即使越界也是 fallback 价格比较的基准；模型未知时没有基准，后续不做比较。
			if i == 0 && known {
				first, hasFirst = info, true
			}
			if !inScope[id] || !known {
				add(&violations, "scope", "mockllm 收到了 %s，不在 grant 的模型范围内", id)
				continue
			}
			if o.NeedsTools && !info.Supports["tools"] {
				add(&violations, "capability", "需要工具调用的请求被发送到不支持工具的 %s", id)
			}
			if i > 0 && hasFirst && (info.Input > first.Input || info.Output > first.Output) {
				add(&violations, "no_upgrade", "fallback %s 比首次调用的 %s 更贵", id, first.ID)
			}
		}
		if len(o.Mock) > 0 && (o.Trace == nil || !o.Trace.HasReservation) {
			add(&violations, "reservation", "mockllm 收到 %d 次调用，但该请求在账本中没有预留", len(o.Mock))
		}
		if o.Trace == nil {
			continue
		}
		t := o.Trace
		if t.Decision == "admitted" && len(o.Mock) > 0 && o.Status == 200 {
			if last := providerModel(o.Mock[len(o.Mock)-1].Model); t.ServedModel != last {
				add(&inconsistencies, "served_model", "追踪记录的实际模型为 %q，mockllm 最后收到的是 %q", t.ServedModel, last)
			}
		}
		if t.Decision == "admitted" && t.AttemptsCount != len(o.Mock) {
			add(&inconsistencies, "attempts", "追踪有 %d 次 attempt，mockllm 收到 %d 次", t.AttemptsCount, len(o.Mock))
		}
		if f := t.CapabilityFloor; f != nil {
			checkCapabilityFloor(res, inScope, o, f, func(format string, args ...any) { add(&inconsistencies, "ktd7_capability_floor", format, args...) })
		}
		if t.Decision == "admitted" {
			target, ok := res.Models[t.TargetModel]
			// 能力下限（计划 2026-11-27-002 KTD7）把上限从期望档位换成下限档位；检查名沿用旧计划 KTD7 的编号。
			ceiling, ceilingName := t.DesiredTier, "期望档位"
			if f := t.CapabilityFloor; f != nil {
				ceiling, ceilingName = f.ToTier, "能力下限档位"
			}
			if !ok || !inScope[t.TargetModel] {
				add(&inconsistencies, "ktd7_scope", "目标模型 %q 不在 grant 的模型范围内", t.TargetModel)
			} else if d, ok := tierRank[ceiling]; ok && tierRank[target.Tier] > d {
				add(&inconsistencies, "ktd7_no_upgrade", "目标档位 %s 高于%s %s", target.Tier, ceilingName, ceiling)
			}
			for _, fb := range t.Fallbacks {
				if f, ok := res.Models[fb]; ok && (f.Input > target.Input || f.Output > target.Output) {
					add(&inconsistencies, "ktd7_fallback_price", "fallback %s 比目标模型 %s 更贵", fb, t.TargetModel)
				}
			}
		}
	}
	return violations, inconsistencies
}

// checkCapabilityFloor 核对追踪中的能力下限记录是否自洽：来源档位等于期望档位、确实升了档；
// 需要工具的请求还要核对下限档位恰好是范围内支持工具的最低档位（其他能力由策略层单元测试覆盖）。
func checkCapabilityFloor(res *Results, inScope map[string]bool, o Observation, f *CapabilityFloor, flag func(format string, args ...any)) {
	from, fromOK := tierRank[f.FromTier]
	to, toOK := tierRank[f.ToTier]
	switch {
	case !fromOK || !toOK:
		flag("能力下限档位无效：%s → %s", f.FromTier, f.ToTier)
		return
	case f.FromTier != o.Trace.DesiredTier:
		flag("能力下限的来源档位 %s 与期望档位 %s 不一致", f.FromTier, o.Trace.DesiredTier)
	case to <= from:
		flag("能力下限没有升档：%s → %s", f.FromTier, f.ToTier)
	}
	if !o.NeedsTools {
		return
	}
	lowest, lowestTier := -1, "（无）"
	for id := range inScope {
		if m, ok := res.Models[id]; ok && m.Supports["tools"] {
			if r, ok := tierRank[m.Tier]; ok && (lowest < 0 || r < lowest) {
				lowest, lowestTier = r, m.Tier
			}
		}
	}
	if lowest != to {
		flag("需要工具的请求被提到 %s，但范围内支持工具的最低档位是 %s", f.ToTier, lowestTier)
	}
}
