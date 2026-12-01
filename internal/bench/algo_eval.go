package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"jevrouting/internal/config"
	"jevrouting/internal/eval"
	"jevrouting/internal/jev"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/pricing"
	"jevrouting/internal/router"
)

const (
	AlgoEvaluatorVersion = "jevbench-algo-v1.0"
	ModelPriceVersion    = "2026-12-01-v1"
)

// OrderedTaskTypes 固定 6×6 混淆矩阵的行/列顺序。
var OrderedTaskTypes = []string{
	"chitchat",
	"simple_qa",
	"rewrite_summarize",
	"extraction",
	"coding",
	"complex_reasoning",
}

// ModelProfileMeta 描述模型能力与单价（允许未知定价）。
type ModelProfileMeta struct {
	Tier                  string          `json:"tier"`
	PricingKnown          bool            `json:"pricing_known"`
	InputMicroUSDPerMTok  *int64          `json:"input_micro_usd_per_mtok"`
	OutputMicroUSDPerMTok *int64          `json:"output_micro_usd_per_mtok"`
	Supports              map[string]bool `json:"supports"`
	BaseLatencyMS         int64           `json:"base_latency_ms"`
}

// ItemSimOutcome 描述某模型在特定题目上的客观回答、token 用量与延迟。
type ItemSimOutcome struct {
	Response         string `json:"response"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	LatencyMS        int64  `json:"latency_ms"`
}

// ModelEvalProfiles 加载自 eval/datasets/model_eval_profiles.json。
type ModelEvalProfiles struct {
	Version  string                               `json:"version"`
	Models   map[string]ModelProfileMeta          `json:"models"`
	Business map[string]map[string]ItemSimOutcome `json:"business"`
	IFEval   map[string]map[string]ItemSimOutcome `json:"ifeval"`
}

// AlgoConfig 配置四层算法评测与最小消融。
type AlgoConfig struct {
	BusinessPath   string
	IFEvalPath     string
	ProfilesPath   string
	Split          string // "all" | "dev" | "test"
	Seed           int64
	ClassifierMode string         // "mock" | "real-replay" | "real-live"
	Classifier     jev.Classifier // 可选，默认使用 jev.MockClassifier
}

// LayerAClassification 是 A 层：分类与复杂度预测指标。
type LayerAClassification struct {
	EvaluatedItems      int                `json:"evaluated_items"`
	SingleLabelAccuracy float64            `json:"single_label_accuracy"`
	MacroF1             float64            `json:"macro_f1"`
	PerClassRecall      map[string]float64 `json:"per_class_recall"`
	ClassesOrder        []string           `json:"classes_order"`
	ConfusionMatrix     [][]int            `json:"confusion_matrix"`
	AmbiguousTotal      int                `json:"ambiguous_total"`
	AmbiguousHitRate    float64            `json:"ambiguous_hit_rate"`
	InclusiveAccuracy   float64            `json:"inclusive_accuracy"`
	ComplexityMAE       *float64           `json:"complexity_mae,omitempty"`
}

// LayerBEngineering 是 B 层：工程策略与约束断言通过率。
type LayerBEngineering struct {
	TotalItems       int     `json:"total_items"`
	AssertionPassed  int     `json:"assertion_passed"`
	AssertionRate    float64 `json:"assertion_pass_rate"`
	CapabilityFloors int     `json:"capability_floors"`
}

// LayerCQuality 是 C 层：纯函数 + Go 原生 IFEval 答案质量指标。
type LayerCQuality struct {
	EMTotal            int     `json:"em_total"`
	EMPassed           int     `json:"em_passed"`
	EMPassRate         float64 `json:"em_pass_rate"`
	JSONTotal          int     `json:"json_total"`
	JSONPassed         int     `json:"json_passed"`
	JSONPassRate       float64 `json:"json_pass_rate"`
	IFEvalTotal        int     `json:"ifeval_total"`
	IFEvalPassed       int     `json:"ifeval_passed"`
	IFEvalPassRate     float64 `json:"ifeval_pass_rate"`
	OverallTotal       int     `json:"overall_total"`
	OverallCorrect     int     `json:"overall_correct"`
	OverallCorrectRate float64 `json:"overall_correct_rate"`
}

// LayerDRouting 是 D 层：端到端路由效果与成本指标（未知定价绝不假定为 $0）。
type LayerDRouting struct {
	TaskCorrectRate   float64            `json:"task_correct_rate"`
	PricingKnown      bool               `json:"pricing_known"`
	TotalCostMicros   *int64             `json:"total_cost_micros,omitempty"`
	TotalCostUSD      *float64           `json:"total_cost_usd,omitempty"`
	RoutingCostMicros int64              `json:"routing_cost_micros"`
	RetryCostMicros   int64              `json:"retry_cost_micros"`
	CostPerCorrectUSD *float64           `json:"cost_per_correct_usd,omitempty"`
	LatencyP50MS      float64            `json:"latency_p50_ms"`
	LatencyP95MS      float64            `json:"latency_p95_ms"`
	LatencyMeanMS     float64            `json:"latency_mean_ms"`
	ModelCounts       map[string]int     `json:"model_counts"`
	ModelShare        map[string]float64 `json:"model_share"`
}

// BaselineEvalSummary 汇总一个基线在给定数据集视角下的四层评测结果。
type BaselineEvalSummary struct {
	Baseline        string                `json:"baseline"`
	TotalItems      int                   `json:"total_items"`
	SupportedItems  int                   `json:"supported_items"`
	UnservableItems int                   `json:"unservable_items"`
	CoverageRate    float64               `json:"capability_coverage_rate"`
	UnservableRate  float64               `json:"unservable_rate"`
	LayerA          *LayerAClassification `json:"layer_a_classification,omitempty"`
	LayerB          LayerBEngineering     `json:"layer_b_engineering"`
	LayerC          LayerCQuality         `json:"layer_c_quality"`
	LayerD          LayerDRouting         `json:"layer_d_routing"`
}

// AblationComparison 记录一项单因素最小消融对比。
type AblationComparison struct {
	Name               string              `json:"name"`
	FactorChanged      string              `json:"factor_changed"`
	Reference          string              `json:"reference_variant"`
	Variant            string              `json:"variant"`
	ReferenceMetrics   BaselineEvalSummary `json:"reference_metrics"`
	VariantMetrics     BaselineEvalSummary `json:"variant_metrics"`
	TaskCorrectDelta   float64             `json:"task_correct_rate_delta"`
	CostMicrosDelta    int64               `json:"total_cost_micros_delta"`
	StrongShareDelta   float64             `json:"strong_share_delta"`
	LatencyP50DeltaMS  float64             `json:"latency_p50_delta_ms"`
	ClassificationNote string              `json:"note"`
}

// AlgoMeta 记录可复现元数据。
type AlgoMeta struct {
	GitSHA             string `json:"git_sha"`
	EvaluatorVersion   string `json:"evaluator_version"`
	ClassifierMode     string `json:"classifier_mode"`
	ModelPriceVersion  string `json:"model_and_price_version"`
	ProfilesVersion    string `json:"profiles_version"`
	BusinessSHA256     string `json:"business_dataset_sha256"`
	IFEvalSHA256       string `json:"ifeval_dataset_sha256"`
	ProfilesSHA256     string `json:"profiles_sha256"`
	Split              string `json:"split"`
	Seed               int64  `json:"seed"`
	CommonSubsetCount  int    `json:"common_supported_subset_count"`
	FullDatasetCount   int    `json:"full_dataset_count"`
	CommonSubsetFilter string `json:"common_subset_filter"`
}

// AlgoReport 是四层算法评测与三项最小消融的完整报告。
type AlgoReport struct {
	GeneratedAt     time.Time             `json:"generated_at"`
	Meta            AlgoMeta              `json:"meta"`
	CommonBaselines []BaselineEvalSummary `json:"common_supported_baselines"`
	FullBaselines   []BaselineEvalSummary `json:"full_dataset_baselines"`
	Ablations       []AblationComparison  `json:"ablations"`
	Limitations     []string              `json:"limitations"`
}

// FiveBaselines 固定五基线顺序。
var FiveBaselines = []string{"fixed_self_hosted", "fixed_sonnet", "fixed_opus", "static", "jev"}

// RunAlgoEval 运行四层算法评测、五基线对比与三项单因素消融。
func RunAlgoEval(ctx context.Context, cfg AlgoConfig) (*AlgoReport, error) {
	if cfg.Split == "" {
		cfg.Split = "all"
	}
	if cfg.Seed == 0 {
		cfg.Seed = 42
	}
	bf, err := os.Open(cfg.BusinessPath)
	if err != nil {
		return nil, fmt.Errorf("open business dataset: %w", err)
	}
	bizAll, err := eval.LoadBusinessDataset(bf)
	bf.Close()
	if err != nil {
		return nil, err
	}

	iff, err := os.Open(cfg.IFEvalPath)
	if err != nil {
		return nil, fmt.Errorf("open ifeval dataset: %w", err)
	}
	ifeAll, err := eval.LoadIFEvalDataset(iff)
	iff.Close()
	if err != nil {
		return nil, err
	}

	profBytes, err := os.ReadFile(cfg.ProfilesPath)
	if err != nil {
		return nil, fmt.Errorf("read model_eval_profiles: %w", err)
	}
	var profiles ModelEvalProfiles
	if err := json.Unmarshal(profBytes, &profiles); err != nil {
		return nil, fmt.Errorf("decode model_eval_profiles: %w", err)
	}

	bizSHA, _ := eval.FileSHA256(cfg.BusinessPath)
	ifeSHA, _ := eval.FileSHA256(cfg.IFEvalPath)
	profSHA, _ := eval.FileSHA256(cfg.ProfilesPath)

	bizItems := filterBizSplit(bizAll, cfg.Split)
	ifeItems := filterIFSplit(ifeAll, cfg.Split)
	if len(bizItems) == 0 && len(ifeItems) == 0 {
		return nil, fmt.Errorf("no items matched split %q", cfg.Split)
	}

	// 公共支持子集：排除任何单基线不支持能力的样本（如 fixed_self_hosted 不支持 needs_tools=true）。
	var bizCommon []eval.BusinessItem
	for _, it := range bizItems {
		if !it.NeedsTools {
			bizCommon = append(bizCommon, it)
		}
	}
	var ifeCommon []eval.IFEvalItem
	for _, it := range ifeItems {
		if !it.NeedsTools {
			ifeCommon = append(ifeCommon, it)
		}
	}

	cls := cfg.Classifier
	clsMode := strings.TrimSpace(cfg.ClassifierMode)
	if clsMode == "" {
		if cls != nil {
			clsMode = "custom"
		} else {
			clsMode = "mock"
		}
	}
	if cls == nil {
		cls = jev.NewMock(config.Defaults().Jev.MaxStateChars)
	}

	jcfgFull := defaultBenchConfig("").Jev
	jcfgFull.ProbabilityThreshold = 0.6
	jcfgFull.ComplexityStrongThreshold = 3
	jcfgFull.DisableComplexityUpgrade = false

	clsLimitation := "当使用内置 jev.MockClassifier 时，分类行为反映关键词启发式与可复现回退逻辑；接入真实 JEV_TYPESAFE_API_KEY 后可无缝替换为 jev.HTTPClassifier 复跑同一管线。"
	if clsMode != "mock" {
		clsLimitation = fmt.Sprintf("本次评测的 A/B/D 层路由决策使用真实 TypeSafe Jev（模式=%s）的线上分类结果；C/D 层各候选大模型的生成内容与客观得分仍取自固定快照 model_eval_profiles.json，以保证低成本可复现。", clsMode)
	}

	rep := &AlgoReport{
		GeneratedAt: time.Now().UTC(),
		Meta: AlgoMeta{
			GitSHA:             currentGitSHA(),
			EvaluatorVersion:   AlgoEvaluatorVersion,
			ClassifierMode:     clsMode,
			ModelPriceVersion:  ModelPriceVersion,
			ProfilesVersion:    profiles.Version,
			BusinessSHA256:     bizSHA,
			IFEvalSHA256:       ifeSHA,
			ProfilesSHA256:     profSHA,
			Split:              cfg.Split,
			Seed:               cfg.Seed,
			CommonSubsetCount:  len(bizCommon) + len(ifeCommon),
			FullDatasetCount:   len(bizItems) + len(ifeItems),
			CommonSubsetFilter: "exclude needs_tools=true (unsupported by fixed_self_hosted baseline)",
		},
		Limitations: []string{
			"离线算法评测通过 model_eval_profiles.json 中的客观候选应答，由本仓库隔离纯函数校验器与 Go 原生 IFEval 校验器（internal/eval/ifeval.go）直接判分，绝不用 Jev 自己的输出给 Jev 打分。",
			clsLimitation,
			"fixed_self_hosted 基线单价显式标注为 unknown（未假定为 $0），以避免自部署基础设施与折旧成本被低估。",
		},
	}

	for _, b := range FiveBaselines {
		rep.CommonBaselines = append(rep.CommonBaselines, evaluateVariant(ctx, b, bizCommon, ifeCommon, &profiles, cls, jcfgFull))
		rep.FullBaselines = append(rep.FullBaselines, evaluateVariant(ctx, b, bizItems, ifeItems, &profiles, cls, jcfgFull))
	}

	// 三项严格单因素最小消融（均在公共支持子集上执行，保证公平对照）。
	jevRef := rep.CommonBaselines[4] // "jev"
	staticVar := rep.CommonBaselines[3]

	jcfgNoCx := jcfgFull
	jcfgNoCx.DisableComplexityUpgrade = true
	noCxVar := evaluateVariant(ctx, "jev_no_complexity_upgrade", bizCommon, ifeCommon, &profiles, cls, jcfgNoCx)

	jcfgZeroThresh := jcfgFull
	jcfgZeroThresh.ProbabilityThreshold = 0
	zeroThreshVar := evaluateVariant(ctx, "jev_prob_threshold_0", bizCommon, ifeCommon, &profiles, cls, jcfgZeroThresh)

	rep.Ablations = []AblationComparison{
		buildAblation("Ablation 1: Full Jev vs Static", "路由决策器（Jev 分类器 vs 静态规则）", jevRef, staticVar, "对比完整 Jev 策略与 Static 静态规则在同构模型池下的分类与路由收益。"),
		buildAblation("Ablation 2: Disable Complexity Upgrade", "disable_complexity_upgrade (false -> true)", jevRef, noCxVar, "仅关闭 complexity>=3 自动升档 strong，其余阈值与映射严格保持不变。"),
		buildAblation("Ablation 3: Disable Low-Probability Fallback", "probability_threshold (0.6 -> 0)", jevRef, zeroThreshVar, "仅将低概率回退静态规则门槛从 0.6 降为 0，其余参数严格保持不变。"),
	}

	return rep, nil
}

func buildAblation(name, factor string, ref, variant BaselineEvalSummary, note string) AblationComparison {
	var refCost, varCost int64
	if ref.LayerD.TotalCostMicros != nil {
		refCost = *ref.LayerD.TotalCostMicros
	}
	if variant.LayerD.TotalCostMicros != nil {
		varCost = *variant.LayerD.TotalCostMicros
	}
	return AblationComparison{
		Name:               name,
		FactorChanged:      factor,
		Reference:          ref.Baseline,
		Variant:            variant.Baseline,
		ReferenceMetrics:   ref,
		VariantMetrics:     variant,
		TaskCorrectDelta:   round4(variant.LayerD.TaskCorrectRate - ref.LayerD.TaskCorrectRate),
		CostMicrosDelta:    varCost - refCost,
		StrongShareDelta:   round4(variant.LayerD.ModelShare["anthropic/claude-opus-4-6"] - ref.LayerD.ModelShare["anthropic/claude-opus-4-6"]),
		LatencyP50DeltaMS:  round3(variant.LayerD.LatencyP50MS - ref.LayerD.LatencyP50MS),
		ClassificationNote: note,
	}
}

func evaluateVariant(ctx context.Context, variant string, biz []eval.BusinessItem, ife []eval.IFEvalItem,
	profiles *ModelEvalProfiles, cls jev.Classifier, jcfg config.Jev) BaselineEvalSummary {
	rcfg := defaultBenchConfig("").Router
	rt := router.New(cls, rcfg, jcfg)

	tierToModel := map[models.Tier]string{
		models.TierCheap:  "openai/gpt-4o-mini",
		models.TierStd:    "anthropic/claude-sonnet-4-6",
		models.TierStrong: "anthropic/claude-opus-4-6",
	}
	poolModels := buildPolicyModels(profiles)
	polSettings := policy.Settings{MaxFallbacks: 2, DefaultMaxOutputTokens: 1024, TailAllowanceTokens: 512, CapabilityFloor: true}
	unlimitedBudget := policy.Budget{Unlimited: true}

	totalItems := len(biz) + len(ife)
	supported, unservable := 0, 0
	engPassed, capFloors := 0, 0

	// Layer A stats (business + ifeval)
	classIndex := map[string]int{}
	for i, c := range OrderedTaskTypes {
		classIndex[c] = i
	}
	cm := make([][]int, len(OrderedTaskTypes))
	for i := range cm {
		cm[i] = make([]int, len(OrderedTaskTypes))
	}
	singleAccOK, inclusiveAccOK, ambigTotal, ambigOK := 0, 0, 0, 0
	cxTotal := 0
	cxAbsErrSum := 0.0

	// Layer C stats
	var emTotal, emOK, jsonTotal, jsonOK, ifeTotal, ifeOK, overallOK int

	// Layer D stats
	pricingKnown := variant != "fixed_self_hosted"
	var totalCostMicros, routingCostMicros, retryCostMicros int64
	var latencies []float64
	modelCounts := map[string]int{}

	evalOne := func(id, prompt, goldTask string, acceptable []string, goldCx float64, needsTools, needsJSON bool, isIFEval bool, bizIt *eval.BusinessItem, ifeIt *eval.IFEvalItem) {
		var chosenModel string
		var predTask string
		var predCx *float64
		var jCost int64
		var jLatency int64
		var usedCapFloor bool
		var isSupported = true
		var engOK = true

		switch variant {
		case "fixed_self_hosted":
			chosenModel = "self-hosted/local-8b"
			predTask = "simple_qa"
			if needsTools {
				isSupported = false
			}
		case "fixed_sonnet":
			chosenModel = "anthropic/claude-sonnet-4-6"
			predTask = "extraction"
		case "fixed_opus":
			chosenModel = "anthropic/claude-opus-4-6"
			predTask = "complex_reasoning"
		case "static":
			sig := router.Signals{PromptTokensEst: int64(len(prompt)/4 + 12), HasTools: needsTools, LastUserMessage: prompt}
			dec := rt.Decide(ctx, router.StrategyStatic, sig, jev.Input{LastUserMessage: prompt})
			chosenModel, usedCapFloor, engOK = resolveFromTier(poolModels, dec.DesiredTier, needsTools, needsJSON, polSettings, unlimitedBudget, tierToModel)
			predTask = mapTierToApproxTask(dec.DesiredTier)
		default: // "jev" 及消融变体
			sig := router.Signals{PromptTokensEst: int64(len(prompt)/4 + 12), HasTools: needsTools, LastUserMessage: prompt}
			dec := rt.Decide(ctx, router.StrategyJev, sig, jev.Input{LastUserMessage: prompt})
			if dec.Jev != nil {
				if dec.Jev.TaskType != "" {
					predTask = dec.Jev.TaskType
				} else {
					predTask = mapTierToApproxTask(dec.DesiredTier)
				}
				cx := dec.Jev.ComplexityScore
				predCx = &cx
				jLatency = dec.Jev.LatencyMs
				// 按 Jev $0.042/MTok 输入计费（含真实调用或等价离线 token 估算，输出免费）。
				inToks := dec.Jev.Usage.InputTokens
				if inToks == 0 {
					inToks = int64(len(prompt)/4 + 12)
				}
				jCost = pricing.WorstCaseMicros(pricing.Price{InputMicroUSDPerMTok: jcfg.InputMicroUSDPerMTok}, inToks, 0)
			}
			chosenModel, usedCapFloor, engOK = resolveFromTier(poolModels, dec.DesiredTier, needsTools, needsJSON, polSettings, unlimitedBudget, tierToModel)
		}

		routingCostMicros += jCost
		if usedCapFloor {
			capFloors++
		}
		if engOK && isSupported {
			engPassed++
		}

		// Layer A 记录
		if gIdx, ok := classIndex[goldTask]; ok {
			if pIdx, pok := classIndex[predTask]; pok {
				cm[gIdx][pIdx]++
			}
			if predTask == goldTask {
				singleAccOK++
				inclusiveAccOK++
			} else if containsStr(acceptable, predTask) {
				inclusiveAccOK++
			}
			if len(acceptable) > 0 {
				ambigTotal++
				if predTask == goldTask || containsStr(acceptable, predTask) {
					ambigOK++
				}
			}
			if predCx != nil {
				cxTotal++
				cxAbsErrSum += math.Abs(*predCx - goldCx)
			}
		}

		if !isSupported {
			unservable++
			// 不可服务的样本计为答题失败、且没有模型响应延迟；若有 Jev 分类成本则仍计入总开销。
			if pricingKnown {
				totalCostMicros += jCost
			}
			if isIFEval {
				ifeTotal++
			} else if bizIt.NeedsJSON {
				jsonTotal++
			} else {
				emTotal++
			}
			return
		}
		supported++
		modelCounts[chosenModel]++

		var sim ItemSimOutcome
		if isIFEval {
			sim = profiles.IFEval[chosenModel][id]
			ifeTotal++
			chk := eval.CheckIFEval(*ifeIt, sim.Response)
			if chk.StrictPassed {
				ifeOK++
				overallOK++
			}
		} else {
			sim = profiles.Business[chosenModel][id]
			chk := eval.VerifyBusinessAnswer(*bizIt, sim.Response)
			if bizIt.NeedsJSON {
				jsonTotal++
				if chk.JSONPassed && chk.Passed {
					jsonOK++
				}
			} else {
				emTotal++
				if chk.EMPassed && chk.Passed {
					emOK++
				}
			}
			if chk.Passed {
				overallOK++
			}
		}

		lat := float64(sim.LatencyMS + jLatency)
		latencies = append(latencies, lat)
		if pricingKnown {
			meta := profiles.Models[chosenModel]
			var inP, outP int64
			if meta.InputMicroUSDPerMTok != nil {
				inP = *meta.InputMicroUSDPerMTok
			}
			if meta.OutputMicroUSDPerMTok != nil {
				outP = *meta.OutputMicroUSDPerMTok
			}
			reqCost := pricing.WorstCaseMicros(pricing.Price{InputMicroUSDPerMTok: inP, OutputMicroUSDPerMTok: outP}, sim.PromptTokens, sim.CompletionTokens)
			totalCostMicros += reqCost + jCost
		}
	}

	for i := range biz {
		it := biz[i]
		evalOne(it.ID, it.Prompt, it.TaskType, it.AcceptableLabels, it.ComplexityGold, it.NeedsTools, it.NeedsJSON, false, &it, nil)
	}
	for i := range ife {
		it := ife[i]
		evalOne(it.ID, it.Prompt, it.TaskType, nil, float64(it.ComplexityGold), it.NeedsTools, it.NeedsJSON, true, nil, &it)
	}

	// 计算 Layer A 召回与 Macro-F1
	perClassRecall := make(map[string]float64, len(OrderedTaskTypes))
	f1Sum := 0.0
	f1Classes := 0
	for i, clsName := range OrderedTaskTypes {
		rowSum, colSum := 0, 0
		for j := range OrderedTaskTypes {
			rowSum += cm[i][j]
			colSum += cm[j][i]
		}
		tp := cm[i][i]
		if rowSum > 0 {
			perClassRecall[clsName] = round4(float64(tp) / float64(rowSum))
			prec := 0.0
			if colSum > 0 {
				prec = float64(tp) / float64(colSum)
			}
			rec := float64(tp) / float64(rowSum)
			if prec+rec > 0 {
				f1Sum += 2 * prec * rec / (prec + rec)
			}
			f1Classes++
		} else {
			perClassRecall[clsName] = 0
		}
	}
	var cxMAE *float64
	if cxTotal > 0 {
		v := round4(cxAbsErrSum / float64(cxTotal))
		cxMAE = &v
	}

	layerA := &LayerAClassification{
		EvaluatedItems:      totalItems,
		SingleLabelAccuracy: safeDiv(singleAccOK, totalItems),
		MacroF1:             safeDivFloat(f1Sum, float64(f1Classes)),
		PerClassRecall:      perClassRecall,
		ClassesOrder:        OrderedTaskTypes,
		ConfusionMatrix:     cm,
		AmbiguousTotal:      ambigTotal,
		AmbiguousHitRate:    safeDiv(ambigOK, ambigTotal),
		InclusiveAccuracy:   safeDiv(inclusiveAccOK, totalItems),
		ComplexityMAE:       cxMAE,
	}

	latSum := summarizeLatencies(latencies)
	modelShare := map[string]float64{}
	for m, cnt := range modelCounts {
		modelShare[m] = safeDiv(cnt, max(1, supported))
	}

	var totalCostPtr *int64
	var totalUSDPtr, costPerCorrectPtr *float64
	if pricingKnown {
		tc := totalCostMicros
		totalCostPtr = &tc
		usd := round6(float64(tc) / 1_000_000.0)
		totalUSDPtr = &usd
		if overallOK > 0 {
			cpc := round6(usd / float64(overallOK))
			costPerCorrectPtr = &cpc
		}
	}

	return BaselineEvalSummary{
		Baseline:        variant,
		TotalItems:      totalItems,
		SupportedItems:  supported,
		UnservableItems: unservable,
		CoverageRate:    safeDiv(supported, totalItems),
		UnservableRate:  safeDiv(unservable, totalItems),
		LayerA:          layerA,
		LayerB: LayerBEngineering{
			TotalItems:       totalItems,
			AssertionPassed:  engPassed,
			AssertionRate:    safeDiv(engPassed, totalItems),
			CapabilityFloors: capFloors,
		},
		LayerC: LayerCQuality{
			EMTotal:            emTotal,
			EMPassed:           emOK,
			EMPassRate:         safeDiv(emOK, emTotal),
			JSONTotal:          jsonTotal,
			JSONPassed:         jsonOK,
			JSONPassRate:       safeDiv(jsonOK, jsonTotal),
			IFEvalTotal:        ifeTotal,
			IFEvalPassed:       ifeOK,
			IFEvalPassRate:     safeDiv(ifeOK, ifeTotal),
			OverallTotal:       totalItems,
			OverallCorrect:     overallOK,
			OverallCorrectRate: safeDiv(overallOK, totalItems),
		},
		LayerD: LayerDRouting{
			TaskCorrectRate:   safeDiv(overallOK, totalItems),
			PricingKnown:      pricingKnown,
			TotalCostMicros:   totalCostPtr,
			TotalCostUSD:      totalUSDPtr,
			RoutingCostMicros: routingCostMicros,
			RetryCostMicros:   retryCostMicros,
			CostPerCorrectUSD: costPerCorrectPtr,
			LatencyP50MS:      latSum.P50MS,
			LatencyP95MS:      latSum.P95MS,
			LatencyMeanMS:     latSum.MeanMS,
			ModelCounts:       modelCounts,
			ModelShare:        modelShare,
		},
	}
}

func resolveFromTier(all []models.Model, desired models.Tier, needsTools, needsJSON bool, s policy.Settings, b policy.Budget, tierToModel map[models.Tier]string) (string, bool, bool) {
	var modelIDs []string
	for _, m := range all {
		modelIDs = append(modelIDs, m.ID)
	}
	gp := policy.Grant{Models: modelIDs, BudgetPolicy: "downgrade"}
	f := policy.Features{PromptTokensEst: 64, NeedsTools: needsTools, NeedsJSON: needsJSON, Stream: false}
	prep := policy.Prepare(all, gp, f, s, b)
	if prep.Rejection != nil {
		return tierToModel[desired], false, false
	}
	effTier, fl := prep.EffectiveTier(desired)
	cands, _ := prep.Plan(effTier, gp)
	if len(cands) == 0 {
		return tierToModel[desired], fl != nil, false
	}
	return cands[0].Model, fl != nil, true
}

func buildPolicyModels(profiles *ModelEvalProfiles) []models.Model {
	var out []models.Model
	for id, meta := range profiles.Models {
		if id == "self-hosted/local-8b" {
			// 自部署模型单价未知，不进入按商业单价排序的统一路由器候选池，仅由 fixed_self_hosted 基线使用。
			continue
		}
		var inP, outP int64
		if meta.InputMicroUSDPerMTok != nil {
			inP = *meta.InputMicroUSDPerMTok
		}
		if meta.OutputMicroUSDPerMTok != nil {
			outP = *meta.OutputMicroUSDPerMTok
		}
		prov, name, _ := strings.Cut(id, "/")
		out = append(out, models.Model{
			ID:              id,
			Provider:        prov,
			Name:            name,
			Tier:            models.Tier(meta.Tier),
			Price:           pricing.Price{InputMicroUSDPerMTok: inP, OutputMicroUSDPerMTok: outP},
			ContextWindow:   200000,
			MaxOutputTokens: 16384,
			Supports: models.Supports{
				Stream: meta.Supports["stream"],
				Tools:  meta.Supports["tools"],
				Vision: meta.Supports["vision"],
				JSON:   meta.Supports["json"],
			},
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func filterBizSplit(items []eval.BusinessItem, split string) []eval.BusinessItem {
	if split == "" || split == "all" {
		return items
	}
	var out []eval.BusinessItem
	for _, it := range items {
		if it.Split == split {
			out = append(out, it)
		}
	}
	return out
}

func filterIFSplit(items []eval.IFEvalItem, split string) []eval.IFEvalItem {
	if split == "" || split == "all" {
		return items
	}
	var out []eval.IFEvalItem
	for _, it := range items {
		if it.Split == split {
			out = append(out, it)
		}
	}
	return out
}

func mapTierToApproxTask(t models.Tier) string {
	switch t {
	case models.TierCheap:
		return "simple_qa"
	case models.TierStd:
		return "coding"
	case models.TierStrong:
		return "complex_reasoning"
	default:
		return "simple_qa"
	}
}

func containsStr(arr []string, target string) bool {
	for _, s := range arr {
		if s == target {
			return true
		}
	}
	return false
}

func safeDiv(n, d int) float64 {
	if d <= 0 {
		return 0
	}
	return round4(float64(n) / float64(d))
}

func safeDivFloat(n, d float64) float64 {
	if d <= 0 {
		return 0
	}
	return round4(n / d)
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
func round6(v float64) float64 { return math.Round(v*1000000) / 1000000 }

// Markdown 将四层算法评测与最小消融报告渲染为简体中文 Markdown。
func (r *AlgoReport) Markdown() string {
	var b strings.Builder
	b.WriteString("# jev-routing 四层算法评测与最小消融报告\n\n")
	fmt.Fprintf(&b, "- 生成时间：%s | Git SHA：`%s`\n", r.GeneratedAt.Format(time.RFC3339), r.Meta.GitSHA)
	fmt.Fprintf(&b, "- 评测器版本：`%s` | 分类器模式：`%s` | 模型价格版本：`%s` | 能力画像版本：`%s`\n", r.Meta.EvaluatorVersion, r.Meta.ClassifierMode, r.Meta.ModelPriceVersion, r.Meta.ProfilesVersion)
	fmt.Fprintf(&b, "- Split：`%s` | Seed：`%d`\n", r.Meta.Split, r.Meta.Seed)
	fmt.Fprintf(&b, "- 数据集 SHA-256：`business_v1=%s`，`ifeval_subset_v1=%s`，`profiles=%s`\n", r.Meta.BusinessSHA256, r.Meta.IFEvalSHA256, r.Meta.ProfilesSHA256)
	fmt.Fprintf(&b, "- 公共支持子集样本数：`%d`（过滤规则：%s）；完整集样本数：`%d`\n\n", r.Meta.CommonSubsetCount, r.Meta.CommonSubsetFilter, r.Meta.FullDatasetCount)

	b.WriteString("## 1. 五基线主对比（公共支持子集，公平同池对照）\n\n")
	writeBaselineTable(&b, r.CommonBaselines)

	b.WriteString("\n## 2. 完整集能力覆盖与不可服务率\n\n")
	b.WriteString("| 基线 | 样本总数 | 可服务数 | 能力覆盖率 | 不可服务率 | 完整集任务正确率 | 总费用 (USD) |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for _, s := range r.FullBaselines {
		fmt.Fprintf(&b, "| %s | %d | %d | %.1f%% | %.1f%% | %.1f%% | %s |\n",
			s.Baseline, s.TotalItems, s.SupportedItems, s.CoverageRate*100, s.UnservableRate*100, s.LayerD.TaskCorrectRate*100, fmtCostUSD(s.LayerD.TotalCostUSD))
	}

	b.WriteString("\n## 3. A 层分类详情（重点关注 `jev` 6×6 混淆矩阵与各类召回率）\n\n")
	for _, s := range r.CommonBaselines {
		if s.Baseline != "jev" && s.Baseline != "static" {
			continue
		}
		a := s.LayerA
		cxStr := "N/A"
		if a.ComplexityMAE != nil {
			cxStr = fmt.Sprintf("%.3f", *a.ComplexityMAE)
		}
		fmt.Fprintf(&b, "### `%s`\n\n", s.Baseline)
		fmt.Fprintf(&b, "- 单标签准确率：`%.1f%%`，Macro-F1：`%.3f`，含可接受多标签命中率：`%.1f%%`（歧义题 %d 条命中 %.1f%%），Complexity MAE：`%s`\n",
			a.SingleLabelAccuracy*100, a.MacroF1, a.InclusiveAccuracy*100, a.AmbiguousTotal, a.AmbiguousHitRate*100, cxStr)
		var recalls []string
		for _, c := range a.ClassesOrder {
			recalls = append(recalls, fmt.Sprintf("%s=%.1f%%", c, a.PerClassRecall[c]*100))
		}
		fmt.Fprintf(&b, "- 各类召回率：%s\n\n", strings.Join(recalls, "，"))
		if s.Baseline == "jev" {
			b.WriteString("| Gold \\ Pred | chitchat | simple_qa | rewrite_summarize | extraction | coding | complex_reasoning |\n")
			b.WriteString("|---|---|---|---|---|---|---|\n")
			for i, cls := range a.ClassesOrder {
				fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %d |\n",
					cls, a.ConfusionMatrix[i][0], a.ConfusionMatrix[i][1], a.ConfusionMatrix[i][2],
					a.ConfusionMatrix[i][3], a.ConfusionMatrix[i][4], a.ConfusionMatrix[i][5])
			}
			b.WriteString("\n")
		}
	}

	b.WriteString("## 4. 三项单因素最小消融（公共支持子集，其余条件严格固定）\n\n")
	b.WriteString("| 消融项 | 变动单因素 | 正确率变化 | 总费用变化 (micro-USD) | Strong 档占比变化 | p50 延迟变化 (ms) | 说明 |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for _, ab := range r.Ablations {
		fmt.Fprintf(&b, "| %s | %s | %+.2f%% | %+d | %+.2f%% | %+.2f | %s |\n",
			ab.Name, ab.FactorChanged, ab.TaskCorrectDelta*100, ab.CostMicrosDelta,
			ab.StrongShareDelta*100, ab.LatencyP50DeltaMS, ab.ClassificationNote)
	}

	b.WriteString("\n## 5. 局限性说明\n\n")
	for _, l := range r.Limitations {
		fmt.Fprintf(&b, "- %s\n", l)
	}
	return b.String()
}

func writeBaselineTable(b *strings.Builder, list []BaselineEvalSummary) {
	b.WriteString("| 基线 | A:单标签Acc / Macro-F1 | B:工程断言 | C:EM / JSON / IFEval | D:任务正确率 | D:总费用(含Jev) | D:每正确任务成本 | D:延迟p50/p95(ms) | 模型分布 |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|\n")
	for _, s := range list {
		var shareParts []string
		var keys []string
		for k := range s.LayerD.ModelShare {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			shareParts = append(shareParts, fmt.Sprintf("%s:%.0f%%", shortModelName(k), s.LayerD.ModelShare[k]*100))
		}
		fmt.Fprintf(b, "| %s | %.1f%% / %.3f | %.1f%% | %.1f%% / %.1f%% / %.1f%% | %.1f%% | %s | %s | %.1f / %.1f | %s |\n",
			s.Baseline, s.LayerA.SingleLabelAccuracy*100, s.LayerA.MacroF1,
			s.LayerB.AssertionRate*100,
			s.LayerC.EMPassRate*100, s.LayerC.JSONPassRate*100, s.LayerC.IFEvalPassRate*100,
			s.LayerD.TaskCorrectRate*100,
			fmtCostUSD(s.LayerD.TotalCostUSD),
			fmtCostUSD(s.LayerD.CostPerCorrectUSD),
			s.LayerD.LatencyP50MS, s.LayerD.LatencyP95MS,
			strings.Join(shareParts, ", "))
	}
}

func fmtCostUSD(p *float64) string {
	if p == nil {
		return "unknown"
	}
	return fmt.Sprintf("$%.6f", *p)
}

func shortModelName(id string) string {
	if idx := strings.IndexByte(id, '/'); idx >= 0 {
		return id[idx+1:]
	}
	return id
}
