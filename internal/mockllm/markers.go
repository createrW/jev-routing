package mockllm

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// Faults 是从最后一条 user 消息中解析出的故障标记。
type Faults struct {
	// Status 非 0 时，在写出任何响应体字节之前返回该 HTTP 状态码的 JSON 错误。
	Status int
	// MidstreamErrorAfter >= 0 时，流式请求在发出这么多个 content delta 后发送错误事件且不发 [DONE]。
	MidstreamErrorAfter int
	// TTFT 是写出首个字节前的延迟。
	TTFT time.Duration
	// NoUsage 为 true 时响应不携带 usage。
	NoUsage bool
	// Hang 为 true 时响应永不正常结束，直到客户端断开（流式先发完 content delta 再挂起）。
	Hang bool
	// Tokens 非 nil 时精确指定生成的 completion token 数（仍受 max_tokens 约束）。
	Tokens *int
}

// markerRe 匹配 [[mock:key=value]] 与 [[mock:key=value@model]]；带 @model 的标记只对该模型生效
// （用于让主模型失败、fallback 成功）。
var markerRe = regexp.MustCompile(`\[\[mock:([a-z_]+)(?:=([^\]@]*))?(?:@([A-Za-z0-9._-]+))?\]\]`)

// maxMarkerDuration 限制 ttft_ms，避免测试误写导致长时间阻塞。
const maxMarkerDuration = 10 * time.Minute

// parseFaults 解析文本中对 model 生效的全部 [[mock:...]] 标记；未知标记或非法取值返回错误，便于尽早发现测试笔误。
func parseFaults(text, model string) (Faults, error) {
	f := Faults{MidstreamErrorAfter: -1}
	for _, m := range markerRe.FindAllStringSubmatch(text, -1) {
		key, val := m[1], m[2]
		if m[3] != "" && m[3] != model {
			continue
		}
		switch key {
		case "status":
			n, err := strconv.Atoi(val)
			if err != nil || n < 400 || n > 599 {
				return f, fmt.Errorf("mock marker status=%q: want an integer in [400,599]", val)
			}
			f.Status = n
		case "midstream_error_after":
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 {
				return f, fmt.Errorf("mock marker midstream_error_after=%q: want a non-negative integer", val)
			}
			f.MidstreamErrorAfter = n
		case "ttft_ms":
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 || time.Duration(n)*time.Millisecond > maxMarkerDuration {
				return f, fmt.Errorf("mock marker ttft_ms=%q: want a non-negative integer of at most %d", val, maxMarkerDuration.Milliseconds())
			}
			f.TTFT = time.Duration(n) * time.Millisecond
		case "no_usage":
			if val != "" {
				return f, fmt.Errorf("mock marker no_usage takes no value")
			}
			f.NoUsage = true
		case "hang":
			if val != "" {
				return f, fmt.Errorf("mock marker hang takes no value")
			}
			f.Hang = true
		case "tokens":
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 || n > 1_000_000 {
				return f, fmt.Errorf("mock marker tokens=%q: want an integer in [0,1000000]", val)
			}
			f.Tokens = &n
		default:
			return f, fmt.Errorf("unknown mock marker %q", key)
		}
	}
	return f, nil
}

// ExtractStatusFaultModels 返回文本中所有带 @model 限定的 [[mock:status=...@model]] 目标模型列表（去重保序）。
func ExtractStatusFaultModels(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range markerRe.FindAllStringSubmatch(text, -1) {
		if m[1] == "status" && m[3] != "" && !seen[m[3]] {
			seen[m[3]] = true
			out = append(out, m[3])
		}
	}
	return out
}

// HasUnscopedBlockingFault 检查文本是否包含不限定模型且预期导致请求失败/挂起的标记。
func HasUnscopedBlockingFault(text string) bool {
	for _, m := range markerRe.FindAllStringSubmatch(text, -1) {
		if m[3] != "" {
			continue
		}
		switch m[1] {
		case "status", "hang", "midstream_error_after":
			return true
		}
	}
	return false
}
