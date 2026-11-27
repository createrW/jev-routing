package bifrostboot

import (
	"net"
	"sync"

	"github.com/valyala/fasthttp"
)

// unusedConns 记录 HTTP 服务器上已经建立、但还没有承载过任何请求的连接。
//
// 上游 Start() 的关闭流程调用不带期限的 fasthttp Server.Shutdown()，它只主动断开空闲的 keep-alive 连接；
// 而 fasthttp 在读到首个请求之前就把新连接标为活跃，于是一条从未发送请求的连接（浏览器预连接、
// 连接池预拨号）会让关闭一直等下去。这里只跟踪这一类连接：断开它们不会打断任何请求。
//
// “未使用”的判定点是第一个请求进入处理函数：fasthttp 在读到任何字节之前就对新连接发出 StateActive，
// 所以 ConnState 分不清“从未使用”与“正在处理首个请求”，只能由处理函数在连接的第一个请求到达时把它移出。
// 取舍：第一个请求的请求头还没收全的连接也算未使用，关闭阶段会被断开；该请求尚未开始处理，没有任何副作用，
// 而此时监听已经关闭、新的推理请求也只会得到 503。
type unusedConns struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func newUnusedConns() *unusedConns {
	return &unusedConns{conns: map[net.Conn]struct{}{}}
}

// observe 是 fasthttp 的 ConnState 回调：新连接登记，结束或被接管的连接移除。回调里只做登记，不做任何 I/O。
func (u *unusedConns) observe(c net.Conn, state fasthttp.ConnState) {
	switch state {
	case fasthttp.StateNew:
		u.mu.Lock()
		u.conns[c] = struct{}{}
		u.mu.Unlock()
	case fasthttp.StateClosed, fasthttp.StateHijacked:
		u.markUsed(c)
	}
}

// markUsed 在连接的第一个请求到达时调用：从此它由 fasthttp 自己的关闭逻辑处理。
func (u *unusedConns) markUsed(c net.Conn) {
	u.mu.Lock()
	delete(u.conns, c)
	u.mu.Unlock()
}

// closeAll 断开当前所有尚未使用的连接并返回数量。先在锁内取走这批连接，再在锁外关闭，
// 这样关闭变慢时不会卡住 fasthttp 的 accept 循环（它在同一把锁上登记新连接）。
func (u *unusedConns) closeAll() int {
	u.mu.Lock()
	batch := make([]net.Conn, 0, len(u.conns))
	for c := range u.conns {
		batch = append(batch, c)
		delete(u.conns, c)
	}
	u.mu.Unlock()
	for _, c := range batch {
		_ = c.Close()
	}
	return len(batch)
}

// install 把跟踪挂到上游创建的 fasthttp 服务器上。两个前提：
//   - 在开始 Serve 之前调用（fasthttp 读这两个字段时不加锁）；
//   - 在所有会替换 Handler 的代码之后调用，使这里包的一层处于最外层：每条连接的第一个请求都必须经过它。
//
// 上游目前不设置 ConnState；这里仍然保留并转调已有的回调。
func (u *unusedConns) install(srv *fasthttp.Server) {
	prevState, next := srv.ConnState, srv.Handler
	srv.ConnState = func(c net.Conn, state fasthttp.ConnState) {
		u.observe(c, state)
		if prevState != nil {
			prevState(c, state)
		}
	}
	srv.Handler = func(ctx *fasthttp.RequestCtx) {
		if ctx.ConnRequestNum() == 1 {
			u.markUsed(ctx.Conn())
		}
		next(ctx)
	}
}
