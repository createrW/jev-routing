package policy

import (
	"fmt"
	"sort"

	"jevrouting/internal/models"
	"jevrouting/internal/pricing"
)

// Settings 是路由策略参数（来自运行时配置）。
type Settings struct {
	MaxFallbacks           int
	DefaultMaxOutputTokens int64
	TailAllowanceTokens    int64
	// CapabilityFloor 开启能力下限。零值为关闭；生产配置缺省开启（policy.capability_floor）。
	CapabilityFloor bool
}

// Floor 是一次能力下限的记录：期望档位及以下没有可服务的模型，生效档位被提高到可服务模型中的最低档位。
type Floor struct {
	FromTier models.Tier `json:"from_tier"`
	ToTier   models.Tier `json:"to_tier"`
	// Capabilities 是期望档位及以下被能力排除的原因码（如 capability/tools），已去重排序；
	// 为空表示期望档位及以下根本没有范围内的模型。
	Capabilities []string `json:"capabilities"`
}

// Grant 是与路由有关的 grant 属性。
type Grant struct {
	// Models 是批准的模型 id 范围。
	Models       []string
	BudgetPolicy string
}

// Budget 是准入前的剩余预算快照（只用于预检查；最终以账本事务内的判断为准）。
type Budget struct {
	RemainingMicros int64
	Unlimited       bool
}

func (b Budget) fits(w int64) bool { return b.Unlimited || w <= b.RemainingMicros }

// ChainAttempt 是已批准链中的一个 attempt。
type ChainAttempt struct {
	Model           string        `json:"model"`
	Tier            models.Tier   `json:"tier"`
	Price           pricing.Price `json:"price"`
	MaxOutputTokens int64         `json:"max_output_tokens"`
}

// Candidate 是一个候选主模型及其 fallback 链与预留额。
type Candidate struct {
	Model         string         `json:"model"`
	Tier          models.Tier    `json:"tier"`
	Chain         []ChainAttempt `json:"chain"`
	ReserveMicros int64          `json:"reserve_micros"`
}

// Fallbacks 返回链中除主模型外的模型 id。
func (c Candidate) Fallbacks() []string {
	var out []string
	for _, a := range c.Chain[1:] {
		out = append(out, a.Model)
	}
	return out
}

// Prepared 是权限与能力过滤、可行性预检查的结果（auto 分支在调用路由策略之前使用）。
type Prepared struct {
	// Capable 是权限允许且能力满足的模型。
	Capable  []models.Model
	Excluded []Exclusion
	// Rejection 非空表示请求在调用策略之前即被拒绝。
	Rejection *Rejection
	requested int64
	features  Features
	settings  Settings
	// capExcluded 是因能力被排除的范围内模型的档位与原因码，供能力下限记录触发原因。
	capExcluded []tieredReason
}

type tieredReason struct {
	tier   models.Tier
	reason string
}

// Prepare 过滤候选并做廉价的可行性预检查（KTD7）：候选集非空，且至少一个候选单独放得进剩余预算。
// 错误优先级：没有任何权限允许的模型 → 权限；有权限但都不满足能力 → 能力；都放不下 → 预算。
func Prepare(all []models.Model, g Grant, f Features, s Settings, b Budget) *Prepared {
	p := &Prepared{features: f, settings: s, requested: f.RequestedOutput(s.DefaultMaxOutputTokens)}
	scope := toSet(g.Models)
	permitted := 0
	var capProblem *Exclusion
	capRank := -1
	for _, m := range all {
		if !scope[m.ID] {
			p.Excluded = append(p.Excluded, Exclusion{Model: m.ID, Category: CategoryPermission, Subcode: SubScopeLimited, Detail: "model is outside the grant scope"})
			continue
		}
		permitted++
		if sub, detail := capabilityProblem(m, f, p.requested); sub != "" {
			ex := Exclusion{Model: m.ID, Category: CategoryCapability, Subcode: sub, Detail: detail}
			p.Excluded = append(p.Excluded, ex)
			p.capExcluded = append(p.capExcluded, tieredReason{tier: m.Tier, reason: ex.Reason()})
			// 报告最强（档位最高）的那个被排除模型的原因，最贴近“为什么没有模型能服务”。
			if r := m.Tier.Rank(); r > capRank {
				capRank, capProblem = r, &ex
			}
			continue
		}
		p.Capable = append(p.Capable, m)
	}
	switch {
	case permitted == 0:
		p.Rejection = permissionRejection("no model in the grant scope is available")
	case len(p.Capable) == 0:
		p.Rejection = capabilityRejection(capProblem.Subcode, capProblem.Detail)
	default:
		eff := EffectiveOutput(p.requested)
		minW := int64(-1)
		for _, m := range p.Capable {
			if w := pricing.WorstCaseMicros(m.Price, f.PromptTokensEst, eff); minW < 0 || w < minW {
				minW = w
			}
		}
		if !b.fits(minW) {
			p.Rejection = budgetRejection(minW, b.RemainingMicros)
		}
	}
	return p
}

// EffectiveTier 返回 auto 分支用于生成候选与账本准入的生效档位（能力下限，计划 2026-11-27-002 KTD1、KTD2）。
// 只有当 Capable 中没有档位不高于期望档位的模型时才触发：生效档位取 Capable 中的最低档位，并返回下限记录。
// 开关关闭、Prepare 已拒绝或未触发时，生效档位等于期望档位、记录为 nil。预算从不触发下限（KTD3）。
func (p *Prepared) EffectiveTier(desired models.Tier) (models.Tier, *Floor) {
	if !p.settings.CapabilityFloor || p.Rejection != nil || desired.Rank() < 0 || len(p.Capable) == 0 {
		return desired, nil
	}
	lowest := -1
	for _, m := range p.Capable {
		r := m.Tier.Rank()
		if r <= desired.Rank() {
			return desired, nil
		}
		if lowest < 0 || r < lowest {
			lowest = r
		}
	}
	fl := &Floor{FromTier: desired, ToTier: models.Tiers[lowest], Capabilities: []string{}}
	seen := map[string]bool{}
	for _, c := range p.capExcluded {
		if c.tier.Rank() <= desired.Rank() && !seen[c.reason] {
			seen[c.reason] = true
			fl.Capabilities = append(fl.Capabilities, c.reason)
		}
	}
	sort.Strings(fl.Capabilities)
	return fl.ToTier, fl
}

// Plan 按期望档位生成有序候选（auto 分支）：期望档位内最便宜者优先，其次依次为更低的档位（每档内最便宜者优先）；
// 比期望档位更贵的模型永不加入；budget_policy=reject 时只保留期望档位。
// 每个候选的 fallback 从其余候选中按候选顺序挑选成本不高于主模型者，最多 N 个；W 覆盖整条链（KTD5）。
func (p *Prepared) Plan(desired models.Tier, g Grant) ([]Candidate, []Exclusion) {
	if p.Rejection != nil || desired.Rank() < 0 {
		return nil, nil
	}
	eff := EffectiveOutput(p.requested)
	prompt := p.features.PromptTokensEst
	var ex []Exclusion
	var ordered []models.Model
	for rank := desired.Rank(); rank >= 0; rank-- {
		tier := models.Tiers[rank]
		var group []models.Model
		for _, m := range p.Capable {
			if m.Tier == tier {
				group = append(group, m)
			}
		}
		if g.BudgetPolicy == "reject" && tier != desired {
			for _, m := range group {
				ex = append(ex, Exclusion{Model: m.ID, Category: CategoryBudget, Subcode: SubPolicyRejected, Detail: "budget_policy=reject only tries the desired tier"})
			}
			continue
		}
		sort.SliceStable(group, func(i, j int) bool {
			ci, cj := singleCost(group[i], prompt, eff), singleCost(group[j], prompt, eff)
			if ci != cj {
				return ci < cj
			}
			return group[i].ID < group[j].ID
		})
		ordered = append(ordered, group...)
	}
	for _, m := range p.Capable {
		if m.Tier.Rank() > desired.Rank() {
			ex = append(ex, Exclusion{Model: m.ID, Category: CategoryCostCeil, Subcode: SubAboveDesired, Detail: "never upgrade above the desired tier"})
		}
	}
	cands := make([]Candidate, 0, len(ordered))
	for _, prim := range ordered {
		chain := []ChainAttempt{attemptOf(prim, eff)}
		primCost := singleCost(prim, prompt, eff)
		for _, other := range ordered {
			if len(chain)-1 >= p.settings.MaxFallbacks {
				break
			}
			if other.ID == prim.ID || singleCost(other, prompt, eff) > primCost {
				continue
			}
			chain = append(chain, attemptOf(other, eff))
		}
		cands = append(cands, Candidate{Model: prim.ID, Tier: prim.Tier, Chain: chain,
			ReserveMicros: pricing.ReserveMicros(prompt, Bounds(chain), p.settings.TailAllowanceTokens)})
	}
	return cands, ex
}

// PlanExplicit 处理显式模型请求：校验权限与能力，按该模型的 W 预检查预算，永不替换为其他模型，
// 默认不配 fallback（KTD7）。错误优先级：权限 → 能力 → 预算。
func PlanExplicit(all []models.Model, model string, g Grant, f Features, s Settings, b Budget) (*Candidate, *Rejection) {
	requested := f.RequestedOutput(s.DefaultMaxOutputTokens)
	var m models.Model
	found := false
	for _, x := range all {
		if x.ID == model {
			m, found = x, true
			break
		}
	}
	if !found || !toSet(g.Models)[model] {
		return nil, permissionRejection(fmt.Sprintf("model %q is not permitted for this key", model))
	}
	if sub, detail := capabilityProblem(m, f, requested); sub != "" {
		return nil, capabilityRejection(sub, detail)
	}
	chain := []ChainAttempt{attemptOf(m, EffectiveOutput(requested))}
	w := pricing.ReserveMicros(f.PromptTokensEst, Bounds(chain), s.TailAllowanceTokens)
	if !b.fits(w) {
		return nil, budgetRejection(w, b.RemainingMicros)
	}
	return &Candidate{Model: m.ID, Tier: m.Tier, Chain: chain, ReserveMicros: w}, nil
}

// Bounds 把链转换为计算 W 所需的 attempt 上界。
func Bounds(chain []ChainAttempt) []pricing.AttemptBound {
	out := make([]pricing.AttemptBound, len(chain))
	for i, a := range chain {
		out[i] = pricing.AttemptBound{Price: a.Price, MaxOutputTokens: a.MaxOutputTokens}
	}
	return out
}

func attemptOf(m models.Model, eff int64) ChainAttempt {
	return ChainAttempt{Model: m.ID, Tier: m.Tier, Price: m.Price, MaxOutputTokens: eff}
}

// singleCost 是该模型单个 attempt 的最坏成本，用于排序与“fallback 不贵于主模型”的比较。
func singleCost(m models.Model, prompt, eff int64) pricing.Pico {
	return m.Price.Cost(prompt, eff)
}

func toSet(ids []string) map[string]bool {
	s := make(map[string]bool, len(ids))
	for _, id := range ids {
		s[id] = true
	}
	return s
}
