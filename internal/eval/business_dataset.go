package eval

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// BusinessItem 是 eval/datasets/business_v1.jsonl 中的一条独立业务评测样本。
type BusinessItem struct {
	ID               string   `json:"id"`
	Prompt           string   `json:"prompt"`
	Source           string   `json:"source"`
	TemplateGroup    string   `json:"template_group"`
	Split            string   `json:"split"` // "dev" | "test"
	TaskType         string   `json:"task_type"`
	AcceptableLabels []string `json:"acceptable_labels,omitempty"`
	ComplexityGold   float64  `json:"complexity_gold"`
	NeedsTools       bool     `json:"needs_tools,omitempty"`
	NeedsJSON        bool     `json:"needs_json,omitempty"`
	Stream           bool     `json:"stream,omitempty"`
	// 确定性答案质量断言（纯函数检查，绝不在宿主机执行生成代码）。
	ExpectedExact     string   `json:"expected_exact,omitempty"`
	ExpectedJSONKeys  []string `json:"expected_json_keys,omitempty"`
	ExpectedKeywords  []string `json:"expected_keywords,omitempty"`
	ForbiddenKeywords []string `json:"forbidden_keywords,omitempty"`
	CheckMode         string   `json:"check_mode,omitempty"` // "exact" | "json_keys" | "keywords" | "all"
}

// ValidBusinessTaskTypes 是业务集覆盖的 6 个意图类别。
var ValidBusinessTaskTypes = map[string]bool{
	"chitchat":          true,
	"simple_qa":         true,
	"rewrite_summarize": true,
	"extraction":        true,
	"coding":            true,
	"complex_reasoning": true,
}

// LoadBusinessDataset 加载并严格校验 business_v1.jsonl：校验 split、source、6 分类、complexity_gold、去重与断言存在性。
func LoadBusinessDataset(r io.Reader) ([]BusinessItem, error) {
	var items []BusinessItem
	seenID := map[string]bool{}
	seenGroup := map[string]bool{}
	seenPrompt := map[string]bool{}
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
		var it BusinessItem
		if err := dec.Decode(&it); err != nil {
			return nil, fmt.Errorf("business line %d: %w", line, err)
		}
		if it.ID == "" || seenID[it.ID] {
			return nil, fmt.Errorf("business line %d: invalid or duplicate id %q", line, it.ID)
		}
		if it.Source == "" {
			return nil, fmt.Errorf("business line %d (%s): missing source", line, it.ID)
		}
		if it.TemplateGroup == "" || seenGroup[it.TemplateGroup] {
			return nil, fmt.Errorf("business line %d (%s): missing or duplicate template_group %q", line, it.ID, it.TemplateGroup)
		}
		pKey := strings.TrimSpace(it.Prompt)
		if pKey == "" || seenPrompt[pKey] {
			return nil, fmt.Errorf("business line %d (%s): empty or duplicate prompt", line, it.ID)
		}
		if it.Split != "dev" && it.Split != "test" {
			return nil, fmt.Errorf("business line %d (%s): invalid split %q", line, it.ID, it.Split)
		}
		if !ValidBusinessTaskTypes[it.TaskType] {
			return nil, fmt.Errorf("business line %d (%s): invalid task_type %q", line, it.ID, it.TaskType)
		}
		for _, lbl := range it.AcceptableLabels {
			if !ValidBusinessTaskTypes[lbl] {
				return nil, fmt.Errorf("business line %d (%s): invalid acceptable_label %q", line, it.ID, lbl)
			}
		}
		if it.ComplexityGold < 0 || it.ComplexityGold > 4 {
			return nil, fmt.Errorf("business line %d (%s): complexity_gold %.2f out of [0,4]", line, it.ID, it.ComplexityGold)
		}
		if it.ExpectedExact == "" && len(it.ExpectedJSONKeys) == 0 && len(it.ExpectedKeywords) == 0 {
			return nil, fmt.Errorf("business line %d (%s): must specify at least one deterministic answer assertion", line, it.ID)
		}
		seenID[it.ID] = true
		seenGroup[it.TemplateGroup] = true
		seenPrompt[pKey] = true
		items = append(items, it)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("business dataset is empty")
	}
	return items, nil
}

// BusinessAnswerResult 是纯函数答案质量判定的结果。
type BusinessAnswerResult struct {
	Passed     bool   `json:"passed"`
	EMPassed   bool   `json:"em_passed"`
	JSONPassed bool   `json:"json_passed"`
	Reason     string `json:"reason,omitempty"`
}

// VerifyBusinessAnswer 用隔离的纯函数逻辑检查回答是否满足业务样本的确定性断言，绝不执行任何生成代码。
func VerifyBusinessAnswer(it BusinessItem, response string) BusinessAnswerResult {
	trimmed := strings.TrimSpace(response)
	if trimmed == "" {
		return BusinessAnswerResult{Reason: "empty response"}
	}
	res := BusinessAnswerResult{Passed: true, EMPassed: true, JSONPassed: true}

	if it.ExpectedExact != "" {
		normResp := normalizeExact(trimmed)
		normWant := normalizeExact(it.ExpectedExact)
		if normResp != normWant && !strings.Contains(normResp, normWant) {
			res.EMPassed = false
			res.Passed = false
			res.Reason = fmt.Sprintf("exact mismatch: want %q", it.ExpectedExact)
		}
	}

	if len(it.ExpectedJSONKeys) > 0 || it.NeedsJSON {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			res.JSONPassed = false
			res.Passed = false
			if res.Reason == "" {
				res.Reason = "invalid JSON object: " + err.Error()
			}
		} else {
			for _, k := range it.ExpectedJSONKeys {
				if _, ok := obj[k]; !ok {
					res.JSONPassed = false
					res.Passed = false
					if res.Reason == "" {
						res.Reason = fmt.Sprintf("missing JSON key %q", k)
					}
					break
				}
			}
		}
	}

	lower := strings.ToLower(trimmed)
	for _, kw := range it.ExpectedKeywords {
		if !strings.Contains(lower, strings.ToLower(kw)) {
			res.EMPassed = false
			res.Passed = false
			if res.Reason == "" {
				res.Reason = fmt.Sprintf("missing expected keyword %q", kw)
			}
			break
		}
	}
	for _, fk := range it.ForbiddenKeywords {
		if fk != "" && strings.Contains(lower, strings.ToLower(fk)) {
			res.EMPassed = false
			res.Passed = false
			if res.Reason == "" {
				res.Reason = fmt.Sprintf("contains forbidden keyword %q", fk)
			}
			break
		}
	}
	return res
}

func normalizeExact(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// FileSHA256 计算文件内容的 SHA-256 十六进制摘要，用于数据集与配置溯源。
func FileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
