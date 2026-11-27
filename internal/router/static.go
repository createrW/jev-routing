package router

import (
	"strings"

	"jevrouting/internal/models"
)

// decideStatic 用静态规则决定档位：规则按顺序匹配，一条规则中所有已设置的条件都满足才命中。
func (r *Router) decideStatic(d *Decision, sig Signals, source, reason string) {
	rule, tier := r.matchStatic(sig)
	if reason == "" {
		reason = "static_default"
		if rule != "" {
			reason = "static_rule=" + rule
		}
	}
	d.DesiredTier, d.Source, d.Reason, d.StaticRule = tier, source, reason, rule
}

func (r *Router) matchStatic(sig Signals) (string, models.Tier) {
	text := strings.ToLower(sig.LastUserMessage)
	for _, rule := range r.rules {
		if rule.HasTools != nil && *rule.HasTools != sig.HasTools {
			continue
		}
		if rule.MinPromptTokens > 0 && sig.PromptTokensEst < rule.MinPromptTokens {
			continue
		}
		if len(rule.KeywordsAny) > 0 {
			hit := false
			for _, kw := range rule.KeywordsAny {
				if strings.Contains(text, strings.ToLower(kw)) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		return rule.Name, models.Tier(rule.Tier)
	}
	return "", r.defaultTier
}
