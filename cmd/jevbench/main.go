// Command jevbench 是独立工程压测与四层算法评测 CLI（支持内置可复现闭环网关、BYOK 闭环网关或外部 -base）。
package main

import (
	"fmt"
	"os"

	"jevrouting/internal/bench"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  jevbench eng [-target loopback|byok] [-base URL] [-token KEY] [-protocol openai|anthropic] [-out eval/out/bench] [-quick]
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
		return bench.RunEngCLI("loopback", args[1:])
	case "algo":
		return bench.RunAlgoCLI(args[1:])
	default:
		usage()
		return 2
	}
}
