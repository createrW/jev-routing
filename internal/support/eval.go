package support

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
)

// 意图评测数据集随二进制内嵌（KTD12）：启动时计算准确率并登记到开发者看板。
//
//go:embed data/intents.jsonl
var datasetFS embed.FS

// LabeledQuestion 是评测数据集中的一条问题及其期望意图。
type LabeledQuestion struct {
	Text   string `json:"text"`
	Intent Intent `json:"intent"`
}

var knownIntents = map[Intent]bool{IntentGreeting: true, IntentQuotaToday: true, IntentWhyRejected: true, IntentHowRaise: true,
	IntentRequestStatus: true, IntentViewKey: true, IntentNewKey: true, IntentModels: true, IntentUsage: true, IntentHandoff: true, IntentUnknown: true}

// LoadDataset 读取 JSONL 评测数据集：拒绝未知字段、空问题与未知意图。
func LoadDataset(r io.Reader) ([]LabeledQuestion, error) {
	var out []LabeledQuestion
	sc := bufio.NewScanner(r)
	line := 0
	for sc.Scan() {
		line++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var q LabeledQuestion
		if err := dec.Decode(&q); err != nil {
			return nil, fmt.Errorf("intent dataset line %d: %w", line, err)
		}
		if q.Text == "" || !knownIntents[q.Intent] {
			return nil, fmt.Errorf("intent dataset line %d: empty text or unknown intent %q", line, q.Intent)
		}
		out = append(out, q)
	}
	return out, sc.Err()
}

// EmbeddedDataset 返回内嵌的意图评测数据集。
func EmbeddedDataset() ([]LabeledQuestion, error) {
	data, err := datasetFS.ReadFile("data/intents.jsonl")
	if err != nil {
		return nil, err
	}
	return LoadDataset(bytes.NewReader(data))
}

// Miss 是一条识别错误的问题。
type Miss struct {
	Text string `json:"text"`
	Want Intent `json:"want"`
	Got  Intent `json:"got"`
}

// IntentEval 是意图评测的结果。
type IntentEval struct {
	Status   string  `json:"status"`
	Total    int     `json:"total"`
	Correct  int     `json:"correct"`
	Accuracy float64 `json:"accuracy"`
	// HandoffTotal 与 HandoffMissed：转人工意图的条数与漏判数（要求为 0）。
	HandoffTotal  int    `json:"handoff_total"`
	HandoffMissed int    `json:"handoff_missed"`
	Misses        []Miss `json:"misses"`
	Note          string `json:"note"`
}

// Evaluate 用 Classify 识别数据集中的每个问题并统计准确率。
func Evaluate(ds []LabeledQuestion) IntentEval {
	ev := IntentEval{Status: "ok", Total: len(ds), Misses: []Miss{}, Note: "规则识别，数据集随二进制内嵌；只说明意图识别，不代表回答内容的质量"}
	for _, q := range ds {
		got, _ := Classify(q.Text)
		if q.Intent == IntentHandoff {
			ev.HandoffTotal++
			if got != IntentHandoff {
				ev.HandoffMissed++
			}
		}
		if got == q.Intent {
			ev.Correct++
			continue
		}
		ev.Misses = append(ev.Misses, Miss{Text: q.Text, Want: q.Intent, Got: got})
	}
	if ev.Total > 0 {
		ev.Accuracy = float64(ev.Correct) / float64(ev.Total)
	}
	return ev
}

// EvaluateEmbedded 评测内嵌数据集；数据集读不出时返回 status=error。
func EvaluateEmbedded() IntentEval {
	ds, err := EmbeddedDataset()
	if err != nil {
		return IntentEval{Status: "error", Note: err.Error(), Misses: []Miss{}}
	}
	return Evaluate(ds)
}
