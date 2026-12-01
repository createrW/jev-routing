// Package pricing 提供整数化的成本运算与 prompt token 估算（KTD5、KTD9）。
//
// 单价以整数 micro-USD / 百万 token 表示；token 数 × 单价的自然单位是 1e-12 美元（Pico）。
// 每个请求或 attempt 的成本先在 Pico 上精确累加，最后只取整一次：
// 预留与临时结算向上取整，实际费用四舍五入。
package pricing

import "sort"

// Pico 是 1e-12 美元。
type Pico int64

// PicoPerMicro 是 1 micro-USD 对应的 Pico 数。
const PicoPerMicro = 1_000_000

// Price 是一个模型的单价（整数 micro-USD / 百万 token）。
// Unpriced 为 true 表示自部署等场景尚未配置单价：不把未知成本填 0 冒充免费，账本记录 cost_micros=NULL。
type Price struct {
	InputMicroUSDPerMTok  int64 `json:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok int64 `json:"output_micro_usd_per_mtok"`
	Unpriced              bool  `json:"unpriced,omitempty"`
}

// Input 返回 tokens 个输入 token 的精确成本。
func (p Price) Input(tokens int64) Pico {
	if p.Unpriced {
		return 0
	}
	return Pico(tokens * p.InputMicroUSDPerMTok)
}

// Output 返回 tokens 个输出 token 的精确成本。
func (p Price) Output(tokens int64) Pico {
	if p.Unpriced {
		return 0
	}
	return Pico(tokens * p.OutputMicroUSDPerMTok)
}

// Cost 返回输入与输出 token 的精确成本之和。
func (p Price) Cost(inputTokens, outputTokens int64) Pico {
	return p.Input(inputTokens) + p.Output(outputTokens)
}

// CeilMicros 向上取整到 micro-USD。
func (c Pico) CeilMicros() int64 {
	if c > 0 {
		return int64((c + PicoPerMicro - 1) / PicoPerMicro)
	}
	return int64(c / PicoPerMicro) // Go 的整数除法向零截断，对负数即向上取整
}

// RoundMicros 四舍五入到 micro-USD（0.5 远离零）。
func (c Pico) RoundMicros() int64 {
	if c >= 0 {
		return int64((c + PicoPerMicro/2) / PicoPerMicro)
	}
	return -int64((-c + PicoPerMicro/2) / PicoPerMicro)
}

// WorstCaseMicros 返回单个 attempt 的最坏成本：prompt 估算 × 输入单价 + 输出上限 × 输出单价，向上取整。
func WorstCaseMicros(p Price, promptTokens, maxOutputTokens int64) int64 {
	return p.Cost(promptTokens, maxOutputTokens).CeilMicros()
}

// ActualMicros 返回按 provider 回报 usage 计算的实际费用，四舍五入。
func ActualMicros(p Price, promptTokens, completionTokens int64) int64 {
	return p.Cost(promptTokens, completionTokens).RoundMicros()
}

// AttemptBound 描述已批准链中的一个 attempt。
type AttemptBound struct {
	Price Price
	// MaxOutputTokens 是该模型的有效输出上限。
	MaxOutputTokens int64
}

// ReserveMicros 计算预留额 W(R)（KTD5）：
// 链中单个 attempt 的最大最坏成本，加上其余每个 attempt 的输入成本，
// 再加上每个非最后 attempt 的 min(tailAllowance, 该 attempt 输出上限) × 输出单价；
// 全部在 Pico 上累加后向上取整一次。空链返回 0。
func ReserveMicros(promptTokens int64, chain []AttemptBound, tailAllowance int64) int64 {
	if len(chain) == 0 {
		return 0
	}
	maxIdx := 0
	var maxWorst Pico
	for i, a := range chain {
		if w := a.Price.Cost(promptTokens, a.MaxOutputTokens); i == 0 || w > maxWorst {
			maxIdx, maxWorst = i, w
		}
	}
	total := maxWorst
	for i, a := range chain {
		if i != maxIdx {
			total += a.Price.Input(promptTokens)
		}
		if i < len(chain)-1 {
			total += a.Price.Output(min(tailAllowance, a.MaxOutputTokens))
		}
	}
	return total.CeilMicros()
}

// AllocateRounded 把多个精确成本的合计只取整一次（四舍五入），再按最大余数法分摊到各部分，
// 使各部分之和恰好等于取整后的合计（余数相同时序号小者优先）。用于一个请求内多个 attempt 的实际费用：
// 逐个取整再相加可能凭空多出或少掉 1 micro-USD，从而伪造 overrun 或漏记小额费用。
func AllocateRounded(parts []Pico) (total int64, alloc []int64) {
	var sum Pico
	for _, p := range parts {
		sum += p
	}
	total = sum.RoundMicros()
	alloc = make([]int64, len(parts))
	type rem struct {
		i int
		r Pico
	}
	rems := make([]rem, len(parts))
	var floorSum int64
	for i, p := range parts {
		alloc[i] = int64(p / PicoPerMicro)
		floorSum += alloc[i]
		rems[i] = rem{i, p % PicoPerMicro}
	}
	left := total - floorSum
	if left > 0 {
		sort.SliceStable(rems, func(a, b int) bool { return rems[a].r > rems[b].r })
		for k := 0; left > 0 && k < len(rems); k++ {
			alloc[rems[k].i]++
			left--
		}
	}
	return total, alloc
}
