// Command jevctl 是运维命令行工具：账本校验、备份、迁移状态、手动对账、principal 列表与四策略评测。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"jevrouting/internal/bench"
	"jevrouting/internal/config"
	"jevrouting/internal/controlplane"
	"jevrouting/internal/eval"
	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  jevctl ledger verify [-db .devenv/run/jev.db] [-json]      校验账户余额、冻结额与分录是否一致（零漂移时退出码 0）
  jevctl backup [-db .devenv/run/jev.db] [-out PATH]          用 VACUUM INTO 生成一致快照并做 integrity_check
  jevctl migrate status [-db .devenv/run/jev.db] [-json]     显示已应用与内置的迁移
  jevctl reconcile run [-base URL] [-as olivia]               立即执行一轮清扫与对账（AI 管理员 token 取自 JEV_TOKEN_<ID>）
  jevctl principals [-config config/jev.yaml]                 列出 principal 及其 token 环境变量名（不输出 token）
  jevctl eval [-base URL] [-mock URL] [-dataset eval/dataset.jsonl] [-out eval/out] [-applicant alice] [-approver erin] [-trace-reader devin]
                                                              四策略对比评测（需要 jevgw 运行在 JEV_DEV_MODE=1）
  jevctl bench [-target byok|loopback] [-out eval/out/bench-byok] [-quick] ...
                                                              工程压测（并发闭环、Open-Loop RPS 与流式取消资源释放）
  jevctl algo-eval [-split all|dev|test] [-out eval/out/algo] ...
                                                              四层算法评测（A/B/C/D）、五基线对比与三项单因素消融
  jevctl real-verify-config -file PATH -out-json PATH [-base-jev PATH -out-jev PATH]
                                                              校验真实联调 YAML 配置并导出受限权限（0600）运行时产物`)
}

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	switch {
	case args[0] == "principals":
		return principals(args[1:])
	case args[0] == "backup":
		return backup(args[1:])
	case args[0] == "eval":
		return runEval(args[1:])
	case args[0] == "bench":
		return bench.RunEngCLI("byok", args[1:])
	case args[0] == "algo-eval":
		return bench.RunAlgoCLI(args[1:])
	case args[0] == "real-verify-config":
		return realVerifyConfig(args[1:])
	case len(args) >= 2 && args[0] == "ledger" && args[1] == "verify":
		return verify(args[2:])
	case len(args) >= 2 && args[0] == "migrate" && args[1] == "status":
		return migrateStatus(args[2:])
	case len(args) >= 2 && args[0] == "reconcile" && args[1] == "run":
		return reconcileRun(args[2:])
	}
	usage()
	return 2
}

func fail(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, "jevctl: "+format+"\n", args...)
	return 1
}

func verify(args []string) int {
	fs := flag.NewFlagSet("ledger verify", flag.ContinueOnError)
	dbPath := fs.String("db", ".devenv/run/jev.db", "path to jev.db")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx := context.Background()
	st, err := store.OpenReadOnly(ctx, *dbPath)
	if err != nil {
		return fail("%v", err)
	}
	defer st.Close()
	rep, err := ledger.New(st, nil).Verify(ctx)
	if err != nil {
		return fail("verify: %v", err)
	}
	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(rep)
	} else {
		fmt.Printf("accounts=%d reservations=%d entries=%d drifts=%d\n", rep.Accounts, rep.Reservations, rep.Entries, len(rep.Drifts))
		for _, d := range rep.Drifts {
			fmt.Println("DRIFT", d)
		}
	}
	if !rep.OK() {
		return 1
	}
	return 0
}

func backup(args []string) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	dbPath := fs.String("db", ".devenv/run/jev.db", "path to jev.db")
	out := fs.String("out", "", "backup file (default <db dir>/backups/jev-<UTC time>.db)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	dst := *out
	if dst == "" {
		dst = filepath.Join(filepath.Dir(*dbPath), "backups", "jev-"+time.Now().UTC().Format("20060102T150405Z")+".db")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fail("%v", err)
	}
	if err := store.Backup(context.Background(), *dbPath, dst); err != nil {
		return fail("backup: %v", err)
	}
	fmt.Println(dst)
	return 0
}

func migrateStatus(args []string) int {
	fs := flag.NewFlagSet("migrate status", flag.ContinueOnError)
	dbPath := fs.String("db", ".devenv/run/jev.db", "path to jev.db")
	asJSON := fs.Bool("json", false, "print as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	v, list, err := store.MigrationStatus(context.Background(), *dbPath)
	if err != nil {
		return fail("migrate status: %v", err)
	}
	pending := 0
	for _, m := range list {
		if !m.Applied {
			pending++
		}
	}
	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"schema_version": v, "migrations": list, "pending": pending})
		return 0
	}
	fmt.Printf("schema_version=%d pending=%d\n", v, pending)
	for _, m := range list {
		state := "applied"
		if !m.Applied {
			state = "pending"
		}
		fmt.Printf("%04d %-40s %s\n", m.Version, m.Name, state)
	}
	return 0
}

func tokenFor(id string) (string, error) {
	name := controlplane.TokenEnvName(id)
	tok := os.Getenv(name)
	if tok == "" {
		return "", fmt.Errorf("%s is not set (source .devenv/run/secrets.env)", name)
	}
	return tok, nil
}

func noProxyClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}}
}

func reconcileRun(args []string) int {
	fs := flag.NewFlagSet("reconcile run", flag.ContinueOnError)
	base := fs.String("base", "http://127.0.0.1:8080", "jevgw base URL")
	as := fs.String("as", "olivia", "ops or admin principal id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	tok, err := tokenFor(*as)
	if err != nil {
		return fail("%v", err)
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(*base, "/")+"/jev/api/v1/reconciliation/run", bytes.NewReader(nil))
	if err != nil {
		return fail("%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := noProxyClient(2 * time.Minute).Do(req)
	if err != nil {
		return fail("reconcile run: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fail("reconcile run: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	fmt.Println(strings.TrimSpace(string(data)))
	return 0
}

// principals 输出 "id<TAB>role<TAB>department<TAB>TOKEN_ENV"，供 scripts/dev/up.sh 生成缺失的 token。
func principals(args []string) int {
	fs := flag.NewFlagSet("principals", flag.ContinueOnError)
	cfgPath := fs.String("config", "config/jev.yaml", "runtime configuration")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fail("%v", err)
	}
	for _, p := range cfg.Principals {
		dept := p.Department
		if dept == "" {
			dept = "-"
		}
		fmt.Printf("%s\t%s\t%s\t%s\n", p.ID, p.Role, dept, controlplane.TokenEnvName(p.ID))
	}
	return 0
}

func runEval(args []string) int {
	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	base := fs.String("base", "http://127.0.0.1:8080", "jevgw base URL (must run with JEV_DEV_MODE=1)")
	mock := fs.String("mock", "http://127.0.0.1:18080", "mockllm base URL")
	dataset := fs.String("dataset", "eval/dataset.jsonl", "synthetic dataset (JSONL)")
	outDir := fs.String("out", "eval/out", "output directory for report.md / report.json / observations.json")
	applicant := fs.String("applicant", "alice", "principal that applies for and uses the evaluation grant")
	approver := fs.String("approver", "erin", "the applicant's team lead, who approves the evaluation key (one level)")
	traceReader := fs.String("trace-reader", "devin", "developer or admin that reads routing details of the evaluation requests")
	strategies := fs.String("strategies", strings.Join(eval.Strategies, ","), "comma-separated strategies")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	appTok, err := tokenFor(*applicant)
	if err != nil {
		return fail("%v", err)
	}
	apprTok, err := tokenFor(*approver)
	if err != nil {
		return fail("%v", err)
	}
	traceTok, err := tokenFor(*traceReader)
	if err != nil {
		return fail("%v", err)
	}
	f, err := os.Open(*dataset)
	if err != nil {
		return fail("%v", err)
	}
	items, err := eval.LoadDataset(f)
	f.Close()
	if err != nil {
		return fail("%v", err)
	}
	cfg := eval.Config{BaseURL: strings.TrimRight(*base, "/"), MockURL: strings.TrimRight(*mock, "/"), ApplicantToken: appTok,
		ApproverToken: apprTok, TraceToken: traceTok, Strategies: strings.Split(*strategies, ","), HTTP: noProxyClient(60 * time.Second),
		Progress: func(done, total int) {
			if done%20 == 0 || done == total {
				fmt.Fprintf(os.Stderr, "jevctl eval: %d/%d requests\n", done, total)
			}
		}}
	res, err := eval.Run(context.Background(), cfg, items)
	if err != nil {
		return fail("eval: %v", err)
	}
	violations, inconsistencies := eval.Validate(res)
	rep := eval.Build(res, violations, inconsistencies, time.Now())
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return fail("%v", err)
	}
	writeJSON := func(name string, v any) error {
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(*outDir, name), append(data, '\n'), 0o644)
	}
	if err := writeJSON("report.json", rep); err != nil {
		return fail("%v", err)
	}
	if err := writeJSON("observations.json", res); err != nil {
		return fail("%v", err)
	}
	if err := os.WriteFile(filepath.Join(*outDir, "report.md"), []byte(rep.Markdown()), 0o644); err != nil {
		return fail("%v", err)
	}
	fmt.Printf("report: %s (violations=%d, inconsistencies=%d, invalid=%d)\n", filepath.Join(*outDir, "report.md"), len(violations), len(inconsistencies), len(rep.Invalid))
	for _, reason := range rep.Invalid {
		fmt.Fprintf(os.Stderr, "jevctl eval: evaluation is not valid evidence: %s\n", reason)
	}
	// 追踪不一致与评测空转也算失败：前者说明追踪与实际行为对不上，后者让“0 违规”失去意义（评审 #3）。
	if len(violations) > 0 || len(inconsistencies) > 0 || len(rep.Invalid) > 0 {
		return 1
	}
	return 0
}

func realVerifyConfig(args []string) int {
	fs := flag.NewFlagSet("real-verify-config", flag.ContinueOnError)
	filePath := fs.String("file", "", "real-verify YAML 配置文件路径")
	outJSON := fs.String("out-json", "", "导出的 0600 JSON 文件路径")
	baseJev := fs.String("base-jev", "", "基础 jev.yaml 路径（可选）")
	outJev := fs.String("out-jev", "", "叠加后输出的 0600 jev.yaml 路径（可选）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*filePath) == "" || strings.TrimSpace(*outJSON) == "" {
		return fail("real-verify-config requires -file and -out-json")
	}
	rv, err := config.LoadRealVerify(*filePath)
	if err != nil {
		return fail("%v", err)
	}
	jsonBytes, err := json.MarshalIndent(rv, "", "  ")
	if err != nil {
		return fail("marshal json: %v", err)
	}
	if err := os.WriteFile(*outJSON, append(jsonBytes, '\n'), 0o600); err != nil {
		return fail("write %s: %v", *outJSON, err)
	}
	if strings.TrimSpace(*outJev) != "" {
		basePath := strings.TrimSpace(*baseJev)
		if basePath == "" {
			basePath = "config/jev.example.yaml"
		}
		base, err := config.Load(basePath)
		if err != nil {
			return fail("load base %s: %v", basePath, err)
		}
		overlaid, err := config.ApplyRealVerifyOverlay(base, rv)
		if err != nil {
			return fail("apply overlay: %v", err)
		}
		yamlBytes, err := yaml.Marshal(overlaid)
		if err != nil {
			return fail("marshal overlaid yaml: %v", err)
		}
		if err := os.WriteFile(*outJev, yamlBytes, 0o600); err != nil {
			return fail("write %s: %v", *outJev, err)
		}
	}
	return 0
}
