package jev

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
)

// 问题名（我们自己命名，模型看不到问题名）。
const (
	QuestionTaskType   = "task_type"
	QuestionComplexity = "complexity"
)

// taskTypeCriteria 是 task_type 的选项；顺序固定（文档提示 Jev 略偏向靠前的选项，便于复现与对比）。
var taskTypeCriteria = []struct{ Name, Description string }{
	{"chitchat", "Greetings, small talk, or social messages that need no real task to be done"},
	{"simple_qa", "A short factual question or a simple request with a direct, well-known answer"},
	{"rewrite_summarize", "Rewrite, translate, shorten, or summarize text that the user provides"},
	{"extraction", "Pull structured fields, entities, or values out of the provided content"},
	{"coding", "Write, review, explain, or debug source code, queries, or configuration"},
	{"complex_reasoning", "Multi-step reasoning, analysis, planning, mathematics, proofs, or expert judgement"},
}

// TaskTypes 返回 task_type 的全部选项名（与配置 jev.task_tier_map 的键一致）。
func TaskTypes() []string {
	out := make([]string, len(taskTypeCriteria))
	for i, c := range taskTypeCriteria {
		out[i] = c.Name
	}
	return out
}

// complexityLevels 是 complexity 的分级（下标即分值 0–4）。
var complexityLevels = []string{
	"Trivial: answerable in one sentence with no reasoning",
	"Easy: a short answer that needs a little care",
	"Moderate: several steps or some domain knowledge",
	"Hard: careful multi-step reasoning or specialist knowledge",
	"Very hard: long, intricate reasoning where mistakes are likely",
}

// MaxComplexity 是 complexity 的最高分值。
const MaxComplexity = 4

// orderedObject 按给定顺序序列化 JSON 对象（encoding/json 会对 map 的键排序）。
type orderedObject []struct{ Key, Value string }

func (o orderedObject) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, kv := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(kv.Key)
		v, _ := json.Marshal(kv.Value)
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

type question struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria"`
}

type systemOneRequest struct {
	Model     string              `json:"model"`
	State     string              `json:"state"`
	Questions map[string]question `json:"questions"`
}

// BuildRequest 构造 POST /v1/systemone 的请求体（choice 的 criteria 为对象，score 的 criteria 为数组）。
func BuildRequest(model, state string) ([]byte, error) {
	crit := make(orderedObject, len(taskTypeCriteria))
	for i, c := range taskTypeCriteria {
		crit[i] = struct{ Key, Value string }{c.Name, c.Description}
	}
	return json.Marshal(systemOneRequest{
		Model: model,
		State: state,
		Questions: map[string]question{
			QuestionTaskType: {Type: "choice", Instructions: "What kind of task is the user asking an AI assistant to do in this message?",
				Criteria: crit},
			QuestionComplexity: {Type: "score", Instructions: "How difficult is this task for an AI assistant to answer correctly?",
				Criteria: complexityLevels},
		},
	})
}

type rawAnswer struct {
	Type          string             `json:"type"`
	Choice        *string            `json:"choice"`
	Score         *float64           `json:"score"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
	Legend        map[string]string  `json:"legend"`
}

type systemOneResponse struct {
	Model   string               `json:"model"`
	Answers map[string]rawAnswer `json:"answers"`
	Usage   *Usage               `json:"usage"`
}

// ParseResponse 解析并校验 200 响应：两个答案都在、类型正确、choice 在选项内、score 在分级范围内。
func ParseResponse(body []byte) (*Result, error) {
	var r systemOneResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, &Error{Kind: KindInvalidResponse, Detail: "malformed JSON", Err: err}
	}
	bad := func(format string, args ...any) error {
		return &Error{Kind: KindInvalidResponse, Detail: fmt.Sprintf(format, args...)}
	}
	if r.Usage == nil {
		return nil, bad("missing usage")
	}
	tt, ok := r.Answers[QuestionTaskType]
	if !ok || tt.Type != "choice" || tt.Choice == nil || tt.Confidence == nil || tt.Probabilities == nil {
		return nil, bad("missing or malformed %s answer", QuestionTaskType)
	}
	valid := false
	for _, c := range taskTypeCriteria {
		if c.Name == *tt.Choice {
			valid = true
		}
	}
	if !valid {
		return nil, bad("%s choice %q is not one of the criteria", QuestionTaskType, *tt.Choice)
	}
	cx, ok := r.Answers[QuestionComplexity]
	if !ok || cx.Type != "score" || cx.Score == nil || cx.Confidence == nil || cx.Probabilities == nil {
		return nil, bad("missing or malformed %s answer", QuestionComplexity)
	}
	if math.IsNaN(*cx.Score) || *cx.Score < 0 || *cx.Score > MaxComplexity {
		return nil, bad("%s score %v outside [0,%d]", QuestionComplexity, *cx.Score, MaxComplexity)
	}
	return &Result{
		Model:      r.Model,
		TaskType:   ChoiceAnswer{Choice: *tt.Choice, Confidence: *tt.Confidence, Probabilities: tt.Probabilities},
		Complexity: ScoreAnswer{Score: *cx.Score, Confidence: *cx.Confidence, Probabilities: cx.Probabilities, Legend: cx.Legend},
		Usage:      *r.Usage,
	}, nil
}
