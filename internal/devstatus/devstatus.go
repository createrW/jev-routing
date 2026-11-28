// Package devstatus 汇总开发者看板（计划 003 的 R21、KTD11）：各组件各自提供只读快照，这里只做组装、脱敏与 5 秒缓存。
// 看板不触发任何写操作，也从不读取任何密钥或 token 的值——凭据只报告“是否已配置”，路径只显示相对路径。
package devstatus

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"jevrouting/internal/gateway"
	"jevrouting/internal/jev"
	"jevrouting/internal/models"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
)

// Sources 是看板的数据来源。函数类型的字段都可以为 nil（对应分区显示为不可用）。
type Sources struct {
	Version   string
	StartedAt time.Time
	// Listen 是网关监听的 host:port；Loopback 表示只监听回环地址。
	Listen   string
	Loopback bool
	DevMode  bool

	// Providers 是 provider 名 → 实际地址（只显示 scheme://host:port，不含路径与查询）。
	Providers map[string]string

	JevMode     string
	JevBaseHost string
	JevGuard    func() jev.GuardSnapshot

	InFlight    func(top int) gateway.InFlightStats
	PerKeyLimit int

	Robot      func(ctx context.Context) (robot.Status, error)
	Reconciler func() reconcile.LastRun
	Store      *store.Store
	Registry   *models.Registry

	// Settings 是已脱敏的配置开关（由调用方组装，不含凭据）。
	Settings map[string]any
	// Security 是安全态势（只含布尔值与计数）。
	Security Security

	// EvalReportPath 是路由评测报告（jevctl eval 输出的 report.json）。
	EvalReportPath string
	// WorkDir 用来把绝对路径显示成相对路径；为空时用当前工作目录。
	WorkDir string
	Now     func() time.Time
	// CacheTTL 默认 5 秒。
	CacheTTL time.Duration
}

// Security 是安全态势：只报告开关、计数与“是否已配置”，从不包含凭据本身。
type Security struct {
	DevMode                   bool     `json:"dev_mode"`
	ListenLoopback            bool     `json:"listen_loopback"`
	TLS                       bool     `json:"tls"`
	AllowedHosts              []string `json:"allowed_hosts"`
	ConsoleCSP                bool     `json:"console_csp"`
	TokensLoaded              int      `json:"principal_tokens_loaded"`
	TokensMissing             int      `json:"principal_tokens_missing"`
	AdminCredentialConfigured bool     `json:"bifrost_admin_credential_configured"`
	EncryptionKeyConfigured   bool     `json:"encryption_key_configured"`
	JevAPIKeyConfigured       bool     `json:"jev_api_key_configured"`
	JevSendContent            bool     `json:"jev_send_content"`
}

// Overview 组装看板并缓存。
type Overview struct {
	src Sources

	mu       sync.Mutex
	cached   map[string]any
	cachedAt time.Time
	collects int

	sectionsMu sync.Mutex
	sections   map[string]func() any
}

// New 创建看板汇总。
func New(src Sources) *Overview {
	if src.Now == nil {
		src.Now = time.Now
	}
	if src.CacheTTL <= 0 {
		src.CacheTTL = 5 * time.Second
	}
	if src.WorkDir == "" {
		src.WorkDir, _ = os.Getwd()
	}
	return &Overview{src: src, sections: map[string]func() any{}}
}

// Register 注册一个只读分区（例如问答意图评测，由 U10 在启动时注册）。同名分区会被替换。
func (o *Overview) Register(name string, fn func() any) {
	o.sectionsMu.Lock()
	defer o.sectionsMu.Unlock()
	o.sections[name] = fn
}

// Collects 返回实际采集的次数（测试缓存用）。
func (o *Overview) Collects() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.collects
}

// Overview 返回看板；5 秒内的重复请求直接返回缓存。
func (o *Overview) Overview(ctx context.Context) (any, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.src.Now()
	if o.cached != nil && now.Sub(o.cachedAt) < o.src.CacheTTL {
		return o.cached, nil
	}
	out, err := o.collect(ctx, now)
	if err != nil {
		return nil, err
	}
	o.cached, o.cachedAt = out, now
	o.collects++
	return out, nil
}

// relPath 把绝对路径显示成相对工作目录的路径；不在工作目录下时只显示最后两级。
func (o *Overview) relPath(p string) string {
	if p == "" {
		return ""
	}
	if rel, err := filepath.Rel(o.src.WorkDir, p); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return filepath.Join(filepath.Base(filepath.Dir(p)), filepath.Base(p))
}

func (o *Overview) collect(ctx context.Context, now time.Time) (map[string]any, error) {
	s := o.src
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	out := map[string]any{
		"generated_at": now.UTC().Format(time.RFC3339),
		"server": map[string]any{
			"version": s.Version, "go_version": runtime.Version(), "started_at": s.StartedAt.UTC().Format(time.RFC3339),
			"uptime_seconds": int64(now.Sub(s.StartedAt).Seconds()), "goroutines": runtime.NumGoroutine(),
			"memory": map[string]any{"heap_alloc_bytes": mem.HeapAlloc, "heap_sys_bytes": mem.HeapSys, "sys_bytes": mem.Sys, "num_gc": mem.NumGC},
			"os":     runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(),
		},
		"services": map[string]any{
			"listen": s.Listen, "gateway": "POST /v1/chat/completions", "control_plane": "/jev/api/v1", "console": "/jev/",
			"bifrost_console": "/", "health": "/jev/healthz", "readiness": "/jev/readyz", "providers": s.Providers,
			"jev": map[string]any{"mode": s.JevMode, "host": s.JevBaseHost},
		},
		"settings": s.Settings,
		"security": s.Security,
	}
	concurrency := map[string]any{"per_key_limit": s.PerKeyLimit}
	if s.InFlight != nil {
		concurrency["gateway"] = s.InFlight(5)
	}
	if s.JevGuard != nil {
		concurrency["jev"] = s.JevGuard()
	} else {
		concurrency["jev"] = map[string]any{"state": "disabled"}
	}
	out["concurrency"] = concurrency

	if s.Store != nil {
		db, err := s.Store.Stats(ctx)
		if err != nil {
			return nil, err
		}
		out["database"] = map[string]any{"path": o.relPath(db.Path), "stats": db}
		hour, err := s.Store.Traffic(ctx, now.Add(-time.Hour), 60)
		if err != nil {
			return nil, err
		}
		day, err := s.Store.Traffic(ctx, now.Add(-24*time.Hour), 24*60)
		if err != nil {
			return nil, err
		}
		out["traffic"] = map[string]any{"last_hour": hour, "last_day": day}
	}
	jobs := map[string]any{}
	if s.Robot != nil {
		st, err := s.Robot(ctx)
		if err != nil {
			return nil, err
		}
		jobs["robot"] = st
	}
	if s.Reconciler != nil {
		last := s.Reconciler()
		if last.At.IsZero() {
			jobs["reconciler"] = map[string]any{"status": "not_run"}
		} else {
			jobs["reconciler"] = last
		}
	}
	out["jobs"] = jobs
	if s.Registry != nil {
		var ms []map[string]any
		for _, m := range s.Registry.Models() {
			ms = append(ms, map[string]any{"id": m.ID, "tier": m.Tier, "input_micro_usd_per_mtok": m.Price.InputMicroUSDPerMTok,
				"output_micro_usd_per_mtok": m.Price.OutputMicroUSDPerMTok, "context_window": m.ContextWindow,
				"supports": map[string]bool{"stream": m.Supports.Stream, "tools": m.Supports.Tools, "vision": m.Supports.Vision, "json": m.Supports.JSON}})
		}
		out["models"] = map[string]any{"enabled": ms, "disabled": nonNil(s.Registry.Disabled())}
	}
	evals := map[string]any{"routing": o.routingEval()}
	o.sectionsMu.Lock()
	names := make([]string, 0, len(o.sections))
	for name := range o.sections {
		names = append(names, name)
	}
	sort.Strings(names)
	fns := make([]func() any, len(names))
	for i, name := range names {
		fns[i] = o.sections[name]
	}
	o.sectionsMu.Unlock()
	for i, name := range names {
		evals[name] = fns[i]()
	}
	if _, ok := evals["support_intents"]; !ok {
		evals["support_intents"] = map[string]any{"status": "not_run"}
	}
	out["evals"] = evals
	return out, nil
}

// routingEvalDisclaimer 与路由评测报告的免责声明一致。
const routingEvalDisclaimer = "mock provider 结果，只证明工程行为，不代表回答质量。"

// routingEval 读取 jevctl eval 输出的 report.json，只取摘要；不存在时显示“未运行”并保留免责声明。
func (o *Overview) routingEval() map[string]any {
	path := o.src.EvalReportPath
	base := map[string]any{"report": o.relPath(path), "disclaimer": routingEvalDisclaimer}
	data, err := os.ReadFile(path)
	if path == "" || errors.Is(err, fs.ErrNotExist) {
		base["status"] = "not_run"
		return base
	}
	if err != nil {
		base["status"] = "unreadable"
		return base
	}
	var rep struct {
		Disclaimer  string    `json:"disclaimer"`
		GeneratedAt time.Time `json:"generated_at"`
		DatasetSize int       `json:"dataset_size"`
		Strategies  []struct {
			Strategy        string `json:"strategy"`
			Total           int    `json:"total"`
			Admitted        int    `json:"admitted"`
			Rejected        int    `json:"rejected"`
			Errors          int    `json:"errors"`
			Violations      int    `json:"violations"`
			Inconsistencies int    `json:"inconsistencies"`
			CostMicros      int64  `json:"cost_micros"`
		} `json:"strategies"`
		Invalid []string `json:"invalid"`
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		base["status"] = "unreadable"
		return base
	}
	base["status"] = "ok"
	if rep.Disclaimer != "" {
		base["disclaimer"] = rep.Disclaimer
	}
	base["generated_at"] = rep.GeneratedAt.UTC().Format(time.RFC3339)
	base["dataset_size"] = rep.DatasetSize
	base["strategies"] = rep.Strategies
	violations := 0
	for _, s := range rep.Strategies {
		violations += s.Violations
	}
	base["violations"] = violations
	// 评测空转的原因（评审 #3）：非空时看板提示这次结果不能作为证据。v0.3 之前的报告没有这个字段，按空处理。
	base["invalid"] = nonNil(rep.Invalid)
	return base
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}
