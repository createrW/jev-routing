package eval

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// IFEvalInstruction 是单条可验证指令约束（借鉴 Google IFEval Apache-2.0 规范）。
type IFEvalInstruction struct {
	ID     string         `json:"id"`
	Kwargs map[string]any `json:"kwargs,omitempty"`
}

// IFEvalItem 是 eval/datasets/ifeval_subset_v1.jsonl 中的一条样本。
type IFEvalItem struct {
	ID             string              `json:"id"`
	Prompt         string              `json:"prompt"`
	Source         string              `json:"source"`
	TemplateGroup  string              `json:"template_group"`
	Split          string              `json:"split"`
	TaskType       string              `json:"task_type"`
	ComplexityGold int                 `json:"complexity_gold"`
	NeedsJSON      bool                `json:"needs_json,omitempty"`
	NeedsTools     bool                `json:"needs_tools,omitempty"`
	Instructions   []IFEvalInstruction `json:"instructions"`
}

// InstructionCheckResult 记录单条指令的核验结果。
type InstructionCheckResult struct {
	ID     string `json:"id"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason,omitempty"`
}

// IFEvalCheckResult 记录整条样本（strict 全部指令通过 + loose 统计）的核验结果。
type IFEvalCheckResult struct {
	ItemID        string                   `json:"item_id"`
	StrictPassed  bool                     `json:"strict_passed"`
	PassedCount   int                      `json:"passed_count"`
	TotalCount    int                      `json:"total_count"`
	InstructionOK []InstructionCheckResult `json:"instructions"`
}

// LoadIFEvalDataset 读取并校验 IFEval 子集 JSONL 文件。
func LoadIFEvalDataset(r io.Reader) ([]IFEvalItem, error) {
	var items []IFEvalItem
	seenID := map[string]bool{}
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
		var it IFEvalItem
		if err := dec.Decode(&it); err != nil {
			return nil, fmt.Errorf("ifeval line %d: %w", line, err)
		}
		if it.ID == "" || seenID[it.ID] {
			return nil, fmt.Errorf("ifeval line %d: invalid or duplicate id %q", line, it.ID)
		}
		pKey := strings.TrimSpace(it.Prompt)
		if pKey == "" || seenPrompt[pKey] {
			return nil, fmt.Errorf("ifeval line %d (%s): empty or duplicate prompt", line, it.ID)
		}
		if it.Source == "" {
			return nil, fmt.Errorf("ifeval line %d (%s): missing source", line, it.ID)
		}
		if len(it.Instructions) == 0 {
			return nil, fmt.Errorf("ifeval line %d (%s): missing instructions", line, it.ID)
		}
		for _, ins := range it.Instructions {
			if !SupportedIFEvalInstruction(ins.ID) {
				return nil, fmt.Errorf("ifeval line %d (%s): unsupported instruction %q", line, it.ID, ins.ID)
			}
		}
		seenID[it.ID] = true
		seenPrompt[pKey] = true
		items = append(items, it)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("ifeval dataset is empty")
	}
	return items, nil
}

// SupportedIFEvalInstruction 返回指令类型是否受本 Go 原生确定性校验器支持。
func SupportedIFEvalInstruction(id string) bool {
	switch id {
	case "length_constraints:number_words",
		"length_constraints:number_chars",
		"keywords:existence",
		"keywords:frequency",
		"keywords:forbidden_words",
		"detectable_format:json_format",
		"detectable_format:number_bullet_lists",
		"change_case:english_uppercase",
		"change_case:english_lowercase",
		"punctuation:no_comma",
		"detectable_format:title",
		"detectable_content:postscript":
		return true
	default:
		return false
	}
}

// CheckIFEval 对一条 IFEval 样本的模型输出执行全套确定性校验。
func CheckIFEval(item IFEvalItem, response string) IFEvalCheckResult {
	res := IFEvalCheckResult{
		ItemID:        item.ID,
		StrictPassed:  len(item.Instructions) > 0,
		TotalCount:    len(item.Instructions),
		InstructionOK: make([]InstructionCheckResult, 0, len(item.Instructions)),
	}
	for _, ins := range item.Instructions {
		ok, reason := checkOneIFEvalInstruction(ins, response)
		if ok {
			res.PassedCount++
		} else {
			res.StrictPassed = false
		}
		res.InstructionOK = append(res.InstructionOK, InstructionCheckResult{
			ID:     ins.ID,
			Passed: ok,
			Reason: reason,
		})
	}
	return res
}

var (
	titleDoubleAngleRe = regexp.MustCompile(`<<[^<>\n]+>>`)
	titleBookMarkRe    = regexp.MustCompile(`《[^《》\n]+》`)
	wordSplitRe        = regexp.MustCompile(`[A-Za-z0-9]+(?:'[A-Za-z0-9]+)?`)
)

func checkOneIFEvalInstruction(ins IFEvalInstruction, response string) (bool, string) {
	trimmed := strings.TrimSpace(response)
	switch ins.ID {
	case "length_constraints:number_words":
		words := countWords(trimmed)
		relation := strArg(ins.Kwargs, "relation", "at least")
		target := intArg(ins.Kwargs, "num_words", 0)
		return compareRelation(words, target, relation, "words")

	case "length_constraints:number_chars":
		chars := utf8.RuneCountInString(trimmed)
		if minC, hasMin := optIntArg(ins.Kwargs, "min_chars"); hasMin && chars < minC {
			return false, fmt.Sprintf("chars=%d < min_chars=%d", chars, minC)
		}
		if maxC, hasMax := optIntArg(ins.Kwargs, "max_chars"); hasMax && chars > maxC {
			return false, fmt.Sprintf("chars=%d > max_chars=%d", chars, maxC)
		}
		if numC, hasNum := optIntArg(ins.Kwargs, "num_chars"); hasNum {
			relation := strArg(ins.Kwargs, "relation", "at least")
			return compareRelation(chars, numC, relation, "chars")
		}
		return true, ""

	case "keywords:existence":
		kws := strSliceArg(ins.Kwargs, "keywords")
		lower := strings.ToLower(trimmed)
		for _, kw := range kws {
			if !strings.Contains(lower, strings.ToLower(kw)) {
				return false, fmt.Sprintf("missing keyword %q", kw)
			}
		}
		return true, ""

	case "keywords:frequency":
		kw := strArg(ins.Kwargs, "keyword", "")
		relation := strArg(ins.Kwargs, "relation", "at least")
		freq := intArg(ins.Kwargs, "frequency", 1)
		cnt := strings.Count(strings.ToLower(trimmed), strings.ToLower(kw))
		return compareRelation(cnt, freq, relation, "keyword_count")

	case "keywords:forbidden_words":
		forb := strSliceArg(ins.Kwargs, "forbidden_words")
		lower := strings.ToLower(trimmed)
		for _, w := range forb {
			if w != "" && strings.Contains(lower, strings.ToLower(w)) {
				return false, fmt.Sprintf("contains forbidden word %q", w)
			}
		}
		return true, ""

	case "detectable_format:json_format":
		if trimmed == "" || (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[")) {
			return false, "response is not a bare JSON object or array"
		}
		if !json.Valid([]byte(trimmed)) {
			return false, "response is not valid JSON"
		}
		return true, ""

	case "detectable_format:number_bullet_lists":
		want := intArg(ins.Kwargs, "num_bullets", 0)
		got := countBulletItems(trimmed)
		if got != want {
			return false, fmt.Sprintf("bullet_count=%d, want=%d", got, want)
		}
		return true, ""

	case "change_case:english_uppercase":
		hasLetter := false
		for _, r := range trimmed {
			if unicode.IsLetter(r) {
				hasLetter = true
				if unicode.IsLower(r) {
					return false, "contains lowercase letter"
				}
			}
		}
		if !hasLetter {
			return false, "no alphabetic letters found"
		}
		return true, ""

	case "change_case:english_lowercase":
		hasLetter := false
		for _, r := range trimmed {
			if unicode.IsLetter(r) {
				hasLetter = true
				if unicode.IsUpper(r) {
					return false, "contains uppercase letter"
				}
			}
		}
		if !hasLetter {
			return false, "no alphabetic letters found"
		}
		return true, ""

	case "punctuation:no_comma":
		if strings.ContainsAny(trimmed, ",，") {
			return false, "contains forbidden comma"
		}
		return true, ""

	case "detectable_format:title":
		if titleDoubleAngleRe.MatchString(trimmed) || titleBookMarkRe.MatchString(trimmed) {
			return true, ""
		}
		return false, "missing <<title>> or 《标题》"

	case "detectable_content:postscript":
		marker := strArg(ins.Kwargs, "postscript_marker", "P.S.")
		idx := strings.Index(strings.ToLower(trimmed), strings.ToLower(marker))
		if idx < 0 {
			return false, fmt.Sprintf("missing postscript marker %q", marker)
		}
		tail := strings.TrimSpace(trimmed[idx+len(marker):])
		if tail == "" {
			return false, "postscript has empty body"
		}
		return true, ""

	default:
		return false, fmt.Sprintf("unsupported instruction %q", ins.ID)
	}
}

func countWords(s string) int {
	if s == "" {
		return 0
	}
	// 英文按单词计数；若包含无空格分隔的中文文本，则每个汉字计 1 个词单元以便中文指令同样确定性可测。
	asciiWords := len(wordSplitRe.FindAllString(s, -1))
	cjkCount := 0
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			cjkCount++
		}
	}
	return asciiWords + cjkCount
}

func countBulletItems(s string) int {
	count := 0
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "* ") || strings.HasPrefix(t, "- ") {
			if strings.TrimSpace(t[2:]) != "" {
				count++
			}
		}
	}
	return count
}

func compareRelation(got, target int, relation, metric string) (bool, string) {
	switch relation {
	case "at least", ">=":
		if got >= target {
			return true, ""
		}
		return false, fmt.Sprintf("%s=%d < %d (want at least)", metric, got, target)
	case "less than", "<":
		if got < target {
			return true, ""
		}
		return false, fmt.Sprintf("%s=%d >= %d (want less than)", metric, got, target)
	case "at most", "<=":
		if got <= target {
			return true, ""
		}
		return false, fmt.Sprintf("%s=%d > %d (want at most)", metric, got, target)
	case "equal", "==":
		if got == target {
			return true, ""
		}
		return false, fmt.Sprintf("%s=%d != %d", metric, got, target)
	default:
		return false, fmt.Sprintf("unknown relation %q", relation)
	}
}

func strArg(m map[string]any, k, def string) string {
	if m == nil {
		return def
	}
	if v, ok := m[k].(string); ok {
		return v
	}
	return def
}

func intArg(m map[string]any, k string, def int) int {
	if v, ok := optIntArg(m, k); ok {
		return v
	}
	return def
}

func optIntArg(m map[string]any, k string) (int, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[k]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func strSliceArg(m map[string]any, k string) []string {
	if m == nil {
		return nil
	}
	raw, ok := m[k]
	if !ok {
		return nil
	}
	switch arr := raw.(type) {
	case []string:
		return arr
	case []any:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
