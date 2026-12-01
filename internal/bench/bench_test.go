package bench

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/config"
	"jevrouting/internal/eval"
	"jevrouting/internal/jev"
	"jevrouting/internal/mockllm"
)

func repoPath(t *testing.T, parts ...string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(append([]string{filepath.Dir(file), "..", ".."}, parts...)...)
}

func TestHasNonEmptySSEContentIgnoresHeartbeatsAndEmptyRole(t *testing.T) {
	if hasNonEmptySSEContent(mockllm.ProtocolOpenAI, `{"choices":[{"delta":{"role":"assistant","content":""}}]}`) {
		t.Fatal("empty role delta must not count as TTFT")
	}
	if !hasNonEmptySSEContent(mockllm.ProtocolOpenAI, `{"choices":[{"delta":{"content":"hi"}}]}`) {
		t.Fatal("non-empty OpenAI delta must count as TTFT")
	}
	if hasNonEmptySSEContent(mockllm.ProtocolAnthropic, `{"type":"ping"}`) {
		t.Fatal("Anthropic ping must not count as TTFT")
	}
	if hasNonEmptySSEContent(mockllm.ProtocolAnthropic, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) {
		t.Fatal("Anthropic content_block_start must not count as TTFT")
	}
	if !hasNonEmptySSEContent(mockllm.ProtocolAnthropic, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`) {
		t.Fatal("Anthropic text_delta must count as TTFT")
	}
}

func TestEngBenchBuiltInLoopbackAndStreamCancel(t *testing.T) {
	cfg := DefaultEngConfig()
	cfg.Concurrencies = []int{1, 5}
	cfg.Rounds = 2
	cfg.SamplesPerRound = 6
	cfg.WarmupSamples = 1
	cfg.MockTTFT = 5 * time.Millisecond
	cfg.MockStreamInterval = 2 * time.Millisecond
	cfg.OpenLoopRPS = 20
	cfg.OpenLoopDuration = 250 * time.Millisecond
	cfg.CancelConcurrency = 4
	cfg.ModelsPath = repoPath(t, "config", "models.yaml")

	rep, err := RunEngBench(context.Background(), cfg)
	if err != nil {
		t.Fatalf("RunEngBench: %v", err)
	}
	if rep.Environment.TargetMode != "builtin_loopback" {
		t.Fatalf("target_mode = %q", rep.Environment.TargetMode)
	}
	// 3 strategies × 2 stream modes × 2 concurrencies = 12 cells
	if len(rep.ClosedLoop) != 12 {
		t.Fatalf("closed_loop cells = %d, want 12", len(rep.ClosedLoop))
	}
	for _, c := range rep.ClosedLoop {
		if !c.Exploratory {
			t.Fatalf("cell with %d samples must be marked exploratory", c.TotalSamples)
		}
		if c.PooledSuccess < 0.99 {
			t.Fatalf("cell %s stream=%v conc=%d success=%.2f", c.Strategy, c.Stream, c.Concurrency, c.PooledSuccess)
		}
		if c.Stream && c.PooledTTFT == nil {
			t.Fatalf("SSE cell %s must record PooledTTFT", c.Strategy)
		}
		if !c.Stream && c.PooledTTFT != nil {
			t.Fatalf("non-stream cell %s must not record PooledTTFT", c.Strategy)
		}
	}
	if len(rep.OpenLoop) != 3 {
		t.Fatalf("open_loop len = %d, want 3", len(rep.OpenLoop))
	}
	if rep.StreamCancel == nil || !rep.StreamCancel.Passed {
		t.Fatalf("stream cancel failed: %+v", rep.StreamCancel)
	}
	md := rep.Markdown()
	if !strings.Contains(md, "探索性") || !strings.Contains(md, "并发流式取消与资源释放检查") {
		t.Fatalf("unexpected markdown:\n%s", md)
	}
}

func TestEngBenchByokTargetAndStreamCancel(t *testing.T) {
	cfg := DefaultEngConfig()
	cfg.Target = "byok"
	cfg.Concurrencies = []int{1, 5}
	cfg.Rounds = 2
	cfg.SamplesPerRound = 4
	cfg.WarmupSamples = 1
	cfg.MockTTFT = 5 * time.Millisecond
	cfg.MockStreamInterval = 2 * time.Millisecond
	cfg.OpenLoopRPS = 20
	cfg.OpenLoopDuration = 200 * time.Millisecond
	cfg.CancelConcurrency = 4

	rep, err := RunEngBench(context.Background(), cfg)
	if err != nil {
		t.Fatalf("RunEngBench(byok): %v", err)
	}
	if rep.Environment.TargetMode != "builtin_byok" {
		t.Fatalf("target_mode = %q, want builtin_byok", rep.Environment.TargetMode)
	}
	if len(rep.ClosedLoop) != 12 {
		t.Fatalf("closed_loop cells = %d, want 12", len(rep.ClosedLoop))
	}
	for _, c := range rep.ClosedLoop {
		if c.PooledSuccess < 0.99 {
			t.Fatalf("byok cell %s stream=%v conc=%d success=%.2f", c.Strategy, c.Stream, c.Concurrency, c.PooledSuccess)
		}
		if c.Rounds[0].Stages.AuthMS.MeanMS <= 0 && c.Rounds[0].Stages.RouteMS.MeanMS <= 0 {
			// 至少应观测到来自 X-Jev-*-Ms 响应头的真实阶段耗时（微秒精度）。
			t.Fatalf("byok cell %s expected non-zero stage timing from headers: %+v", c.Strategy, c.Rounds[0].Stages)
		}
	}
	if rep.StreamCancel == nil || !rep.StreamCancel.Passed {
		t.Fatalf("byok stream cancel failed: %+v", rep.StreamCancel)
	}
}

func TestAlgoEvalFiveBaselinesAndThreeAblations(t *testing.T) {
	rep, err := RunAlgoEval(context.Background(), AlgoConfig{
		BusinessPath: repoPath(t, "eval", "datasets", "business_v1.jsonl"),
		IFEvalPath:   repoPath(t, "eval", "datasets", "ifeval_subset_v1.jsonl"),
		ProfilesPath: repoPath(t, "eval", "datasets", "model_eval_profiles.json"),
		Split:        "all",
		Seed:         42,
	})
	if err != nil {
		t.Fatalf("RunAlgoEval: %v", err)
	}
	if rep.Meta.BusinessSHA256 == "" || rep.Meta.IFEvalSHA256 == "" {
		t.Fatalf("missing dataset hashes: %+v", rep.Meta)
	}
	if rep.Meta.FullDatasetCount != 210 || rep.Meta.CommonSubsetCount >= rep.Meta.FullDatasetCount {
		t.Fatalf("counts = %+v", rep.Meta)
	}
	if len(rep.CommonBaselines) != 5 || len(rep.FullBaselines) != 5 {
		t.Fatalf("baselines len = %d / %d", len(rep.CommonBaselines), len(rep.FullBaselines))
	}
	selfFull := rep.FullBaselines[0]
	if selfFull.Baseline != "fixed_self_hosted" || selfFull.LayerD.PricingKnown || selfFull.LayerD.TotalCostUSD != nil {
		t.Fatalf("fixed_self_hosted must mark unknown pricing: %+v", selfFull.LayerD)
	}
	if selfFull.UnservableItems == 0 {
		t.Fatalf("fixed_self_hosted must report unservable tools items in full dataset")
	}
	jevCommon := rep.CommonBaselines[4]
	if jevCommon.Baseline != "jev" || jevCommon.LayerA == nil || len(jevCommon.LayerA.ConfusionMatrix) != 6 || jevCommon.LayerA.ComplexityMAE == nil {
		t.Fatalf("jev layer A incomplete: %+v", jevCommon.LayerA)
	}
	if jevCommon.LayerD.RoutingCostMicros <= 0 {
		t.Fatalf("jev must account for $0.042/MTok routing cost: %+v", jevCommon.LayerD)
	}
	if len(rep.Ablations) != 3 {
		t.Fatalf("ablations = %d, want 3", len(rep.Ablations))
	}
	md := rep.Markdown()
	if !strings.Contains(md, "unknown") || !strings.Contains(md, "Ablation 3") {
		t.Fatalf("unexpected algo markdown:\n%s", md)
	}
}

type stubAlgoClassifier struct{}

func (stubAlgoClassifier) Classify(_ context.Context, in jev.Input) (*jev.Result, error) {
	// 故意覆盖高复杂度非 strong 类别与低概率分支，验证 Ablation 2 与 Ablation 3 严格生效。
	if strings.Contains(in.LastUserMessage, "SQL") || strings.Contains(in.LastUserMessage, "Go") {
		return &jev.Result{
			Mode:       "stub",
			Model:      "jev-stub",
			TaskType:   jev.ChoiceAnswer{Choice: "coding", Confidence: 0.85, Probabilities: map[string]float64{"coding": 0.9}},
			Complexity: jev.ScoreAnswer{Score: 3.6, Confidence: 0.9, Probabilities: map[string]float64{"4": 0.9}},
			Usage:      jev.Usage{InputTokens: 320, OutputTokens: 40},
		}, nil
	}
	return &jev.Result{
		Mode:       "stub",
		Model:      "jev-stub",
		TaskType:   jev.ChoiceAnswer{Choice: "complex_reasoning", Confidence: 0.4, Probabilities: map[string]float64{"complex_reasoning": 0.45}},
		Complexity: jev.ScoreAnswer{Score: 2.0, Confidence: 0.8, Probabilities: map[string]float64{"2": 0.8}},
		Usage:      jev.Usage{InputTokens: 320, OutputTokens: 40},
	}, nil
}

func TestAlgoEvalAblationsRespondToSingleFactorToggles(t *testing.T) {
	rep, err := RunAlgoEval(context.Background(), AlgoConfig{
		BusinessPath: repoPath(t, "eval", "datasets", "business_v1.jsonl"),
		IFEvalPath:   repoPath(t, "eval", "datasets", "ifeval_subset_v1.jsonl"),
		ProfilesPath: repoPath(t, "eval", "datasets", "model_eval_profiles.json"),
		Split:        "dev",
		Seed:         42,
		Classifier:   stubAlgoClassifier{},
	})
	if err != nil {
		t.Fatalf("RunAlgoEval with stub: %v", err)
	}
	// Ablation 2 (disable_complexity_upgrade=true) 必须降低 strong 占比并改变费用。
	if rep.Ablations[1].StrongShareDelta >= 0 || rep.Ablations[1].CostMicrosDelta >= 0 {
		t.Fatalf("ablation 2 expected negative strong share & cost delta, got %+v", rep.Ablations[1])
	}
	// Ablation 3 (probability_threshold=0) 放行低概率 complex_reasoning，必须提高 strong 占比并增加费用。
	if rep.Ablations[2].StrongShareDelta <= 0 || rep.Ablations[2].CostMicrosDelta <= 0 {
		t.Fatalf("ablation 3 expected positive strong share & cost delta, got %+v", rep.Ablations[2])
	}
}

func TestReplayClassifierPreservesLatencyAndMetrics(t *testing.T) {
	bf, err := os.Open(repoPath(t, "eval", "datasets", "business_v1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	bizAll, err := eval.LoadBusinessDataset(bf)
	_ = bf.Close()
	if err != nil {
		t.Fatal(err)
	}
	iff, err := os.Open(repoPath(t, "eval", "datasets", "ifeval_subset_v1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	ifeAll, err := eval.LoadIFEvalDataset(iff)
	_ = iff.Close()
	if err != nil {
		t.Fatal(err)
	}

	entries := map[string]JevReplayEntry{}
	addSample := func(id, prompt, task string, cx float64, latMS int64, inTok int64) {
		k := PromptKey(prompt)
		entries[k] = JevReplayEntry{
			ItemID:       id,
			PromptSHA256: k,
			Result: jev.Result{
				Mode:  "real",
				Model: "jev-1.14.0",
				TaskType: jev.ChoiceAnswer{
					Choice:        task,
					Confidence:    0.9,
					Probabilities: map[string]float64{task: 0.9},
				},
				Complexity: jev.ScoreAnswer{
					Score:         cx,
					Confidence:    0.9,
					Probabilities: map[string]float64{"3": 0.9},
				},
				Usage:       jev.Usage{InputTokens: inTok, OutputTokens: 80},
				ContentSent: true,
				CharsSent:   len(prompt),
				Latency:     time.Duration(latMS) * time.Millisecond,
			},
		}
	}
	for _, it := range bizAll {
		if it.Split == "dev" {
			addSample(it.ID, it.Prompt, it.TaskType, it.ComplexityGold, 180, 500)
		}
	}
	for _, it := range ifeAll {
		if it.Split == "dev" {
			addSample(it.ID, it.Prompt, it.TaskType, float64(it.ComplexityGold), 220, 600)
		}
	}

	replayPath := filepath.Join(t.TempDir(), "replay.json")
	if err := SaveJevReplayFile(replayPath, &JevReplayFile{
		Version:    "jev-real-replay-v1",
		RecordedAt: time.Now().UTC(),
		JevModel:   "jev-1.14.0",
		Entries:    entries,
	}); err != nil {
		t.Fatalf("SaveJevReplayFile: %v", err)
	}
	loaded, err := LoadJevReplayFile(replayPath)
	if err != nil {
		t.Fatalf("LoadJevReplayFile: %v", err)
	}
	cls := NewReplayClassifier(loaded)
	rep, err := RunAlgoEval(context.Background(), AlgoConfig{
		BusinessPath:   repoPath(t, "eval", "datasets", "business_v1.jsonl"),
		IFEvalPath:     repoPath(t, "eval", "datasets", "ifeval_subset_v1.jsonl"),
		ProfilesPath:   repoPath(t, "eval", "datasets", "model_eval_profiles.json"),
		Split:          "dev",
		Seed:           42,
		ClassifierMode: "real-replay",
		Classifier:     cls,
	})
	if err != nil {
		t.Fatalf("RunAlgoEval(real-replay): %v", err)
	}
	if rep.Meta.ClassifierMode != "real-replay" {
		t.Fatalf("classifier_mode = %q, want real-replay", rep.Meta.ClassifierMode)
	}
	jevSummary := rep.CommonBaselines[4]
	staticSummary := rep.CommonBaselines[3]
	if jevSummary.LayerD.RoutingCostMicros <= 0 {
		t.Fatalf("expected non-zero RoutingCostMicros, got %d", jevSummary.LayerD.RoutingCostMicros)
	}
	// 重放响应必须保留真实 Jev HTTP 延迟，使 jev 延迟严格包含 >=180ms 的分类耗时。
	if jevSummary.LayerD.LatencyP50MS <= staticSummary.LayerD.LatencyP50MS+100 {
		t.Fatalf("replay latency not preserved: jev p50=%.1f static p50=%.1f",
			jevSummary.LayerD.LatencyP50MS, staticSummary.LayerD.LatencyP50MS)
	}

	// 验证未授权配置严禁发起真实 Jev 录制请求。
	unauth := config.RealVerifyDefaults()
	unauth.AuthorizeRealSpend = false
	unauth.Jev.Enabled = true
	unauth.Jev.APIKey = "dummy-key"
	if _, err := RecordRealJevFixture(context.Background(), repoPath(t, "eval", "datasets", "business_v1.jsonl"), repoPath(t, "eval", "datasets", "ifeval_subset_v1.jsonl"), &unauth, replayPath); err == nil {
		t.Fatalf("expected error when authorize_real_spend is false")
	}
}

func TestCommittedRealJevFixtureReproducible(t *testing.T) {
	replayPath := repoPath(t, "eval", "datasets", "jev_real_classifications_v1.json")
	f, err := LoadJevReplayFile(replayPath)
	if err != nil {
		t.Fatalf("LoadJevReplayFile: %v", err)
	}
	if f.ItemCount != 210 || len(f.Entries) != 210 {
		t.Fatalf("expected 210 entries in committed replay fixture, got item_count=%d len=%d", f.ItemCount, len(f.Entries))
	}
	rep, err := RunAlgoEval(context.Background(), AlgoConfig{
		BusinessPath:   repoPath(t, "eval", "datasets", "business_v1.jsonl"),
		IFEvalPath:     repoPath(t, "eval", "datasets", "ifeval_subset_v1.jsonl"),
		ProfilesPath:   repoPath(t, "eval", "datasets", "model_eval_profiles.json"),
		Split:          "test",
		Seed:           42,
		ClassifierMode: "real-replay",
		Classifier:     NewReplayClassifier(f),
	})
	if err != nil {
		t.Fatalf("RunAlgoEval(committed real-replay): %v", err)
	}
	if rep.Meta.CommonSubsetCount != 134 || rep.Meta.FullDatasetCount != 140 {
		t.Fatalf("unexpected counts: %+v", rep.Meta)
	}
	if rep.CommonBaselines[4].LayerA.SingleLabelAccuracy <= rep.CommonBaselines[3].LayerA.SingleLabelAccuracy {
		t.Fatalf("expected real jev accuracy > static, got jev=%.4f static=%.4f",
			rep.CommonBaselines[4].LayerA.SingleLabelAccuracy,
			rep.CommonBaselines[3].LayerA.SingleLabelAccuracy)
	}
}
