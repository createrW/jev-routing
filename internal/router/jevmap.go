package router

import "jevrouting/internal/jev"

// 写入追踪的说明（KTD8、R11）。
const (
	NoteProbability = "Jev 返回的是对输入意图的分类概率，不代表廉价模型能答对的概率"
	NoteCalibration = "task_type → 档位的映射表未经离线评测校准"
)

// reasonFor 把 Jev 的类型化错误映射为回退原因码。
func reasonFor(err error) string {
	switch jev.KindOf(err) {
	case jev.KindTimeout:
		return ReasonJevTimeout
	case jev.KindRateLimited:
		return ReasonJevRateLimited
	case jev.KindOverloaded:
		return ReasonJevOverloaded
	case jev.KindInvalidResponse:
		return ReasonJevInvalidResponse
	case jev.KindCircuitOpen:
		return ReasonJevCircuitOpen
	case jev.KindNotSendable:
		return ReasonJevSkippedSensitive
	case jev.KindDisabled:
		return ReasonJevDisabled
	}
	return ReasonJevError
}
