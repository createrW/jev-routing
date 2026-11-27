package jev

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MockClassifier 是基于关键词规则的确定性分类器，支持故障注入（KTD8）。
// 它与真实适配器执行同一套外发预过滤，使“内容不可外发”在两种模式下行为一致；内容从不离开本机。
type MockClassifier struct {
	MaxStateChars int
	// Latency 是每次分类的基础延迟。
	Latency time.Duration
}

// NewMock 创建 mock 分类器。
func NewMock(maxStateChars int) *MockClassifier {
	return &MockClassifier{MaxStateChars: maxStateChars}
}

// 故障注入取值（x-jev-mock-fault，只在 dev 模式下由 Gate 透传）：
//
//	latency=<duration>  额外延迟
//	timeout             阻塞到截止时间
//	status=<code>       返回该 HTTP 状态对应的类型化错误（400 视为 max_tokens_exceeded）
//	malformed           畸形 JSON
//	out_of_range        答案不在 criteria 内
//	low_probability     所选项概率低于默认门槛
//	low_confidence      confidence 很低但概率很高（验证门槛只看概率）
func parseMockFault(s string) (kind string, latency time.Duration, status int, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", 0, 0, nil
	}
	k, v, _ := strings.Cut(s, "=")
	switch k {
	case "latency":
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return "", 0, 0, fmt.Errorf("invalid latency %q", v)
		}
		return k, d, 0, nil
	case "status":
		n, err := strconv.Atoi(v)
		if err != nil || n < 400 || n > 599 {
			return "", 0, 0, fmt.Errorf("invalid status %q", v)
		}
		return k, 0, n, nil
	case "timeout", "malformed", "out_of_range", "low_probability", "low_confidence":
		return k, 0, 0, nil
	}
	return "", 0, 0, fmt.Errorf("unknown mock fault %q", s)
}

// Classify 实现 Classifier。
func (m *MockClassifier) Classify(ctx context.Context, in Input) (*Result, error) {
	start := time.Now()
	state, err := PrepareState(in, m.MaxStateChars)
	if err != nil {
		return nil, err
	}
	kind, extra, status, err := parseMockFault(in.MockFault)
	if err != nil {
		return nil, &Error{Kind: KindBadRequest, Detail: err.Error()}
	}
	if kind == "timeout" {
		<-ctx.Done()
		return nil, &Error{Kind: KindTimeout, Detail: "mock timeout", Err: ctx.Err()}
	}
	if d := m.Latency + extra; d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return nil, &Error{Kind: KindTimeout, Detail: "deadline exceeded", Err: ctx.Err()}
		}
	}
	switch kind {
	case "status":
		body := []byte(`{"detail":"mock"}`)
		if status == 400 {
			body = []byte(`{"detail":{"code":"max_tokens_exceeded"}}`)
		}
		return nil, statusError(status, body)
	case "malformed":
		return ParseResponse([]byte(`{"model":"jev-mock","answers":`))
	case "out_of_range":
		return ParseResponse([]byte(`{"model":"jev-mock","answers":{"task_type":{"type":"choice","choice":"poetry","confidence":0.9,"probabilities":{"poetry":0.9}},"complexity":{"type":"score","score":1,"confidence":0.9,"probabilities":{"1":1}}},"usage":{"input_tokens":1,"output_tokens":1}}`))
	}

	task, score := classifyByRules(state)
	prob := 0.9
	if kind == "low_probability" {
		prob = 0.35
	}
	names := TaskTypes()
	probs := make(map[string]float64, len(names))
	for _, n := range names {
		probs[n] = (1 - prob) / float64(len(names)-1)
	}
	probs[task] = prob
	conf := (prob - 1/float64(len(names))) / (1 - 1/float64(len(names))) // 文档中 choice confidence 的定义
	if kind == "low_confidence" {
		conf = 0.05
	}
	level := int(score + 0.5)
	cxProbs := map[string]float64{}
	for i := 0; i <= MaxComplexity; i++ {
		cxProbs[strconv.Itoa(i)] = 0.025
	}
	cxProbs[strconv.Itoa(level)] = 0.9
	return &Result{
		Mode:       "mock",
		Model:      "jev-mock",
		TaskType:   ChoiceAnswer{Choice: task, Confidence: conf, Probabilities: probs},
		Complexity: ScoreAnswer{Score: score, Confidence: 0.8, Probabilities: cxProbs},
		Usage:      Usage{InputTokens: int64(utf8.RuneCountInString(state)/4 + 320), OutputTokens: 40},
		Latency:    time.Since(start),
	}, nil
}

// classifyByRules 是确定性的关键词规则；评测数据集的合成标签与它同源（KTD16 注明存在循环）。
func classifyByRules(text string) (task string, complexity float64) {
	t := strings.ToLower(text)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(t, w) {
				return true
			}
		}
		return false
	}
	length := utf8.RuneCountInString(t)
	switch {
	case has("prove", "derive", "step by step", "trade-off", "tradeoff", "证明", "推导", "权衡", "分析原因"):
		task, complexity = "complex_reasoning", 3.4
	case has("```", "func ", "def ", "class ", "select ", "traceback", "stack trace", "compile", "代码", "报错", "bug"):
		task, complexity = "coding", 2.2
	case has("summarize", "summary", "rewrite", "translate", "总结", "改写", "翻译", "概括"):
		task, complexity = "rewrite_summarize", 1.2
	case has("extract", "parse", "list all", "提取", "抽取"):
		task, complexity = "extraction", 1.6
	case length < 40 && has("hello", "hi", "thanks", "你好", "谢谢", "早上好"):
		task, complexity = "chitchat", 0.2
	default:
		task, complexity = "simple_qa", 0.8
	}
	if length > 2000 && complexity < MaxComplexity {
		complexity += 1
	}
	return task, complexity
}
