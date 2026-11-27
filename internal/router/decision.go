package router

import (
	"time"

	"jevrouting/internal/jev"
	"jevrouting/internal/models"
)

// Strategy 是路由策略。
type Strategy string

// 策略取值。
const (
	StrategyJev         Strategy = "jev"
	StrategyStatic      Strategy = "static"
	StrategyFixedCheap  Strategy = "fixed_cheap"
	StrategyFixedStrong Strategy = "fixed_strong"
)

// 决策来源。
const (
	SourceJev            = "jev"
	SourceStatic         = "static"
	SourceStaticFallback = "static_fallback"
	SourceFixed          = "fixed"
)

// 回退原因码。
const (
	ReasonJevLowProbability   = "jev_low_probability"
	ReasonJevTimeout          = "jev_timeout"
	ReasonJevRateLimited      = "jev_rate_limited"
	ReasonJevOverloaded       = "jev_overloaded"
	ReasonJevInvalidResponse  = "jev_invalid_response"
	ReasonJevCircuitOpen      = "jev_circuit_open"
	ReasonJevSkippedSensitive = "jev_skipped_sensitive"
	ReasonJevDisabled         = "jev_disabled"
	ReasonJevError            = "jev_error"
)

// Signals 是静态规则使用的请求特征。
type Signals struct {
	PromptTokensEst int64
	HasTools        bool
	LastUserMessage string
}

// JevTrace 是写入请求追踪的 Jev 结果（不含任何用户内容）。
type JevTrace struct {
	Mode            string             `json:"mode"`
	Model           string             `json:"model,omitempty"`
	TaskType        string             `json:"task_type,omitempty"`
	TaskProbability float64            `json:"task_probability,omitempty"`
	TaskConfidence  float64            `json:"task_confidence,omitempty"`
	Probabilities   map[string]float64 `json:"probabilities,omitempty"`
	ComplexityScore float64            `json:"complexity_score,omitempty"`
	MappedTier      models.Tier        `json:"mapped_tier,omitempty"`
	Threshold       float64            `json:"threshold"`
	Usage           jev.Usage          `json:"usage"`
	Error           string             `json:"error,omitempty"`
	LatencyMs       int64              `json:"latency_ms"`
	// Note 说明分类概率的含义（R11）。
	Note string `json:"note"`
	// Calibration 说明映射表的校准状态。
	Calibration string `json:"calibration"`
}

// Decision 是一次路由决策。
type Decision struct {
	Strategy    Strategy    `json:"strategy"`
	DesiredTier models.Tier `json:"desired_tier"`
	Source      string      `json:"source"`
	Reason      string      `json:"reason"`
	// StaticRule 是命中的静态规则名（默认档位时为空）。
	StaticRule        string        `json:"static_rule,omitempty"`
	Jev               *JevTrace     `json:"jev,omitempty"`
	RoutingCostMicros int64         `json:"routing_cost_micros"`
	JevContentSent    bool          `json:"jev_content_sent"`
	JevCharsSent      int           `json:"jev_chars_sent"`
	Latency           time.Duration `json:"latency_ns"`
}
