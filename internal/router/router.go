// Package router 为 jev、static、fixed_cheap、fixed_strong 四种策略产出期望档位与原因（KTD8、U9）。
// 路由器只在 auto 分支、且可行性预检查通过后调用；显式模型请求不经过路由器。
package router

import (
	"context"
	"errors"
	"time"

	"jevrouting/internal/config"
	"jevrouting/internal/jev"
	"jevrouting/internal/models"
	"jevrouting/internal/pricing"
)

// Router 产出路由决策。它只决定期望档位；候选过滤、排序与预算由 policy 与账本负责，
// 因此任何回退路径都经过同一套约束（R12）。
type Router struct {
	classifier               jev.Classifier
	deadline                 time.Duration
	rules                    []config.StaticRule
	defaultTier              models.Tier
	taskTier                 map[string]models.Tier
	threshold                float64
	complexityStrong         float64
	disableComplexityUpgrade bool
	jevPrice                 pricing.Price
}

// New 创建 Router；classifier 为 nil 表示 jev.mode=off（jev 策略一律回退到静态规则）。
func New(classifier jev.Classifier, rcfg config.Router, jcfg config.Jev) *Router {
	tt := make(map[string]models.Tier, len(jcfg.TaskTierMap))
	for k, v := range jcfg.TaskTierMap {
		tt[k] = models.Tier(v)
	}
	return &Router{
		classifier:               classifier,
		deadline:                 jcfg.Deadline.D(),
		rules:                    rcfg.StaticRules,
		defaultTier:              models.Tier(rcfg.StaticDefaultTier),
		taskTier:                 tt,
		threshold:                jcfg.ProbabilityThreshold,
		complexityStrong:         float64(jcfg.ComplexityStrongThreshold),
		disableComplexityUpgrade: jcfg.DisableComplexityUpgrade,
		jevPrice:                 pricing.Price{InputMicroUSDPerMTok: jcfg.InputMicroUSDPerMTok},
	}
}

// Decide 为一次请求产出决策。
func (r *Router) Decide(ctx context.Context, s Strategy, sig Signals, in jev.Input) Decision {
	start := time.Now()
	d := Decision{Strategy: s}
	switch s {
	case StrategyFixedCheap:
		d.DesiredTier, d.Source, d.Reason = models.TierCheap, SourceFixed, string(StrategyFixedCheap)
	case StrategyFixedStrong:
		d.DesiredTier, d.Source, d.Reason = models.TierStrong, SourceFixed, string(StrategyFixedStrong)
	case StrategyJev:
		r.decideJev(ctx, &d, sig, in)
	default:
		r.decideStatic(&d, sig, SourceStatic, "")
	}
	d.Latency = time.Since(start)
	return d
}

func (r *Router) decideJev(ctx context.Context, d *Decision, sig Signals, in jev.Input) {
	trace := &JevTrace{Threshold: r.threshold, Note: NoteProbability, Calibration: NoteCalibration}
	d.Jev = trace
	if r.classifier == nil {
		trace.Mode, trace.Error = "off", string(jev.KindDisabled)
		r.decideStatic(d, sig, SourceStaticFallback, ReasonJevDisabled)
		return
	}
	if r.deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.deadline)
		defer cancel()
	}
	start := time.Now()
	res, err := r.classifier.Classify(ctx, in)
	elapsedMs := time.Since(start).Milliseconds()
	if res != nil && res.Latency.Milliseconds() > elapsedMs {
		// 离线重放已录制的真实 Jev 响应时，沿用录制时记录的真实网络耗时。
		elapsedMs = res.Latency.Milliseconds()
	}
	trace.LatencyMs = elapsedMs
	if err != nil {
		trace.Error = string(jev.KindOf(err))
		if trace.Error == "" {
			trace.Error = "error"
		}
		// 请求已发出后才失败时，内容已外发，追踪仍须如实记录。
		var je *jev.Error
		if errors.As(err, &je) && je.ContentSent {
			d.JevContentSent, d.JevCharsSent = true, je.CharsSent
		}
		r.decideStatic(d, sig, SourceStaticFallback, reasonFor(err))
		return
	}
	trace.Mode, trace.Model, trace.Usage = res.Mode, res.Model, res.Usage
	trace.TaskType, trace.TaskProbability, trace.TaskConfidence = res.TaskType.Choice, res.TaskType.Probability(), res.TaskType.Confidence
	trace.Probabilities, trace.ComplexityScore = res.TaskType.Probabilities, res.Complexity.Score
	if res.ContentSent {
		d.JevContentSent, d.JevCharsSent = true, res.CharsSent
		// Jev 调用费用记入 routing_cost（平台开销，不扣 grant 预算）。
		d.RoutingCostMicros = pricing.WorstCaseMicros(r.jevPrice, res.Usage.InputTokens, 0)
	}
	// 门槛只作用在所选项的概率上，不作用在 confidence 上（KTD8）。
	if res.TaskType.Probability() < r.threshold {
		r.decideStatic(d, sig, SourceStaticFallback, ReasonJevLowProbability)
		return
	}
	tier, ok := r.taskTier[res.TaskType.Choice]
	if !ok {
		r.decideStatic(d, sig, SourceStaticFallback, ReasonJevInvalidResponse)
		return
	}
	reason := "jev_task_type=" + res.TaskType.Choice
	if !r.disableComplexityUpgrade && res.Complexity.Score >= r.complexityStrong && tier != models.TierStrong {
		tier, reason = models.TierStrong, reason+",complexity_upgrade"
	}
	trace.MappedTier = tier
	d.DesiredTier, d.Source, d.Reason = tier, SourceJev, reason
}
