package pricing

// PromptShape 是估算 prompt token 所需的请求特征，由 Gate 从规范化请求中统计。
type PromptShape struct {
	// TextBytes 是全部消息文本的 UTF-8 字节数：字符串 content、text 片段、
	// assistant tool_calls 的函数名与参数、其他非图片片段的原始 JSON。
	TextBytes int64
	// Messages 是消息条数。
	Messages int64
	// ToolsJSONBytes 是请求 tools 数组的原始 JSON 字节数。
	ToolsJSONBytes int64
	// Images 是图片片段数。
	Images int64
	// PassthroughBytes 是原样转发、可能进入 prompt 的其他字段（response_format、tool_choice、stop、logit_bias、user）的
	// 原始 JSON 字节数。它们同样计费；不计入会让预留额低于真实上限（计划 003 的 KTD15）。
	PassthroughBytes int64
}

// 估算常数（KTD5 的保守上界）。
const (
	// EstimatePerMessageTokens 是每条消息的固定额度（角色、分隔符等）。
	EstimatePerMessageTokens = 4
	// EstimateImageTokens 是每张图片的固定额度，不低于主流模型单图的 token 上限。
	EstimateImageTokens = 2000
)

// EstimatePromptTokens 返回 prompt token 的保守上界：
// ceil(文本字节 / 2) + 每条消息常数 + ceil(tools JSON 字节 / 2) + ceil(其他转发字段字节 / 2) + 每张图片的固定额度。
func EstimatePromptTokens(s PromptShape) int64 {
	return ceilHalf(s.TextBytes) + EstimatePerMessageTokens*s.Messages + ceilHalf(s.ToolsJSONBytes) + ceilHalf(s.PassthroughBytes) +
		EstimateImageTokens*s.Images
}

func ceilHalf(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n + 1) / 2
}
