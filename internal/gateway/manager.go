package gateway

import (
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"jevrouting/internal/policy"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
)

// ErrCapacity 表示每请求状态容量已满；新请求以 503 fail closed，已准入的请求不受影响。
var ErrCapacity = errors.New("gateway: request state capacity exhausted")

// ErrGrantBusy 表示该 grant 的在途请求数已达上限（每 grant 在途上限）；新请求以 429 拒绝。
var ErrGrantBusy = errors.New("gateway: too many in-flight requests for this grant")

// attemptState 是一个 attempt 在 PostLLMHook 中收集到的证据。
type attemptState struct {
	No               int
	Model            string
	Registered       bool
	Terminal         bool
	UsageState       string
	Outcome          string
	StatusCode       int
	ErrorCode        string
	PromptTokens     int64
	CompletionTokens int64
	UsageEstimated   bool
	DeliveredBytes   int64
	EstimatedOutput  int64
	StartedAt        time.Time
	FirstContentAt   time.Time
	CompletedAt      time.Time
	// logID 是该 attempt 的 Bifrost 日志行 id（主 attempt 为 jev_request_id，fallback 为 Bifrost 生成的 uuid）。
	logID string
}

// reqState 是一个请求跨钩子共享的状态（传输层钩子与 LLM 钩子使用不同的 BifrostContext，
// 只能经由按 jev_request_id 索引的状态传递）。ctx 中只放 id，不放流内容。
type reqState struct {
	mu sync.Mutex

	ID         string
	Grant      store.GrantInfo
	Stream     bool
	ReceivedAt time.Time
	Decision   router.Decision
	Chain      []policy.ChainAttempt
	Reserve    int64
	MaxOutput  int64
	Downgraded bool
	Admitted   bool
	Attempts   map[int]*attemptState
	lastSeen   time.Time

	finalizing atomic.Bool
	// counted 表示这个请求正占用它所属 Key 的在途名额（受 Manager.mu 保护）：加入时占用，结算成功、删除或被清扫时归还一次。
	counted      bool
	timerArmed   bool
	finalized    bool
	finalState   string
	settled      int64
	finalizedAt  time.Time
	rejectReason string
	// retryDelay 是下一次 finalize 失败后退避重试的间隔（受 mu 保护）。
	retryDelay time.Duration
}

func (s *reqState) attempt(no int) *attemptState {
	if s.Attempts == nil {
		s.Attempts = map[int]*attemptState{}
	}
	a, ok := s.Attempts[no]
	if !ok {
		a = &attemptState{No: no}
		s.Attempts[no] = a
	}
	return a
}

// sortedAttempts 返回按序号排序的 attempt（调用方持有锁）。
func (s *reqState) sortedAttempts() []*attemptState {
	out := make([]*attemptState, 0, len(s.Attempts))
	for _, a := range s.Attempts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].No < out[j].No })
	return out
}

// servedModel 返回实际服务的模型：交付了内容或成功结束的最后一个 attempt。
func (s *reqState) servedModel() string {
	served := ""
	for _, a := range s.sortedAttempts() {
		if a.DeliveredBytes > 0 || (a.Terminal && a.Outcome == "success") {
			served = a.Model
		}
	}
	return served
}

// Manager 保存在途请求的状态，有容量上限；已结算的状态保留一小段时间，供响应头钩子读取。
// 每个 Key 的在途数单独计数（O(1) 加入与归还，计划 003 的 KTD15），不在全局锁下扫描全部状态。
type Manager struct {
	mu       sync.Mutex
	states   map[string]*reqState
	perGrant map[string]int
	capacity int
	linger   time.Duration
	// staleAfter 是心跳过期时间：未结算的请求超过它没有任何活动就不再视为进行中。
	staleAfter time.Duration
	now        func() time.Time
}

// NewManager 创建 Manager。staleAfter <= 0 时取 10 分钟。
func NewManager(capacity int, linger, staleAfter time.Duration, now func() time.Time) *Manager {
	if capacity <= 0 {
		capacity = 10000
	}
	if linger <= 0 {
		linger = 30 * time.Second
	}
	if staleAfter <= 0 {
		staleAfter = 10 * time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &Manager{states: map[string]*reqState{}, perGrant: map[string]int{}, capacity: capacity, linger: linger, staleAfter: staleAfter, now: now}
}

// Add 登记新请求并占用它所属 Key 的一个在途名额；容量已满时返回 ErrCapacity，
// 同一 grant 的在途请求数达到 perGrant（> 0）时返回 ErrGrantBusy。Gate 在调用 Jev 之前调用它，
// 被拒绝的请求必须 Remove（归还名额）。
func (m *Manager) Add(s *reqState, perGrant int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.states) >= m.capacity {
		return ErrCapacity
	}
	if perGrant > 0 && m.perGrant[s.Grant.ID] >= perGrant {
		return ErrGrantBusy
	}
	s.lastSeen = m.now()
	m.states[s.ID] = s
	s.counted = true
	m.perGrant[s.Grant.ID]++
	return nil
}

// release 归还请求占用的在途名额（调用方持有 m.mu），重复调用无副作用。
func (m *Manager) release(s *reqState) {
	if !s.counted {
		return
	}
	s.counted = false
	if n := m.perGrant[s.Grant.ID] - 1; n > 0 {
		m.perGrant[s.Grant.ID] = n
	} else {
		delete(m.perGrant, s.Grant.ID)
	}
}

// Done 在结算成功后归还在途名额（状态继续保留 linger 时长，供响应头钩子读取）。
func (m *Manager) Done(s *reqState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.release(s)
}

// InFlightStats 是在途请求的只读统计（开发者看板，KTD11）。
type InFlightStats struct {
	// InFlight 是占用在途名额的请求数；States 还包括结算后短暂保留的状态。
	InFlight int           `json:"in_flight"`
	States   int           `json:"states"`
	Capacity int           `json:"capacity"`
	TopKeys  []KeyInFlight `json:"top_keys"`
}

// KeyInFlight 是一个 Key 的在途请求数。
type KeyInFlight struct {
	GrantID  string `json:"grant_id"`
	InFlight int    `json:"in_flight"`
}

// Stats 返回在途统计与在途最多的 top 个 Key。
func (m *Manager) Stats(top int) InFlightStats {
	m.mu.Lock()
	out := InFlightStats{States: len(m.states), Capacity: m.capacity}
	keys := make([]KeyInFlight, 0, len(m.perGrant))
	for id, n := range m.perGrant {
		out.InFlight += n
		keys = append(keys, KeyInFlight{GrantID: id, InFlight: n})
	}
	m.mu.Unlock()
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].InFlight != keys[j].InFlight {
			return keys[i].InFlight > keys[j].InFlight
		}
		return keys[i].GrantID < keys[j].GrantID
	})
	if len(keys) > top {
		keys = keys[:top]
	}
	out.TopKeys = keys
	return out
}

// InFlight 返回某个 Key 占用的在途名额数（测试与看板用）。
func (m *Manager) InFlight(grantID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.perGrant[grantID]
}

// Pending 返回已准入、尚未开始结算的请求 id。
func (m *Manager) Pending() []string {
	m.mu.Lock()
	states := make([]*reqState, 0, len(m.states))
	for _, s := range m.states {
		states = append(states, s)
	}
	m.mu.Unlock()
	var out []string
	for _, s := range states {
		s.mu.Lock()
		pending := s.Admitted && !s.finalized
		s.mu.Unlock()
		if pending && !s.finalizing.Load() {
			out = append(out, s.ID)
		}
	}
	return out
}

// Get 返回请求状态（不存在时为 nil）。
func (m *Manager) Get(id string) *reqState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.states[id]
}

// Remove 删除请求状态并归还它的在途名额。
func (m *Manager) Remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.states[id]; ok {
		m.release(s)
		delete(m.states, id)
	}
}

// Touch 记录请求仍有活动（清扫器据此跳过仍在进行的请求）。
func (m *Manager) Touch(s *reqState) {
	t := m.now()
	s.mu.Lock()
	s.lastSeen = t
	s.mu.Unlock()
}

// Active 报告请求是否仍在本进程中进行：未结算且心跳未过期。
// 心跳过期（例如 Finalize 持续失败）后返回 false，让清扫器接管，避免预留永久冻结。
func (m *Manager) Active(id string) bool {
	s := m.Get(id)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.finalized && m.now().Sub(s.lastSeen) < m.staleAfter
}

// Sweep 删除结算完成超过 linger 的状态，以及心跳过期超过 staleAfter+linger 仍未结算的状态
// （后者的预留由对账清扫器接管，不再占用容量与每 grant 在途名额）。
func (m *Manager) Sweep() {
	now := m.now()
	cutoff := now.Add(-m.linger)
	staleCutoff := now.Add(-(m.staleAfter + m.linger))
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.states {
		s.mu.Lock()
		done := s.finalized && s.finalizedAt.Before(cutoff)
		// 正在结算的状态不删，避免与进行中的 Finalize 竞争。
		stuck := !s.finalized && !s.finalizing.Load() && s.lastSeen.Before(staleCutoff)
		s.mu.Unlock()
		done = done || stuck
		if done {
			m.release(s)
			delete(m.states, id)
		}
	}
}

// Len 返回当前状态数。
func (m *Manager) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.states)
}
