package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"jevrouting/internal/mockllm"
)

const EngEvaluatorVersion = "jevbench-eng-v1.0"

// EngConfig 配置工程压测。
type EngConfig struct {
	Target             string // "loopback" | "byok"（BaseURL 为空时生效，默认 loopback）
	BaseURL            string
	APIKey             string
	Protocol           string // "openai" | "anthropic"
	Strategies         []string
	Concurrencies      []int
	Rounds             int
	SamplesPerRound    int
	WarmupSamples      int
	MockTTFT           time.Duration
	MockStreamInterval time.Duration
	OpenLoopRPS        float64
	OpenLoopDuration   time.Duration
	OpenLoopMaxPending int
	CancelConcurrency  int
	HTTP               *http.Client
	ModelsPath         string
}

type benchTarget interface {
	Close()
	InFlight() int64
	HeldReservationsCount(context.Context) (int, error)
	VerifyDrifts(context.Context) (int, error)
	TargetBaseURL() string
	TargetAPIKey() string
}

// DefaultEngConfig 返回默认工程压测配置（可覆盖为小样本快速自检）。
func DefaultEngConfig() EngConfig {
	return EngConfig{
		Protocol:           mockllm.ProtocolOpenAI,
		Strategies:         []string{"fixed_cheap", "static", "jev"},
		Concurrencies:      []int{1, 5, 10},
		Rounds:             3,
		SamplesPerRound:    30,
		WarmupSamples:      3,
		MockTTFT:           20 * time.Millisecond,
		MockStreamInterval: 5 * time.Millisecond,
		OpenLoopRPS:        25,
		OpenLoopDuration:   1500 * time.Millisecond,
		OpenLoopMaxPending: 200,
		CancelConcurrency:  10,
	}
}

// LatencySummary 汇总一组延迟样本的分布（单位 ms）。
type LatencySummary struct {
	Count       int     `json:"count"`
	Exploratory bool    `json:"exploratory"` // 样本数 < 100 时自动标记为探索性
	MinMS       float64 `json:"min_ms"`
	P50MS       float64 `json:"p50_ms"`
	P95MS       float64 `json:"p95_ms"`
	P99MS       float64 `json:"p99_ms"`
	MaxMS       float64 `json:"max_ms"`
	MeanMS      float64 `json:"mean_ms"`
}

// StageLatencySummary 记录网关分阶段开销。
type StageLatencySummary struct {
	AuthMS  LatencySummary `json:"auth_ms"`
	RouteMS LatencySummary `json:"route_ms"`
	AdmitMS LatencySummary `json:"admit_ms"`
}

// RoundMetrics 记录单轮闭环压测结果（绝不跨轮平均 p99）。
type RoundMetrics struct {
	Round               int                 `json:"round"`
	Samples             int                 `json:"samples"`
	Exploratory         bool                `json:"exploratory"`
	WindowStart         time.Time           `json:"window_start"`
	WindowEnd           time.Time           `json:"window_end"`
	DurationMS          int64               `json:"duration_ms"`
	ProtocolSuccess     int                 `json:"protocol_success"`
	ProtocolSuccessRate float64             `json:"protocol_success_rate"`
	ThroughputRPS       float64             `json:"throughput_rps"`
	E2E                 LatencySummary      `json:"e2e"`
	TTFT                *LatencySummary     `json:"ttft,omitempty"` // 仅 SSE 流式且观测到首个非空内容 delta 时记录
	Stages              StageLatencySummary `json:"stages"`
}

// ClosedLoopCell 记录某个 (strategy, stream, concurrency) 单元的多轮结果与合并分布。
type ClosedLoopCell struct {
	Strategy      string          `json:"strategy"`
	Stream        bool            `json:"stream"`
	Concurrency   int             `json:"concurrency"`
	TotalSamples  int             `json:"total_samples"`
	Exploratory   bool            `json:"exploratory"`
	Rounds        []RoundMetrics  `json:"rounds"`
	PooledE2E     LatencySummary  `json:"pooled_e2e"`
	PooledTTFT    *LatencySummary `json:"pooled_ttft,omitempty"`
	PooledSuccess float64         `json:"pooled_protocol_success_rate"`
}

// OpenLoopResult 记录固定到达率（open-loop RPS）测试结果。
type OpenLoopResult struct {
	Strategy             string         `json:"strategy"`
	Stream               bool           `json:"stream"`
	TargetRPS            float64        `json:"target_rps"`
	DurationMS           int64          `json:"duration_ms"`
	ScheduledCount       int            `json:"scheduled_count"`
	LaunchedCount        int            `json:"launched_count"`
	DroppedCount         int            `json:"dropped_count"`
	CompletedCount       int            `json:"completed_count"`
	UnfinishedCount      int            `json:"unfinished_count"`
	ProtocolSuccessCount int            `json:"protocol_success_count"`
	AchievedRPS          float64        `json:"achieved_rps"`
	Exploratory          bool           `json:"exploratory"`
	E2E                  LatencySummary `json:"e2e"`
}

// StreamCancelResult 记录并发流式取消与资源释放检查结果。
type StreamCancelResult struct {
	Concurrency           int    `json:"concurrency"`
	CancelledCount        int    `json:"cancelled_count"`
	InFlightAfter         int64  `json:"in_flight_after"`
	GoroutinesBefore      int    `json:"goroutines_before"`
	GoroutinesAfter       int    `json:"goroutines_after"`
	GoroutineDelta        int    `json:"goroutine_delta"`
	HeapAllocBeforeBytes  uint64 `json:"heap_alloc_before_bytes"`
	HeapAllocAfterBytes   uint64 `json:"heap_alloc_after_bytes"`
	RSSBeforeBytes        int64  `json:"rss_before_bytes"`
	RSSAfterBytes         int64  `json:"rss_after_bytes"`
	HeldReservationsAfter int    `json:"held_reservations_after"`
	LedgerDrifts          int    `json:"ledger_drifts"`
	Passed                bool   `json:"passed"`
	Note                  string `json:"note,omitempty"`
}

// EngEnvMeta 记录运行环境与可复现元数据。
type EngEnvMeta struct {
	GitSHA               string  `json:"git_sha"`
	EvaluatorVersion     string  `json:"evaluator_version"`
	GoVersion            string  `json:"go_version"`
	OS                   string  `json:"os"`
	Arch                 string  `json:"arch"`
	NumCPU               int     `json:"num_cpu"`
	GOMAXPROCS           int     `json:"gomaxprocs"`
	TargetMode           string  `json:"target_mode"` // "builtin_loopback" | "external_base"
	Protocol             string  `json:"protocol"`
	MockTTFTMS           float64 `json:"mock_ttft_ms"`
	MockStreamIntervalMS float64 `json:"mock_stream_interval_ms"`
}

// EngReport 是完整的工程压测报告。
type EngReport struct {
	GeneratedAt  time.Time           `json:"generated_at"`
	Environment  EngEnvMeta          `json:"environment"`
	ClosedLoop   []ClosedLoopCell    `json:"closed_loop"`
	OpenLoop     []OpenLoopResult    `json:"open_loop"`
	StreamCancel *StreamCancelResult `json:"stream_cancel,omitempty"`
	Limitations  []string            `json:"limitations"`
}

type sampleResult struct {
	ok      bool
	e2eMS   float64
	ttftMS  float64
	hasTTFT bool
	authMS  float64
	routeMS float64
	admitMS float64
}

// RunEngBench 执行工程基准压测；当 cfg.BaseURL 为空时自动启动内置可复现闭环网关。
func RunEngBench(ctx context.Context, cfg EngConfig) (*EngReport, error) {
	if cfg.Protocol == "" {
		cfg.Protocol = mockllm.ProtocolOpenAI
	}
	if len(cfg.Strategies) == 0 {
		cfg.Strategies = []string{"fixed_cheap", "static", "jev"}
	}
	if len(cfg.Concurrencies) == 0 {
		cfg.Concurrencies = []int{1, 5, 10}
	}
	if cfg.Rounds <= 0 {
		cfg.Rounds = 3
	}
	if cfg.SamplesPerRound <= 0 {
		cfg.SamplesPerRound = 30
	}
	if cfg.OpenLoopMaxPending <= 0 {
		cfg.OpenLoopMaxPending = 200
	}

	var gw benchTarget
	targetMode := "external_base"
	if cfg.BaseURL == "" {
		opts := LoopbackOptions{
			MockDefaultLatency: cfg.MockTTFT,
			MockStreamInterval: cfg.MockStreamInterval,
			ModelsPath:         cfg.ModelsPath,
		}
		var err error
		if strings.EqualFold(cfg.Target, "byok") {
			if cfg.Protocol == mockllm.ProtocolAnthropic {
				return nil, fmt.Errorf("builtin byok target exposes OpenAI chat completions (/v1/chat/completions) only; use -protocol openai")
			}
			gw, err = StartByokLoopbackGateway(opts)
			targetMode = "builtin_byok"
		} else {
			gw, err = StartLoopbackGateway(opts)
			targetMode = "builtin_loopback"
		}
		if err != nil {
			return nil, err
		}
		defer gw.Close()
		cfg.BaseURL = gw.TargetBaseURL()
		cfg.APIKey = gw.TargetAPIKey()
	}

	cli := cfg.HTTP
	if cli == nil {
		cli = &http.Client{
			Timeout: 60 * time.Second,
			Transport: &http.Transport{
				Proxy:               nil,
				MaxIdleConnsPerHost: 128,
			},
		}
	}

	rep := &EngReport{
		GeneratedAt: time.Now().UTC(),
		Environment: EngEnvMeta{
			GitSHA:               currentGitSHA(),
			EvaluatorVersion:     EngEvaluatorVersion,
			GoVersion:            runtime.Version(),
			OS:                   runtime.GOOS,
			Arch:                 runtime.GOARCH,
			NumCPU:               runtime.NumCPU(),
			GOMAXPROCS:           runtime.GOMAXPROCS(0),
			TargetMode:           targetMode,
			Protocol:             cfg.Protocol,
			MockTTFTMS:           float64(cfg.MockTTFT.Microseconds()) / 1000.0,
			MockStreamIntervalMS: float64(cfg.MockStreamInterval.Microseconds()) / 1000.0,
		},
		Limitations: []string{
			"本报告基于本地回环链路与统一配置延迟的 mockllm 生成，仅证明网关鉴权、路由、账本与协议封装的工程开销，不代表真实外部云 API 网络延迟或生成质量。",
			"任一轮或合并样本数 < 100 时已自动标注 exploratory=true（探索性数据），且绝不对多轮 p99 取算术平均。",
			"SSE 首字延迟（TTFT）严格从请求发起起算，直至收到首个非空 content/text_delta 为止，不把 HTTP 响应头、空 role delta 或 ping 心跳计为首 token。",
		},
	}

	// 1. 闭环并发压测：strategy × stream(false, true) × concurrency
	for _, strategy := range cfg.Strategies {
		for _, stream := range []bool{false, true} {
			for _, conc := range cfg.Concurrencies {
				// 预热
				for w := 0; w < cfg.WarmupSamples; w++ {
					_ = sendBenchRequest(ctx, cli, cfg.BaseURL, cfg.APIKey, cfg.Protocol, strategy, stream, w)
				}
				cell := ClosedLoopCell{
					Strategy:    strategy,
					Stream:      stream,
					Concurrency: conc,
				}
				var pooledE2E, pooledTTFT []float64
				pooledOK := 0
				for round := 1; round <= cfg.Rounds; round++ {
					rm, samples := runClosedLoopRound(ctx, cli, cfg, strategy, stream, conc, round)
					cell.Rounds = append(cell.Rounds, rm)
					cell.TotalSamples += rm.Samples
					pooledOK += rm.ProtocolSuccess
					for _, s := range samples {
						pooledE2E = append(pooledE2E, s.e2eMS)
						if s.hasTTFT {
							pooledTTFT = append(pooledTTFT, s.ttftMS)
						}
					}
				}
				cell.Exploratory = cell.TotalSamples < 100
				cell.PooledE2E = summarizeLatencies(pooledE2E)
				if len(pooledTTFT) > 0 {
					tSum := summarizeLatencies(pooledTTFT)
					cell.PooledTTFT = &tSum
				}
				if cell.TotalSamples > 0 {
					cell.PooledSuccess = float64(pooledOK) / float64(cell.TotalSamples)
				}
				rep.ClosedLoop = append(rep.ClosedLoop, cell)
			}
		}
	}

	// 2. 固定到达率（open-loop RPS）压测
	if cfg.OpenLoopRPS > 0 && cfg.OpenLoopDuration > 0 {
		for _, strategy := range cfg.Strategies {
			ol := runOpenLoop(ctx, cli, cfg, strategy, true)
			rep.OpenLoop = append(rep.OpenLoop, ol)
		}
	}

	// 3. 并发流式取消与资源释放测试
	if cfg.CancelConcurrency > 0 {
		sc := runStreamCancelCheck(ctx, cli, cfg, gw)
		rep.StreamCancel = &sc
	}

	return rep, nil
}

func runClosedLoopRound(ctx context.Context, cli *http.Client, cfg EngConfig, strategy string, stream bool, conc, round int) (RoundMetrics, []sampleResult) {
	samples := make([]sampleResult, cfg.SamplesPerRound)
	var next atomic.Int64
	winStart := time.Now()
	var wg sync.WaitGroup
	wg.Add(conc)
	for w := 0; w < conc; w++ {
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= cfg.SamplesPerRound {
					return
				}
				samples[idx] = sendBenchRequest(ctx, cli, cfg.BaseURL, cfg.APIKey, cfg.Protocol, strategy, stream, idx)
			}
		}()
	}
	wg.Wait()
	winEnd := time.Now()
	dur := winEnd.Sub(winStart)
	durMS := dur.Milliseconds()

	var e2es, ttfts, auths, routes, admits []float64
	okCount := 0
	for _, s := range samples {
		if s.ok {
			okCount++
		}
		e2es = append(e2es, s.e2eMS)
		if s.hasTTFT {
			ttfts = append(ttfts, s.ttftMS)
		}
		auths = append(auths, s.authMS)
		routes = append(routes, s.routeMS)
		admits = append(admits, s.admitMS)
	}
	rm := RoundMetrics{
		Round:           round,
		Samples:         len(samples),
		Exploratory:     len(samples) < 100,
		WindowStart:     winStart.UTC(),
		WindowEnd:       winEnd.UTC(),
		DurationMS:      durMS,
		ProtocolSuccess: okCount,
		E2E:             summarizeLatencies(e2es),
		Stages: StageLatencySummary{
			AuthMS:  summarizeLatencies(auths),
			RouteMS: summarizeLatencies(routes),
			AdmitMS: summarizeLatencies(admits),
		},
	}
	if len(samples) > 0 {
		rm.ProtocolSuccessRate = float64(okCount) / float64(len(samples))
	}
	if dur > 0 {
		rm.ThroughputRPS = float64(len(samples)) / dur.Seconds()
	}
	if len(ttfts) > 0 {
		tSum := summarizeLatencies(ttfts)
		rm.TTFT = &tSum
	}
	return rm, samples
}

func runOpenLoop(ctx context.Context, cli *http.Client, cfg EngConfig, strategy string, stream bool) OpenLoopResult {
	interval := time.Duration(float64(time.Second) / cfg.OpenLoopRPS)
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	scheduled := int(cfg.OpenLoopDuration / interval)
	if scheduled < 1 {
		scheduled = 1
	}

	var launched, dropped, completed, okCount atomic.Int64
	var pending atomic.Int64
	var mu sync.Mutex
	var e2es []float64

	windowCtx, cancelWindow := context.WithTimeout(ctx, cfg.OpenLoopDuration+2*time.Second)
	defer cancelWindow()

	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < scheduled; i++ {
		targetAt := start.Add(time.Duration(i) * interval)
		if wait := time.Until(targetAt); wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				goto doneDispatch
			case <-t.C:
			}
		}
		if int(pending.Load()) >= cfg.OpenLoopMaxPending {
			dropped.Add(1)
			continue
		}
		launched.Add(1)
		pending.Add(1)
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			defer pending.Add(-1)
			res := sendBenchRequest(windowCtx, cli, cfg.BaseURL, cfg.APIKey, cfg.Protocol, strategy, stream, idx)
			if windowCtx.Err() == nil {
				completed.Add(1)
				if res.ok {
					okCount.Add(1)
				}
				mu.Lock()
				e2es = append(e2es, res.e2eMS)
				mu.Unlock()
			}
		}(i)
	}
doneDispatch:
	// 等待到达窗口结束再统计未完成数，避免提前无限阻塞。
	waitEnd := start.Add(cfg.OpenLoopDuration + 1500*time.Millisecond)
	doneCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(max(0, time.Until(waitEnd))):
	}
	elapsed := time.Since(start)
	cancelWindow()
	<-doneCh

	comp := int(completed.Load())
	lch := int(launched.Load())
	return OpenLoopResult{
		Strategy:             strategy,
		Stream:               stream,
		TargetRPS:            cfg.OpenLoopRPS,
		DurationMS:           elapsed.Milliseconds(),
		ScheduledCount:       scheduled,
		LaunchedCount:        lch,
		DroppedCount:         int(dropped.Load()),
		CompletedCount:       comp,
		UnfinishedCount:      max(0, lch-comp),
		ProtocolSuccessCount: int(okCount.Load()),
		AchievedRPS:          float64(comp) / maxFloat(elapsed.Seconds(), 0.001),
		Exploratory:          comp < 100,
		E2E:                  summarizeLatencies(e2es),
	}
}

func runStreamCancelCheck(ctx context.Context, cli *http.Client, cfg EngConfig, gw benchTarget) StreamCancelResult {
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	rssBefore := currentRSSBytes()
	gBefore := runtime.NumGoroutine()

	n := cfg.CancelConcurrency
	var cancelledCount atomic.Int64
	var readyWG, doneWG sync.WaitGroup
	readyWG.Add(n)
	doneWG.Add(n)

	cancels := make([]context.CancelFunc, n)
	for i := 0; i < n; i++ {
		rCtx, rCancel := context.WithCancel(ctx)
		cancels[i] = rCancel
		go func(idx int, cctx context.Context) {
			defer doneWG.Done()
			bodyMap := benchPromptBody(cfg.Protocol, "Explain distributed ledger settlement in detail. [[mock:tokens=400]]", true)
			b, _ := json.Marshal(bodyMap)
			path := "/v1/chat/completions"
			if cfg.Protocol == mockllm.ProtocolAnthropic {
				path = "/v1/messages"
			}
			req, _ := http.NewRequestWithContext(cctx, http.MethodPost, cfg.BaseURL+path, bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			if cfg.Protocol == mockllm.ProtocolAnthropic {
				req.Header.Set("x-api-key", cfg.APIKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
			}
			req.Header.Set("x-jev-strategy", "jev")

			resp, err := cli.Do(req)
			if err != nil {
				readyWG.Done()
				return
			}
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			signaled := false
			for sc.Scan() {
				line := sc.Text()
				if strings.HasPrefix(line, "data: ") && hasNonEmptySSEContent(cfg.Protocol, strings.TrimPrefix(line, "data: ")) {
					if !signaled {
						signaled = true
						readyWG.Done()
					}
				}
			}
			if !signaled {
				readyWG.Done()
			}
			if cctx.Err() != nil {
				cancelledCount.Add(1)
			}
		}(i, rCtx)
	}

	// 等全部并发流至少收到首个非空内容 token 后，同时取消全部客户端流。
	readyWG.Wait()
	for _, c := range cancels {
		c()
	}
	doneWG.Wait()

	// 等待网关侧异步清理与结算完成。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if gw == nil {
			break
		}
		held, _ := gw.HeldReservationsCount(ctx)
		if gw.InFlight() == 0 && held == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	runtime.GC()
	var inFlightAfter int64
	var heldAfter, drifts int
	var heldErr, verifyErr error
	if gw != nil {
		inFlightAfter = gw.InFlight()
		heldAfter, heldErr = gw.HeldReservationsCount(ctx)
		drifts, verifyErr = gw.VerifyDrifts(ctx)
	}
	runtime.ReadMemStats(&mAfter)
	rssAfter := currentRSSBytes()
	gAfter := runtime.NumGoroutine()

	cancelled := int(cancelledCount.Load())
	var notes []string
	if cancelled != n {
		notes = append(notes, fmt.Sprintf("cancelled=%d want=%d", cancelled, n))
	}
	if heldErr != nil {
		notes = append(notes, fmt.Sprintf("held_check_err=%v", heldErr))
	}
	if verifyErr != nil {
		notes = append(notes, fmt.Sprintf("ledger_verify_err=%v", verifyErr))
	}
	passed := inFlightAfter == 0 && heldErr == nil && heldAfter == 0 && verifyErr == nil && drifts == 0 && cancelled == n

	return StreamCancelResult{
		Concurrency:           n,
		CancelledCount:        cancelled,
		InFlightAfter:         inFlightAfter,
		GoroutinesBefore:      gBefore,
		GoroutinesAfter:       gAfter,
		GoroutineDelta:        gAfter - gBefore,
		HeapAllocBeforeBytes:  mBefore.HeapAlloc,
		HeapAllocAfterBytes:   mAfter.HeapAlloc,
		RSSBeforeBytes:        rssBefore,
		RSSAfterBytes:         rssAfter,
		HeldReservationsAfter: heldAfter,
		LedgerDrifts:          drifts,
		Passed:                passed,
		Note:                  strings.Join(notes, "; "),
	}
}

func sendBenchRequest(ctx context.Context, cli *http.Client, baseURL, apiKey, protocol, strategy string, stream bool, idx int) sampleResult {
	prompts := []string{
		"你好，早上好！",
		"什么是 HTTP 状态码 404？",
		"请总结这段话：本周完成了支付网关联调。",
		"从下面文本提取邮箱：ops@example.com",
		"写一个 SQL 查询：select * from orders limit 5",
		"请证明：任意两个连续整数的乘积是偶数。",
	}
	prompt := prompts[idx%len(prompts)] + " [[mock:tokens=8]]"
	body := benchPromptBody(protocol, prompt, stream)
	b, _ := json.Marshal(body)
	path := "/v1/chat/completions"
	if protocol == mockllm.ProtocolAnthropic {
		path = "/v1/messages"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, bytes.NewReader(b))
	if err != nil {
		return sampleResult{}
	}
	req.Header.Set("Content-Type", "application/json")
	if protocol == mockllm.ProtocolAnthropic {
		req.Header.Set("x-api-key", apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if strategy != "" {
		req.Header.Set("x-jev-strategy", strategy)
	}

	start := time.Now()
	resp, err := cli.Do(req)
	if err != nil {
		return sampleResult{e2eMS: float64(time.Since(start).Microseconds()) / 1000.0}
	}
	defer resp.Body.Close()

	authMS, _ := strconv.ParseFloat(resp.Header.Get("X-Jev-Auth-Ms"), 64)
	routeMS, _ := strconv.ParseFloat(resp.Header.Get("X-Jev-Route-Ms"), 64)
	admitMS, _ := strconv.ParseFloat(resp.Header.Get("X-Jev-Admit-Ms"), 64)

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return sampleResult{
			e2eMS:   float64(time.Since(start).Microseconds()) / 1000.0,
			authMS:  authMS,
			routeMS: routeMS,
			admitMS: admitMS,
		}
	}

	if !stream {
		raw, err := io.ReadAll(resp.Body)
		e2e := float64(time.Since(start).Microseconds()) / 1000.0
		ok := err == nil && verifyNonStreamProtocol(protocol, raw)
		return sampleResult{
			ok:      ok,
			e2eMS:   e2e,
			authMS:  authMS,
			routeMS: routeMS,
			admitMS: admitMS,
		}
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	var ttftMS float64
	var hasTTFT, sawTerminal, sawError bool
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: error") {
			sawError = true
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			sawTerminal = true
			continue
		}
		if !hasTTFT && hasNonEmptySSEContent(protocol, data) {
			ttftMS = float64(time.Since(start).Microseconds()) / 1000.0
			hasTTFT = true
		}
		var obj map[string]any
		if json.Unmarshal([]byte(data), &obj) == nil {
			if t, _ := obj["type"].(string); t == "message_stop" {
				sawTerminal = true
			} else if t == "error" {
				sawError = true
			}
			if _, hasErr := obj["error"]; hasErr {
				sawError = true
			}
		}
	}
	e2e := float64(time.Since(start).Microseconds()) / 1000.0
	ok := sc.Err() == nil && hasTTFT && sawTerminal && !sawError
	return sampleResult{
		ok:      ok,
		e2eMS:   e2e,
		ttftMS:  ttftMS,
		hasTTFT: hasTTFT,
		authMS:  authMS,
		routeMS: routeMS,
		admitMS: admitMS,
	}
}

func benchPromptBody(protocol, prompt string, stream bool) map[string]any {
	if protocol == mockllm.ProtocolAnthropic {
		return map[string]any{
			"model":      "auto",
			"max_tokens": 128,
			"stream":     stream,
			"messages":   []any{map[string]any{"role": "user", "content": prompt}},
		}
	}
	return map[string]any{
		"model":      "auto",
		"max_tokens": 128,
		"stream":     stream,
		"messages":   []any{map[string]any{"role": "user", "content": prompt}},
	}
}

func verifyNonStreamProtocol(protocol string, body []byte) bool {
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	if protocol == mockllm.ProtocolAnthropic {
		sr, _ := obj["stop_reason"].(string)
		blocks, _ := obj["content"].([]any)
		if sr == "" || len(blocks) == 0 {
			return false
		}
		b0, _ := blocks[0].(map[string]any)
		txt, _ := b0["text"].(string)
		return txt != ""
	}
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return false
	}
	c0, _ := choices[0].(map[string]any)
	fr, _ := c0["finish_reason"].(string)
	msg, _ := c0["message"].(map[string]any)
	txt, _ := msg["content"].(string)
	return fr != "" && txt != ""
}

// hasNonEmptySSEContent 仅当 SSE 帧包含非空内容文本时返回 true，
// 严格排除 ping 心跳、空 role delta、content_block_start 等非首字事件。
func hasNonEmptySSEContent(protocol, data string) bool {
	if data == "" || data == "[DONE]" {
		return false
	}
	var obj map[string]any
	if json.Unmarshal([]byte(data), &obj) != nil {
		return false
	}
	if protocol == mockllm.ProtocolAnthropic {
		if t, _ := obj["type"].(string); t != "content_block_delta" {
			return false
		}
		delta, _ := obj["delta"].(map[string]any)
		txt, _ := delta["text"].(string)
		return txt != ""
	}
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return false
	}
	c0, _ := choices[0].(map[string]any)
	delta, _ := c0["delta"].(map[string]any)
	txt, _ := delta["content"].(string)
	return txt != ""
}

func summarizeLatencies(vals []float64) LatencySummary {
	if len(vals) == 0 {
		return LatencySummary{Exploratory: true}
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	sum := 0.0
	for _, v := range cp {
		sum += v
	}
	return LatencySummary{
		Count:       len(cp),
		Exploratory: len(cp) < 100,
		MinMS:       round3(cp[0]),
		P50MS:       round3(pctFloat(cp, 0.50)),
		P95MS:       round3(pctFloat(cp, 0.95)),
		P99MS:       round3(pctFloat(cp, 0.99)),
		MaxMS:       round3(cp[len(cp)-1]),
		MeanMS:      round3(sum / float64(len(cp))),
	}
}

func pctFloat(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1)*p + 0.5)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func currentRSSBytes() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return ru.Maxrss
	}
	return ru.Maxrss * 1024
}

func currentGitSHA() string {
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

// Markdown 将工程压测报告渲染为可读的简体中文 Markdown。
func (r *EngReport) Markdown() string {
	var b strings.Builder
	b.WriteString("# jev-routing 工程基准压测报告\n\n")
	fmt.Fprintf(&b, "- 生成时间：%s\n", r.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- Git SHA：`%s` | 评测器版本：`%s`\n", r.Environment.GitSHA, r.Environment.EvaluatorVersion)
	fmt.Fprintf(&b, "- 运行环境：%s/%s，%s，CPU=%d，GOMAXPROCS=%d\n", r.Environment.OS, r.Environment.Arch, r.Environment.GoVersion, r.Environment.NumCPU, r.Environment.GOMAXPROCS)
	fmt.Fprintf(&b, "- 目标模式：`%s` | 协议：`%s` | 统一模拟首包延迟：`%.1f ms`，流式间隔：`%.1f ms`\n\n",
		r.Environment.TargetMode, r.Environment.Protocol, r.Environment.MockTTFTMS, r.Environment.MockStreamIntervalMS)

	b.WriteString("## 1. 闭环并发压测（按策略 × 流式 × 并发度；各轮独立展示，不跨轮平均 p99）\n\n")
	b.WriteString("| 策略 | 模式 | 并发 | 总样本 | 标注 | 协议终态成功率 | 合并 E2E p50 / p95 / p99 (ms) | 合并 TTFT p50 / p95 (ms) | 各轮 E2E p99 (ms) |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|\n")
	for _, c := range r.ClosedLoop {
		mode := "non-stream"
		if c.Stream {
			mode = "SSE"
		}
		tag := "正式"
		if c.Exploratory {
			tag = "探索性 (n<100)"
		}
		ttftStr := "—"
		if c.PooledTTFT != nil {
			ttftStr = fmt.Sprintf("%.2f / %.2f", c.PooledTTFT.P50MS, c.PooledTTFT.P95MS)
		}
		var roundP99 []string
		for _, rd := range c.Rounds {
			roundP99 = append(roundP99, fmt.Sprintf("R%d:%.2f", rd.Round, rd.E2E.P99MS))
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %s | %.1f%% | %.2f / %.2f / %.2f | %s | %s |\n",
			c.Strategy, mode, c.Concurrency, c.TotalSamples, tag, c.PooledSuccess*100,
			c.PooledE2E.P50MS, c.PooledE2E.P95MS, c.PooledE2E.P99MS, ttftStr, strings.Join(roundP99, ", "))
	}

	b.WriteString("\n### 分阶段网关开销明细（每细胞末轮 p50 / p95 ms）\n\n")
	b.WriteString("| 策略 | 模式 | 并发 | auth p50/p95 | route p50/p95 | admit p50/p95 |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	for _, c := range r.ClosedLoop {
		if len(c.Rounds) == 0 {
			continue
		}
		last := c.Rounds[len(c.Rounds)-1]
		mode := "non-stream"
		if c.Stream {
			mode = "SSE"
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %.3f / %.3f | %.3f / %.3f | %.3f / %.3f |\n",
			c.Strategy, mode, c.Concurrency,
			last.Stages.AuthMS.P50MS, last.Stages.AuthMS.P95MS,
			last.Stages.RouteMS.P50MS, last.Stages.RouteMS.P95MS,
			last.Stages.AdmitMS.P50MS, last.Stages.AdmitMS.P95MS)
	}

	if len(r.OpenLoop) > 0 {
		b.WriteString("\n## 2. 固定到达率（Open-Loop RPS）压测\n\n")
		b.WriteString("| 策略 | 目标 RPS | 计划数 | 实际发起 | 漏发 | 未完成 | 协议成功 | 实测 RPS | E2E p50 / p95 / p99 (ms) | 标注 |\n")
		b.WriteString("|---|---|---|---|---|---|---|---|---|---|\n")
		for _, o := range r.OpenLoop {
			tag := "正式"
			if o.Exploratory {
				tag = "探索性 (n<100)"
			}
			fmt.Fprintf(&b, "| %s | %.1f | %d | %d | %d | %d | %d | %.2f | %.2f / %.2f / %.2f | %s |\n",
				o.Strategy, o.TargetRPS, o.ScheduledCount, o.LaunchedCount, o.DroppedCount, o.UnfinishedCount,
				o.ProtocolSuccessCount, o.AchievedRPS, o.E2E.P50MS, o.E2E.P95MS, o.E2E.P99MS, tag)
		}
	}

	if r.StreamCancel != nil {
		sc := r.StreamCancel
		b.WriteString("\n## 3. 并发流式取消与资源释放检查\n\n")
		fmt.Fprintf(&b, "- 并发数：%d，观测取消完成：%d\n", sc.Concurrency, sc.CancelledCount)
		fmt.Fprintf(&b, "- 结束后在途请求数（in_flight）：`%d`\n", sc.InFlightAfter)
		fmt.Fprintf(&b, "- Goroutine 变化：%d → %d（净增 `%+d`）\n", sc.GoroutinesBefore, sc.GoroutinesAfter, sc.GoroutineDelta)
		fmt.Fprintf(&b, "- 堆内存变化：%d → %d bytes；RSS：%d → %d bytes\n", sc.HeapAllocBeforeBytes, sc.HeapAllocAfterBytes, sc.RSSBeforeBytes, sc.RSSAfterBytes)
		fmt.Fprintf(&b, "- 账本卡死 `held` 预留数：`%d`，账本对账漂移：`%d`\n", sc.HeldReservationsAfter, sc.LedgerDrifts)
		fmt.Fprintf(&b, "- 检查结果：**%v**\n", sc.Passed)
	}

	b.WriteString("\n## 4. 局限性说明\n\n")
	for _, l := range r.Limitations {
		fmt.Fprintf(&b, "- %s\n", l)
	}
	return b.String()
}
