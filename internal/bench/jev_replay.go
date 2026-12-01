package bench

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"jevrouting/internal/config"
	"jevrouting/internal/eval"
	"jevrouting/internal/jev"
	"jevrouting/internal/pricing"
)

// JevReplayEntry 保存单条样本经真实 TypeSafe Jev 分类的原始响应（不含用户私钥或私有端点）。
type JevReplayEntry struct {
	ItemID       string     `json:"item_id"`
	PromptSHA256 string     `json:"prompt_sha256"`
	Result       jev.Result `json:"result"`
}

// JevReplayFile 保存完整数据集的真实 Jev 分类录制结果，供无网/零成本可复现重放。
type JevReplayFile struct {
	Version                string                    `json:"version"`
	RecordedAt             time.Time                 `json:"recorded_at"`
	JevModel               string                    `json:"jev_model"`
	ItemCount              int                       `json:"item_count"`
	TotalInputTokens       int64                     `json:"total_input_tokens"`
	TotalRoutingCostMicros int64                     `json:"total_routing_cost_micros"`
	Entries                map[string]JevReplayEntry `json:"entries"`
}

// PromptKey 返回标准化 prompt 文本的 SHA-256 十六进制摘要，作为重放查找键。
func PromptKey(prompt string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(prompt)))
	return hex.EncodeToString(sum[:])
}

// ReplayClassifier 基于已录制的真实 Jev 响应实现 jev.Classifier，不发起外部网络请求。
type ReplayClassifier struct {
	entries map[string]JevReplayEntry
}

// NewReplayClassifier 构造离线重放分类器。
func NewReplayClassifier(f *JevReplayFile) *ReplayClassifier {
	cp := make(map[string]JevReplayEntry)
	if f != nil {
		for k, v := range f.Entries {
			cp[k] = cloneReplayEntry(v)
		}
	}
	return &ReplayClassifier{entries: cp}
}

// Classify 查找并返回对应输入文本的真实 Jev 分类拷贝。
func (r *ReplayClassifier) Classify(_ context.Context, in jev.Input) (*jev.Result, error) {
	if r == nil || len(r.entries) == 0 {
		return nil, &jev.Error{Kind: jev.KindInvalidResponse, Detail: "jev replay fixture is empty"}
	}
	key := PromptKey(in.LastUserMessage)
	entry, ok := r.entries[key]
	if !ok {
		return nil, &jev.Error{Kind: jev.KindInvalidResponse, Detail: fmt.Sprintf("jev replay entry missing for prompt_sha256=%s", key[:12])}
	}
	res := cloneReplayEntry(entry).Result
	res.Mode = "real"
	res.ContentSent = true
	return &res, nil
}

// LoadJevReplayFile 读取并校验真实 Jev 重放基准文件。
func LoadJevReplayFile(path string) (*JevReplayFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read jev replay file %q: %w", path, err)
	}
	var f JevReplayFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("decode jev replay file %q: %w", path, err)
	}
	if len(f.Entries) == 0 {
		return nil, fmt.Errorf("jev replay file %q has no entries", path)
	}
	return &f, nil
}

// SaveJevReplayFile 重新汇总 token 与路由费统计并原子写入 JSON 基准文件。
func SaveJevReplayFile(path string, f *JevReplayFile) error {
	if f == nil {
		return fmt.Errorf("nil replay file")
	}
	if f.Entries == nil {
		f.Entries = map[string]JevReplayEntry{}
	}
	jevPrice := pricing.Price{InputMicroUSDPerMTok: config.Defaults().Jev.InputMicroUSDPerMTok}
	var totalIn, totalCost int64
	for _, e := range f.Entries {
		totalIn += e.Result.Usage.InputTokens
		totalCost += pricing.WorstCaseMicros(jevPrice, e.Result.Usage.InputTokens, 0)
	}
	f.ItemCount = len(f.Entries)
	f.TotalInputTokens = totalIn
	f.TotalRoutingCostMicros = totalCost

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "jev-replay-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// RecordRealJevFixture 使用授权的真实 TypeSafe Jev API Key 对独立数据集做断点续录，
// 强制限制单次累计路由开销不超过 min(budget_usd, $0.05)。
func RecordRealJevFixture(ctx context.Context, bizPath, ifePath string, rv *config.RealVerifyConfig, outPath string) (*JevReplayFile, error) {
	if rv == nil || !rv.AuthorizeRealSpend {
		return nil, fmt.Errorf("refusing real jev call: authorize_real_spend must be true")
	}
	if !rv.Jev.Enabled || strings.TrimSpace(rv.Jev.APIKey) == "" {
		return nil, fmt.Errorf("refusing real jev call: jev.enabled and jev.api_key are required")
	}
	bf, err := os.Open(bizPath)
	if err != nil {
		return nil, fmt.Errorf("open business dataset: %w", err)
	}
	bizAll, err := eval.LoadBusinessDataset(bf)
	_ = bf.Close()
	if err != nil {
		return nil, err
	}
	iff, err := os.Open(ifePath)
	if err != nil {
		return nil, fmt.Errorf("open ifeval dataset: %w", err)
	}
	ifeAll, err := eval.LoadIFEvalDataset(iff)
	_ = iff.Close()
	if err != nil {
		return nil, err
	}

	allowlist := append([]string{}, config.Defaults().Jev.HostAllowlist...)
	if u, err := url.Parse(rv.Jev.BaseURL); err == nil {
		host := strings.TrimSpace(u.Hostname())
		if host != "" && !containsFold(allowlist, host) {
			allowlist = append(allowlist, host)
		}
	}
	deadline := rv.Jev.Deadline.D()
	if deadline < 5*time.Second {
		deadline = 5 * time.Second
	}
	httpCls, err := jev.NewHTTP(jev.HTTPConfig{
		BaseURL:       rv.Jev.BaseURL,
		APIKey:        rv.Jev.APIKey,
		Model:         rv.Jev.Model,
		Deadline:      deadline,
		MaxStateChars: config.Defaults().Jev.MaxStateChars,
		HostAllowlist: allowlist,
	})
	if err != nil {
		return nil, fmt.Errorf("init real jev http client: %w", err)
	}

	maxBudgetMicros := int64(rv.BudgetUSD * 1e6)
	if maxBudgetMicros <= 0 || maxBudgetMicros > 50_000 {
		maxBudgetMicros = 50_000
	}

	fixture := &JevReplayFile{
		Version:  "jev-real-replay-v1",
		JevModel: rv.Jev.Model,
		Entries:  map[string]JevReplayEntry{},
	}
	if _, statErr := os.Stat(outPath); statErr == nil {
		existing, loadErr := LoadJevReplayFile(outPath)
		if loadErr != nil {
			return nil, fmt.Errorf("load existing replay fixture %q: %w", outPath, loadErr)
		}
		if len(existing.Entries) > 0 {
			fixture.Entries = existing.Entries
		}
	}
	fixture.RecordedAt = time.Now().UTC()

	type todoItem struct {
		id     string
		prompt string
		key    string
	}
	var queue []todoItem
	seenKeys := map[string]bool{}
	addItem := func(id, prompt string) {
		k := PromptKey(prompt)
		if seenKeys[k] {
			return
		}
		seenKeys[k] = true
		if _, ok := fixture.Entries[k]; ok {
			return
		}
		queue = append(queue, todoItem{id: id, prompt: prompt, key: k})
	}
	for _, it := range bizAll {
		addItem(it.ID, it.Prompt)
	}
	for _, it := range ifeAll {
		addItem(it.ID, it.Prompt)
	}

	jevPrice := pricing.Price{InputMicroUSDPerMTok: config.Defaults().Jev.InputMicroUSDPerMTok}
	var spentMicros int64
	for _, e := range fixture.Entries {
		spentMicros += pricing.WorstCaseMicros(jevPrice, e.Result.Usage.InputTokens, 0)
	}
	if spentMicros > maxBudgetMicros {
		return nil, fmt.Errorf("existing replay fixture spend %d micro-USD exceeds cap %d", spentMicros, maxBudgetMicros)
	}

	if len(queue) > 0 {
		var mu sync.Mutex
		var firstErr error
		idx := 0
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		const workers = 3
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					mu.Lock()
					if firstErr != nil || idx >= len(queue) {
						mu.Unlock()
						return
					}
					if spentMicros >= maxBudgetMicros {
						firstErr = fmt.Errorf("real jev budget cap reached: %d >= %d micro-USD", spentMicros, maxBudgetMicros)
						cancel()
						mu.Unlock()
						return
					}
					item := queue[idx]
					idx++
					mu.Unlock()

					res, err := classifyWithRetry(workCtx, httpCls, item.prompt)
					if err != nil {
						mu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("classify item %s: %w", item.id, err)
							cancel()
						}
						mu.Unlock()
						return
					}
					cost := pricing.WorstCaseMicros(jevPrice, res.Usage.InputTokens, 0)

					mu.Lock()
					spentMicros += cost
					fixture.Entries[item.key] = JevReplayEntry{
						ItemID:       item.id,
						PromptSHA256: item.key,
						Result:       *res,
					}
					overBudget := spentMicros > maxBudgetMicros
					if overBudget && firstErr == nil {
						firstErr = fmt.Errorf("real jev cumulative spend %d exceeded cap %d micro-USD", spentMicros, maxBudgetMicros)
						cancel()
					}
					mu.Unlock()
					if overBudget {
						return
					}
				}
			}()
		}
		wg.Wait()
		// 即使中途因配额或瞬态失败中止，仍把已成功响应落盘以便断点续录。
		if len(fixture.Entries) > 0 {
			_ = SaveJevReplayFile(outPath, fixture)
		}
		if firstErr != nil {
			return nil, firstErr
		}
	}

	if err := SaveJevReplayFile(outPath, fixture); err != nil {
		return nil, err
	}
	return fixture, nil
}

func classifyWithRetry(ctx context.Context, cls *jev.HTTPClassifier, prompt string) (*jev.Result, error) {
	in := jev.Input{LastUserMessage: prompt}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		res, err := cls.Classify(ctx, in)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !isTransientJevErr(err) || attempt == 2 {
			return nil, err
		}
		backoff := time.Duration(attempt+1) * 300 * time.Millisecond
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return nil, lastErr
}

func isTransientJevErr(err error) bool {
	switch jev.KindOf(err) {
	case jev.KindTimeout, jev.KindRateLimited, jev.KindOverloaded, jev.KindServer, jev.KindTransport:
		return true
	default:
		return false
	}
}

func containsFold(items []string, target string) bool {
	for _, s := range items {
		if strings.EqualFold(strings.TrimSpace(s), target) {
			return true
		}
	}
	return false
}

func cloneReplayEntry(in JevReplayEntry) JevReplayEntry {
	out := in
	if in.Result.TaskType.Probabilities != nil {
		m := make(map[string]float64, len(in.Result.TaskType.Probabilities))
		for k, v := range in.Result.TaskType.Probabilities {
			m[k] = v
		}
		out.Result.TaskType.Probabilities = m
	}
	if in.Result.Complexity.Probabilities != nil {
		m := make(map[string]float64, len(in.Result.Complexity.Probabilities))
		for k, v := range in.Result.Complexity.Probabilities {
			m[k] = v
		}
		out.Result.Complexity.Probabilities = m
	}
	if in.Result.Complexity.Legend != nil {
		m := make(map[string]string, len(in.Result.Complexity.Legend))
		for k, v := range in.Result.Complexity.Legend {
			m[k] = v
		}
		out.Result.Complexity.Legend = m
	}
	return out
}
