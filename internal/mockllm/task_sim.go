package mockllm

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// TaskRequest 是确定性任务应答器的输入。
type TaskRequest struct {
	Protocol  string
	Model     string
	Prompt    string
	MaxTokens int
}

// TaskResponse 是确定性任务应答器的输出。
type TaskResponse struct {
	Content          string
	Status           int
	CompletionTokens int
}

// splitTokensForStream 把完整确定性文本切分为确定性流式块，保证既流式逐块输出又便于客户端拼接还原原文。
func splitTokensForStream(content string, maxTokens int) ([]string, bool) {
	if content == "" {
		return nil, false
	}
	runes := []rune(content)
	const chunkSize = 4
	var chunks []string
	for i := 0; i < len(runes); i += chunkSize {
		end := i + chunkSize
		if end > len(runes) {
			end = len(runes)
		}
		chunks = append(chunks, string(runes[i:end]))
	}
	truncated := false
	if maxTokens > 0 && len(chunks) > maxTokens {
		chunks = chunks[:maxTokens]
		truncated = true
	}
	return chunks, truncated
}

// simulateDeterministicTask 在开启 DeterministicTaskMode 时按模型能力档位生成确定性任务应答，
// 用于离线或工程基准测试中复现不同档位模型在 IFEval 与业务约束题上的客观差异。
func simulateDeterministicTask(req TaskRequest) (TaskResponse, bool) {
	lowerModel := strings.ToLower(req.Model)
	isStrong := strings.Contains(lowerModel, "strong") || strings.Contains(lowerModel, "opus")
	isStd := strings.Contains(lowerModel, "std") || strings.Contains(lowerModel, "sonnet")
	isCheap := !isStrong && !isStd

	lowerPrompt := strings.ToLower(req.Prompt)
	// 若提示词要求严格 JSON，只有具备稳定格式能力的模型或显式请求才返回合规 JSON，
	// 廉价模型在复杂多字段 JSON 或禁用词/长度双重约束下模拟按模型档位分化。
	wantsJSON := strings.Contains(lowerPrompt, "json") && (strings.Contains(lowerPrompt, "only") || strings.Contains(req.Prompt, "只输出") || strings.Contains(req.Prompt, "严格"))
	wantsUpper := strings.Contains(lowerPrompt, "all uppercase") || strings.Contains(req.Prompt, "全大写")
	wantsLower := strings.Contains(lowerPrompt, "all lowercase") || strings.Contains(req.Prompt, "全小写")
	wantsNoComma := strings.Contains(lowerPrompt, "no comma") || strings.Contains(req.Prompt, "不要使用逗号") || strings.Contains(req.Prompt, "禁止逗号")
	wantsPS := strings.Contains(lowerPrompt, "p.s.") || strings.Contains(req.Prompt, "附言")
	wantsTitle := strings.Contains(req.Prompt, "《") || strings.Contains(lowerPrompt, "double angle")

	var text string
	switch {
	case wantsJSON:
		if isCheap && (strings.Contains(lowerPrompt, "schema") || strings.Contains(lowerPrompt, "嵌套") || strings.Contains(lowerPrompt, "nested")) {
			text = "Here is the JSON result: {invalid"
		} else {
			payload := map[string]any{
				"model":  req.Model,
				"status": "ok",
				"answer": "deterministic",
				"items":  []string{"alpha", "beta"},
			}
			b, _ := json.Marshal(payload)
			text = string(b)
		}
	case wantsUpper:
		if isCheap {
			text = "Deterministic mixed case response"
		} else {
			text = "DETERMINISTIC RESPONSE WITHOUT LOWERCASE LETTERS"
		}
	case wantsLower:
		if isCheap {
			text = "Deterministic Mixed Case Response"
		} else {
			text = "deterministic response in all lowercase letters"
		}
	case wantsTitle || wantsPS || wantsNoComma:
		var parts []string
		if wantsTitle {
			parts = append(parts, "《Deterministic Title》")
		}
		if wantsNoComma {
			parts = append(parts, "This deterministic answer avoids commas completely.")
		} else {
			parts = append(parts, "This deterministic answer, structured cleanly, addresses the task.")
		}
		if wantsPS {
			if isCheap {
				parts = append(parts, "Note: omitted postscript marker.")
			} else {
				parts = append(parts, "P.S. Deterministic postscript verified.")
			}
		}
		text = strings.Join(parts, "\n")
	default:
		// 按默认长度生成足够文本，同时保留模型标识，便于外部检查。
		var b strings.Builder
		b.WriteString("[")
		b.WriteString(req.Model)
		b.WriteString("] deterministic task output")
		if isStrong {
			b.WriteString(" with multi-step verification and structured analysis.")
		} else if isStd {
			b.WriteString(" with standard coverage.")
		} else {
			b.WriteString(" brief.")
		}
		text = b.String()
	}

	toks := ceilDiv(utf8.RuneCountInString(text), 4)
	if toks < 1 {
		toks = 1
	}
	return TaskResponse{Content: text, Status: 200, CompletionTokens: toks}, true
}
