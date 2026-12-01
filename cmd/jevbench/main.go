// Command jevbench 是独立工程压测与四层算法评测 CLI（支持内置可复现闭环网关或外部 -base）。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"jevrouting/internal/bench"
	"jevrouting/internal/mockllm"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  jevbench eng [-base URL] [-token KEY] [-protocol openai|anthropic] [-out eval/out/bench] [-quick]
               [-concurrency 1,5,10] [-rounds 3] [-samples 30] [-rps 25] [-rps-duration 1500ms] [-cancel-n 10]
               [-ttft-ms 20] [-stream-interval-ms 5]
      运行工程基准压测（并发闭环、Open-Loop RPS、并发流取消释放），导出 JSON 与 Markdown 报告。
  jevbench algo [-business eval/datasets/business_v1.jsonl] [-ifeval eval/datasets/ifeval_subset_v1.jsonl]
                [-profiles eval/datasets/model_eval_profiles.json] [-split all|dev|test] [-seed 42] [-out eval/out/algo]
      运行四层算法评测（A 分类 / B 工程 / C 质量 / D 路由）、五基线对比与三项单因素最小消融，导出 JSON 与 Markdown 报告。`)
}

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	switch args[0] {
	case "eng":
		return runEng(args[1:])
	case "algo":
		return runAlgo(args[1:])
	default:
		usage()
		return 2
	}
}

func fail(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "jevbench: "+format+"\n", args...)
	return 1
}

func runEng(args []string) int {
	fs := flag.NewFlagSet("eng", flag.ContinueOnError)
	base := fs.String("base", "", "外部网关地址；留空时启动内置可复现闭环网关")
	token := fs.String("token", "", "外部网关推理 API Key")
	protocol := fs.String("protocol", mockllm.ProtocolOpenAI, "协议类型：openai 或 anthropic")
	strategies := fs.String("strategies", "fixed_cheap,static,jev", "逗号分隔的策略列表")
	concurrencyStr := fs.String("concurrency", "1,5,10", "逗号分隔的并发级别")
	rounds := fs.Int("rounds", 3, "每个单元重复轮数")
	samples := fs.Int("samples", 30, "每轮样本数")
	warmup := fs.Int("warmup", 3, "预热样本数")
	ttftMS := fs.Int("ttft-ms", 20, "统一模拟首包延迟（ms）")
	streamIntervalMS := fs.Int("stream-interval-ms", 5, "统一模拟流式 token 间隔（ms）")
	rps := fs.Float64("rps", 25, "open-loop 固定到达率（req/s）")
	rpsDuration := fs.Duration("rps-duration", 1500*time.Millisecond, "open-loop 测试窗口时长")
	cancelN := fs.Int("cancel-n", 10, "并发流式取消测试并发数")
	modelsPath := fs.String("models", "config/models.yaml", "模型注册表路径（不存在时回退内置默认表）")
	outDir := fs.String("out", "eval/out/bench", "输出目录（生成 eng_report.json 与 eng_report.md）")
	quick := fs.Bool("quick", false, "小样本快速自检模式（减少并发轮次与样本数）")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	concs, err := parseInts(*concurrencyStr)
	if err != nil {
		return fail("invalid -concurrency: %v", err)
	}
	cfg := bench.DefaultEngConfig()
	cfg.BaseURL = strings.TrimRight(*base, "/")
	cfg.APIKey = *token
	cfg.Protocol = *protocol
	cfg.Strategies = splitTrim(*strategies)
	cfg.Concurrencies = concs
	cfg.Rounds = *rounds
	cfg.SamplesPerRound = *samples
	cfg.WarmupSamples = *warmup
	cfg.MockTTFT = time.Duration(*ttftMS) * time.Millisecond
	cfg.MockStreamInterval = time.Duration(*streamIntervalMS) * time.Millisecond
	cfg.OpenLoopRPS = *rps
	cfg.OpenLoopDuration = *rpsDuration
	cfg.CancelConcurrency = *cancelN
	cfg.ModelsPath = *modelsPath

	if *quick {
		cfg.Concurrencies = []int{1, 5}
		cfg.Rounds = 2
		cfg.SamplesPerRound = 5
		cfg.WarmupSamples = 1
		cfg.MockTTFT = 5 * time.Millisecond
		cfg.MockStreamInterval = 2 * time.Millisecond
		cfg.OpenLoopRPS = 20
		cfg.OpenLoopDuration = 300 * time.Millisecond
		cfg.CancelConcurrency = 4
	}

	rep, err := bench.RunEngBench(context.Background(), cfg)
	if err != nil {
		return fail("eng bench failed: %v", err)
	}
	if err := writeReportPair(*outDir, "eng_report", rep, rep.Markdown()); err != nil {
		return fail("write output: %v", err)
	}
	fmt.Printf("eng report written: %s and %s (stream_cancel_passed=%v)\n",
		filepath.Join(*outDir, "eng_report.json"),
		filepath.Join(*outDir, "eng_report.md"),
		rep.StreamCancel != nil && rep.StreamCancel.Passed)
	if rep.StreamCancel != nil && !rep.StreamCancel.Passed {
		return 1
	}
	return 0
}

func runAlgo(args []string) int {
	fs := flag.NewFlagSet("algo", flag.ContinueOnError)
	bizPath := fs.String("business", "eval/datasets/business_v1.jsonl", "业务数据集路径")
	ifePath := fs.String("ifeval", "eval/datasets/ifeval_subset_v1.jsonl", "IFEval 子集路径")
	profPath := fs.String("profiles", "eval/datasets/model_eval_profiles.json", "模型能力与应答画像路径")
	split := fs.String("split", "all", "评估切分：all | dev | test")
	seed := fs.Int64("seed", 42, "随机种子")
	outDir := fs.String("out", "eval/out/algo", "输出目录（生成 algo_report.json 与 algo_report.md）")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	rep, err := bench.RunAlgoEval(context.Background(), bench.AlgoConfig{
		BusinessPath: *bizPath,
		IFEvalPath:   *ifePath,
		ProfilesPath: *profPath,
		Split:        *split,
		Seed:         *seed,
	})
	if err != nil {
		return fail("algo eval failed: %v", err)
	}
	if err := writeReportPair(*outDir, "algo_report", rep, rep.Markdown()); err != nil {
		return fail("write output: %v", err)
	}
	fmt.Printf("algo report written: %s and %s (common=%d, full=%d, ablations=%d)\n",
		filepath.Join(*outDir, "algo_report.json"),
		filepath.Join(*outDir, "algo_report.md"),
		rep.Meta.CommonSubsetCount, rep.Meta.FullDatasetCount, len(rep.Ablations))
	return 0
}

func writeReportPair(dir, baseName string, jsonObj any, md string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(jsonObj, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, baseName+".json"), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, baseName+".md"), []byte(md), 0o644)
}

func parseInts(s string) ([]int, error) {
	var out []int
	for _, p := range splitTrim(s) {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid positive int %q", p)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("empty list")
	}
	return out, nil
}

func splitTrim(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
