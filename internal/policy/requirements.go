package policy

import (
	"fmt"

	"jevrouting/internal/models"
)

// MinOutputTokens 是 OpenAI 适配器强制的最小输出上限：小于它的 max_completion_tokens 会被抬到 16
// （U4 实测，上游 core/providers/openai/chat.go:66）。有效输出上限不低于它，W 才能覆盖实际可能的输出。
const MinOutputTokens = 16

// Features 是 Gate 从规范化请求中提取的、与路由有关的特征。
type Features struct {
	PromptTokensEst int64
	// ClientMaxOutput 是客户端 max_tokens 与 max_completion_tokens 中的较小者；未指定时为 0。
	ClientMaxOutput int64
	NeedsTools      bool
	NeedsVision     bool
	NeedsJSON       bool
	Stream          bool
}

// RequestedOutput 返回本请求要求的输出上限：min(客户端值, 策略默认值)，客户端未指定时取策略默认值。
func (f Features) RequestedOutput(policyDefault int64) int64 {
	if f.ClientMaxOutput > 0 && f.ClientMaxOutput < policyDefault {
		return f.ClientMaxOutput
	}
	return policyDefault
}

// EffectiveOutput 返回某个（已通过能力检查的）模型的有效输出上限：max(16, requested)。
func EffectiveOutput(requested int64) int64 {
	return max(int64(MinOutputTokens), requested)
}

// capabilityProblem 返回模型不满足请求能力的第一个原因（无问题时返回空子码）。
func capabilityProblem(m models.Model, f Features, requested int64) (sub, detail string) {
	switch {
	case requested > int64(m.MaxOutputTokens):
		return SubOutput, fmt.Sprintf("requested output %d exceeds model max output %d", requested, m.MaxOutputTokens)
	case f.PromptTokensEst+EffectiveOutput(requested) > int64(m.ContextWindow):
		return SubContext, fmt.Sprintf("prompt estimate %d + output %d exceeds context window %d", f.PromptTokensEst, EffectiveOutput(requested), m.ContextWindow)
	case f.NeedsTools && !m.Supports.Tools:
		return SubTools, "model does not support tools"
	case f.NeedsVision && !m.Supports.Vision:
		return SubVision, "model does not support image input"
	case f.NeedsJSON && !m.Supports.JSON:
		return SubJSON, "model does not support JSON response format"
	case f.Stream && !m.Supports.Stream:
		return SubStream, "model does not support streaming"
	}
	return "", ""
}
