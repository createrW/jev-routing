package controlplane

import (
	"net/http"

	"jevrouting/internal/store"
)

// devOverview 是开发者看板（R21）：服务与监听地址、并发、服务器、数据库、后台任务、模型注册表、配置开关、安全态势、
// 最近的流量统计与评测结果。只读，结果缓存 5 秒；不包含任何密钥或 token。
func (s *Server) devOverview(w http.ResponseWriter, r *http.Request, _ store.Principal) {
	if s.d.DevStatus == nil {
		s.fail(w, r, errf(http.StatusServiceUnavailable, "unavailable", "the developer overview is not available"))
		return
	}
	out, err := s.d.DevStatus.Overview(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
