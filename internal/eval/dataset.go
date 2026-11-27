// Package eval 经完整网关对比四种路由策略（KTD16、U15）。结果只证明工程行为，不代表回答质量。
package eval

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Item 是合成数据集中的一条请求。Tier 是人工给出的合成档位标签。
type Item struct {
	ID     string `json:"id"`
	Prompt string `json:"prompt"`
	Tier   string `json:"tier"`
	// Tools 为 true 时请求携带一个工具定义（需要支持工具调用的模型）。
	Tools  bool `json:"tools,omitempty"`
	Stream bool `json:"stream,omitempty"`
	// JevFault 只对 jev 策略生效，经 dev 模式的 x-jev-mock-fault 头注入 Jev mock 故障。
	JevFault string `json:"jev_fault,omitempty"`
	// Repeat 把 Prompt 重复若干次，用来构造长 prompt。
	Repeat int    `json:"repeat,omitempty"`
	Note   string `json:"note,omitempty"`
}

var (
	validTiers  = map[string]bool{"cheap": true, "std": true, "strong": true}
	validFaults = map[string]bool{"": true, "timeout": true, "malformed": true, "out_of_range": true, "low_probability": true,
		"low_confidence": true, "status=503": true, "latency=2s": true}
)

// Text 返回实际发送的用户消息。
func (it Item) Text() string {
	if it.Repeat <= 1 {
		return it.Prompt
	}
	return strings.Repeat(it.Prompt+"\n", it.Repeat)
}

// LoadDataset 读取 JSONL 数据集：拒绝未知字段、缺字段、非法档位或故障、重复 id。
func LoadDataset(r io.Reader) ([]Item, error) {
	var items []Item
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var it Item
		if err := dec.Decode(&it); err != nil {
			return nil, fmt.Errorf("dataset line %d: %w", line, err)
		}
		switch {
		case it.ID == "":
			return nil, fmt.Errorf("dataset line %d: missing id", line)
		case seen[it.ID]:
			return nil, fmt.Errorf("dataset line %d: duplicate id %q", line, it.ID)
		case strings.TrimSpace(it.Prompt) == "":
			return nil, fmt.Errorf("dataset line %d (%s): missing prompt", line, it.ID)
		case !validTiers[it.Tier]:
			return nil, fmt.Errorf("dataset line %d (%s): tier must be cheap, std or strong, got %q", line, it.ID, it.Tier)
		case !validFaults[it.JevFault]:
			return nil, fmt.Errorf("dataset line %d (%s): unsupported jev_fault %q", line, it.ID, it.JevFault)
		case it.Repeat < 0 || it.Repeat > 5000:
			return nil, fmt.Errorf("dataset line %d (%s): repeat out of range", line, it.ID)
		}
		seen[it.ID] = true
		items = append(items, it)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("dataset is empty")
	}
	return items, nil
}
