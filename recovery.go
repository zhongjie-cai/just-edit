// recovery.go —— HTTP panic 兜底中间件。
//
// 为什么要有这一层：handler 里一次 panic 过去会把连接掐断，还会把整个进程带走 ——
// 浏览器端只看到「点了没反应」，NAS / 容器上的服务则直接消失到下次重启为止。
// 这里把链条内侧的一切 panic 接住：
//   1) logErrorf 记一行现场：方法、路径（沿用 redactCred 脱敏）、panic 值，外加完整 stack ——
//      stack 只进日志，绝不进响应（客户端拿到的是统一错误形状 {"error":"…"} + 500）；
//   2) 头已经发出去过（WriteHeader 或 Write 至少碰过一样）就绝不再 WriteHeader，
//      免得给 net/http 递一条 superfluous WriteHeader 并搅浑半截响应；
//   3) http.ErrAbortHandler 例外，必须原样抛回：那是 net/http 自己「静默掐断这条连接」的暗号
//      （Host 头不合法时 http.ServeMux 就靠它），吞下来会变成不该出现的 500。
//
// 位置：withAccessLog 内侧（访问日志仍是最外层）—— 这样这条 500 会被访问日志照常
// 记成「→ 500 ← 非 2xx」，[http] 行的「非 2xx」标注逻辑一个字都不用改。

package main

import (
	"errors"
	"net/http"
	"runtime/debug"
)

// recoveryWriter 包住 ResponseWriter，只记一件事：头是否已经发给客户端。
// WriteHeader 与 Write 哪个先发生都一样置位（Write 会隐式发 200 的头）。
type recoveryWriter struct {
	http.ResponseWriter
	started bool
}

func (r *recoveryWriter) WriteHeader(code int) {
	if !r.started {
		r.started = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recoveryWriter) Write(p []byte) (int, error) {
	if !r.started {
		r.started = true
	}
	return r.ResponseWriter.Write(p)
}

// Flush 透传：与 statusWriter 同一道理 —— 将来上流式接口时，别让包装层把 Flusher 断掉。
func (r *recoveryWriter) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// withRecovery 接住内侧 handler 链的 panic：进程继续跑，客户端拿到 500 JSON（头还没发时）。
func withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rw := &recoveryWriter{ResponseWriter: w}
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(rec) // net/http 的标准掐连接语义，交还给 server 自己处理
			}
			path := redactCred(req.URL.RequestURI())
			if rw.started {
				// 头（甚至半截正文）已经在路上：不能再补任何状态码，就地收尾。
				// 访问日志那一层会按它已经看到的码记行。
				logErrorf("[http] panic 已拦截（响应头已发出，无法补 500）：%s %s panic=%v\n%s", req.Method, path, rec, debug.Stack())
				return
			}
			logErrorf("[http] panic 已拦截：%s %s panic=%v\n%s", req.Method, path, rec, debug.Stack())
			// 注意走的是包装层没启动前的原始 w：此时 rw.started 仍是 false，
			// writeErr 发 500 + JSON 一次成型，访问日志（在更外层）看到的正是这个 500。
			writeErr(w, http.StatusInternalServerError, "internal server error")
		}()
		next.ServeHTTP(rw, req)
	})
}
