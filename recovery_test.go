package main

// recovery.go 的单元测试：panic 被吞掉后进程不死、响应是统一 500 JSON、日志里有行；
// 头已发出后绝不第二次 WriteHeader；ErrAbortHandler 原样抛回；与访问日志组合时那条 500 被记成「非 2xx」。

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// countingResponseWriter 是个最小 ResponseWriter：数 WriteHeader 的次数。
// 「已经写过头之后不能再 WriteHeader」这条只能靠数次数来钉（httptest.Recorder 会把重复调用咽掉）。
type countingResponseWriter struct {
	headerCalls int
	code        int
	body        bytes.Buffer
	h           http.Header
}

func (c *countingResponseWriter) Header() http.Header {
	if c.h == nil {
		c.h = http.Header{}
	}
	return c.h
}

func (c *countingResponseWriter) WriteHeader(code int) {
	c.headerCalls++
	if c.code == 0 {
		c.code = code
	}
}

func (c *countingResponseWriter) Write(p []byte) (int, error) {
	if c.code == 0 {
		c.code = http.StatusOK
	}
	return c.body.Write(p)
}

// 测：头还没发就 panic → 进程活着（ServeHTTP 正常返回）、一次 WriteHeader 且是 500、
// 正文是 {"error":"…"} 的统一形状、panic 值与 stack 绝不进响应，但日志里有整行现场。
func TestWithRecovery_panicBeforeHeaderSendsJSON500(t *testing.T) {
	buf := captureLogOutput(t)
	w := &countingResponseWriter{}
	req := httptest.NewRequest(http.MethodGet, "/api/file?path=https://u:tok@evil/x.md", nil)

	withRecovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(errors.New("boom from handler"))
	})).ServeHTTP(w, req)

	if w.headerCalls != 1 {
		t.Fatalf("WriteHeader 应恰好一次（500 补位），实际 %d 次", w.headerCalls)
	}
	if w.code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", w.code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.body.Bytes(), &body); err != nil {
		t.Fatalf("响应体不是统一 JSON 形状: %v (%s)", err, w.body.String())
	}
	if len(body) != 1 || body["error"] == "" {
		t.Fatalf("响应体 = %#v, want 只有非空 error", body)
	}
	s := w.body.String()
	if strings.Contains(s, "boom") || strings.Contains(s, "goroutine") {
		t.Errorf("panic 值与 stack 绝不能进响应: %s", s)
	}

	logLine := buf.String()
	if !strings.Contains(logLine, "panic 已拦截") || !strings.Contains(logLine, "boom from handler") {
		t.Errorf("日志要有「panic 已拦截」且带上 panic 值:\n%s", logLine)
	}
	if !strings.Contains(logLine, "/api/file") || !strings.Contains(logLine, "GET") {
		t.Errorf("日志行要含方法与该 handler 路径:\n%s", logLine)
	}
	if !strings.Contains(logLine, "goroutine") {
		t.Errorf("stack 可以进日志（不进客户端）:\n%s", logLine)
	}
	if strings.Contains(logLine, "tok@evil") {
		t.Errorf("查询串里的凭据在日志行里也要脱敏:\n%s", logLine)
	}
}

// 测：已经 Write 过半截正文再 panic → 不再补任何状态码（WriteHeader 次数保持为 1）、
// 半截响应原样留着，日志记一行说明「无法补 500」。
func TestWithRecovery_panicAfterPartialWriteKeepsResponse(t *testing.T) {
	buf := captureLogOutput(t)
	w := &countingResponseWriter{}
	withRecovery(http.HandlerFunc(func(wr http.ResponseWriter, _ *http.Request) {
		wr.WriteHeader(http.StatusAccepted)
		_, _ = wr.Write([]byte("半截"))
		panic("write-then-panic")
	})).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/upload", nil))

	if w.headerCalls != 1 {
		t.Fatalf("头已发出，绝不能再 WriteHeader，实际 %d 次", w.headerCalls)
	}
	if w.code != http.StatusAccepted {
		t.Fatalf("状态码不该被改成 500，实际 %d", w.code)
	}
	if w.body.String() != "半截" {
		t.Fatalf("半截响应必须原样留着，实际 %q", w.body.String())
	}
	if s := buf.String(); !strings.Contains(s, "响应头已发出") || !strings.Contains(s, "write-then-panic") {
		t.Errorf("日志要写清「无法补 500」并带 panic 值:\n%s", s)
	}
}

// 测：只 WriteHeader（没写正文）也算「头已发出」。
func TestWithRecovery_panicAfterWriteHeaderOnly(t *testing.T) {
	captureLogOutput(t)
	w := &countingResponseWriter{}
	withRecovery(http.HandlerFunc(func(wr http.ResponseWriter, _ *http.Request) {
		wr.WriteHeader(http.StatusNoContent)
		panic("header-only-panic")
	})).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/export/md", nil))

	if w.headerCalls != 1 || w.code != http.StatusNoContent {
		t.Fatalf("WriteHeader(204) 之后不能再补 500：calls=%d code=%d", w.headerCalls, w.code)
	}
}

// 测：http.ErrAbortHandler 是 net/http 掐连接的暗号，必须原样抛回（吞掉会变成错误 500）。
func TestWithRecovery_abortHandlerIsRethrown(t *testing.T) {
	captureLogOutput(t)
	panicked := false
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("ErrAbortHandler 必须被重新抛出")
		}
		if err, ok := r.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("重新抛出的应当是 ErrAbortHandler，实际 %v", r)
		}
		panicked = true
	}()
	withRecovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})).ServeHTTP(&countingResponseWriter{}, httptest.NewRequest(http.MethodGet, "/", nil))
	if !panicked {
		t.Fatal("应当已经 panic 上抛")
	}
}

// 测：不 panic 的正常请求原样透传（响应、状态码都不该被动过）。
func TestWithRecovery_normalRequestUntouched(t *testing.T) {
	captureLogOutput(t)
	rec := httptest.NewRecorder()
	withRecovery(http.HandlerFunc(func(wr http.ResponseWriter, _ *http.Request) {
		writeJSON(wr, http.StatusTeapot, map[string]string{"ok": "yes"})
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))

	if rec.Code != http.StatusTeapot || rec.Body.String() == "" {
		t.Fatalf("透传异常: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// 测：与访问日志组合（就是线上链的顺序）→ 那条 500 被 [http] 行记下来，且带「非 2xx」标注。
func TestWithRecovery_accessLogRecordsThePanic500(t *testing.T) {
	buf := captureLogOutput(t)
	logLevel = levelInfo

	h := withAccessLog(withRecovery(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("logged-panic")
	})))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/annotations?path=ch01.md", nil))

	s := buf.String()
	if !strings.Contains(s, "[http]") || !strings.Contains(s, "→ 500") || !strings.Contains(s, "非 2xx") {
		t.Errorf("访问日志必须把 panic 兜底的 500 记成非 2xx:\n%s", s)
	}
	if !strings.Contains(s, "panic 已拦截") {
		t.Errorf("同一次请求里还应有一条 panic 现场行:\n%s", s)
	}
}

// 测：recoveryWriter 的头计数与 Flusher 透传（内层没有 Flusher 时也不能炸）。
func TestRecoveryWriter_tracksStartedAndFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := &recoveryWriter{ResponseWriter: rec}
	rw.Flush() // recorder 实现 Flusher：透传调用
	if _, err := rw.Write([]byte("x")); err != nil || !rw.started {
		t.Fatalf("Write 之后 started 应为 true: %v", err)
	}
	rw.WriteHeader(http.StatusTeapot) // 已 started，不重复置位
	if rec.Code != http.StatusOK {
		t.Fatalf("httptest 语义：首次 Write 定 200，实际 %d", rec.Code)
	}

	// 内层没有 Flusher：ok 分支为假也必须安全返回。
	rw2 := &recoveryWriter{ResponseWriter: &countingResponseWriter{}}
	rw2.Flush()
	rw2.WriteHeader(http.StatusCreated)
	if !rw2.started {
		t.Fatal("WriteHeader 也要置 started")
	}
}
