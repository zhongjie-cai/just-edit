package main

// logging.go 的单元测试：级别门、环形缓冲（含脱敏与截断）、日志文件与轮转、
// /api/logs 的形状，以及访问日志中间件「什么一定记、什么可以不记」。
// 所有用例都把全局 logger 接到 buffer 上，结束恢复 —— 不然会污染其它包的日志输出。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// captureLogOutput 把 std log 的输出接到一个 buffer 上（时间戳也关掉，断言更好写），
// 并在用例结束时恢复原来的输出口、级别与慢阈值。
func captureLogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	prevOut, prevFlags := log.Writer(), log.Flags()
	prevLevel, prevSlow := logLevel, logSlowAt
	buf := &bytes.Buffer{}
	log.SetFlags(0)
	log.SetOutput(buf)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		logLevel, logSlowAt = prevLevel, prevSlow
	})
	return buf
}

// ---------------- 级别 ----------------

func TestParseLogLevel_Table(t *testing.T) {
	type c struct {
		in   string
		want int
		ok   bool
	}
	for _, tc := range []c{
		{"", levelInfo, true},
		{"info", levelInfo, true},
		{"INFO", levelInfo, true},
		{"  debug ", levelDebug, true},
		{"warn", levelInfo, true},
		{"error", levelError, true},
		{"quiet", levelQuiet, true},
		{"off", levelQuiet, true},
		{"调试", levelDebug, true},
		{"错误", levelError, true},
		{"everything", levelInfo, false},
		{"3", levelInfo, false},
	} {
		got, ok := parseLogLevel(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseLogLevel(%q) = (%d,%v), want (%d,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestLogHelpers_HonourLevel(t *testing.T) {
	buf := captureLogOutput(t)
	for _, c := range []struct {
		level  int
		prints []string // 这个级别下应该出现的标记
		quiet  []string // 不该出现的
	}{
		{levelQuiet, []string{"E"}, []string{"W", "I", "D"}},
		{levelError, []string{"E", "W"}, []string{"I", "D"}},
		{levelInfo, []string{"E", "W", "I"}, []string{"D"}},
		{levelDebug, []string{"E", "W", "I", "D"}, nil},
	} {
		buf.Reset()
		logLevel = c.level
		logErrorf("E")
		logWarnf("W")
		logInfof("I")
		logDebugf("D")
		s := buf.String()
		for _, want := range c.prints {
			if !strings.Contains(s, want) {
				t.Errorf("级别 %d：应看到 %q，实际 %q", c.level, want, s)
			}
		}
		for _, not := range c.quiet {
			if strings.Contains(s, not) {
				t.Errorf("级别 %d：不该看到 %q，实际 %q", c.level, not, s)
			}
		}
	}
}

func TestLogName_RoundTrip(t *testing.T) {
	for lvl, want := range map[int]string{levelQuiet: "quiet", levelError: "error", levelInfo: "info", levelDebug: "debug", 99: "info"} {
		if got := logName(lvl); got != want {
			t.Errorf("logName(%d) = %q, want %q", lvl, got, want)
		}
	}
}

// ---------------- 环形缓冲 ----------------

func TestLogRing_SplitsLinesAndKeepsTail(t *testing.T) {
	r := &logRing{}
	prev := logRingSize
	logRingSize = 3
	t.Cleanup(func() { logRingSize = prev })

	n, err := r.Write([]byte("一行\n两部")) // 中文按字节数：6 + 1 + 6 = 13
	if err != nil || n != 13 {
		t.Fatalf("Write 返回 (%d,%v)", n, err)
	}
	if _, err := r.Write([]byte("分\n第三行\n第四行\n")); err != nil {
		t.Fatalf("第二段 Write 失败: %v", err)
	}
	lines, latest := r.snapshot(0, 0)
	if latest != 4 {
		t.Fatalf("seq 应数到 4，实际 %d", latest)
	}
	if len(lines) != 3 {
		t.Fatalf("只该留最近 %d 行，实际 %d: %+v", logRingSize, len(lines), lines)
	}
	if lines[0].Text != "两部分" {
		t.Errorf("跨 Write 的半行应拼起来，第一行 = %q", lines[0].Text)
	}
	if lines[2].Seq != 4 {
		t.Errorf("序号要连续递增，最后一行 seq = %d", lines[2].Seq)
	}
}

func TestLogRing_RedactsCredentialsAndIgnoresBlank(t *testing.T) {
	r := &logRing{}
	_, _ = r.Write([]byte("git: fatal: unable to access 'https://caizh:ghp_SECRET@github.com/x.git/'\n\n   \n"))
	lines, _ := r.snapshot(0, 0)
	if len(lines) != 1 {
		t.Fatalf("空行与只有空白的行不该入缓冲，实际 %d 条: %+v", len(lines), lines)
	}
	if strings.Contains(lines[0].Text, "ghp_SECRET") {
		t.Errorf("令牌必须在环形缓冲里就被抹掉: %q", lines[0].Text)
	}
}

func TestLogRing_BoundsUnboundedPending(t *testing.T) {
	r := &logRing{}
	big := bytes.Repeat([]byte("x"), 70*1024) // 没有换行的超大输出
	if _, err := r.Write(big); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(r.pending) > 64*1024 {
		t.Errorf("半行缓冲必须封顶，实际 %d B", len(r.pending))
	}
}

func TestLogRing_SnapshotSinceAndLimit(t *testing.T) {
	r := &logRing{}
	for i := 0; i < 5; i++ {
		_, _ = r.Write([]byte(fmt.Sprintf("L%d\n", i)))
	}
	inc, latest := r.snapshot(3, 0)
	if len(inc) != 2 || inc[0].Text != "L3" {
		t.Errorf("since=3 只要 seq>3 的两行: %+v", inc)
	}
	if latest != 5 {
		t.Errorf("latest = %d, want 5", latest)
	}
	tail, _ := r.snapshot(0, 2)
	if len(tail) != 2 || tail[1].Text != "L4" {
		t.Errorf("limit=2 要最后两条: %+v", tail)
	}
}

// ---------------- setupLogging：级别、文件、轮转 ----------------

func TestSetupLogging_BadLevelWarnsAndFallsBack(t *testing.T) {
	buf := captureLogOutput(t)
	note, err := setupLogging("everything", "")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if logLevel != levelInfo {
		t.Errorf("认不出的级别要退回 info，实际 %s", logName(logLevel))
	}
	if !strings.Contains(buf.String(), envLogLevel) {
		t.Errorf("要警告一句说明是哪个变量：\n%s", buf.String())
	}
	if !strings.Contains(note, "级别 info") {
		t.Errorf("返回的说明里要有级别：\n%s", note)
	}
}

func TestSetupLogging_WritesFileAndRotates(t *testing.T) {
	buf := captureLogOutput(t)
	dir := t.TempDir()
	// setupLogging 会把日志文件句柄挂在进程上；t.Cleanup 是后注册先跑，
	// 所以这一行必须写在 t.TempDir() 之后，否则删临时目录时句柄还悬着（Windows 上必失败）。
	t.Cleanup(func() { _, _ = setupLogging("info", "") })
	path := filepath.Join(dir, "sub", "server.log")
	// 先把轮转阈值压小，否则得写满 2 MiB 才能验到换文件。
	rf := &rotatingFile{path: path, maxBytes: 40}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	rf.f = f
	for i := 0; i < 5; i++ {
		if _, err := rf.Write([]byte("0123456789abcdefghij\n")); err != nil {
			t.Fatalf("第 %d 次写失败: %v", i, err)
		}
	}
	rf.Close()
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Errorf("超过阈值后应轮转出 .1：%v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 || len(data) > 80 {
		t.Errorf("新文件里只该有轮转之后的内容，实际 %d B", len(data))
	}
	_ = buf

	if _, err := setupLogging("debug", path); err != nil {
		t.Fatalf("已存在的日志文件应能接着写: %v", err)
	}
	if logLevel != levelDebug {
		t.Errorf("setupLogging 应把级别设成 debug")
	}
}

func TestSetupLogging_BadFileIsError(t *testing.T) {
	captureLogOutput(t)
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := setupLogging("info", filepath.Join(blocker, "nested", "log.txt")); err == nil {
		t.Fatal("父目录是个文件时 MkdirAll 必失败，setupLogging 要把这个错误回给调用方")
	}
}

func TestSetupLogging_SlowThresholdFromEnv(t *testing.T) {
	captureLogOutput(t)
	t.Setenv(envLogSlowMs, "500")
	if _, err := setupLogging("info", ""); err != nil {
		t.Fatal(err)
	}
	if logSlowAt != 500*time.Millisecond {
		t.Errorf("logSlowAt = %v, want 500ms", logSlowAt)
	}
	t.Setenv(envLogSlowMs, "很快")
	if _, err := setupLogging("info", ""); err != nil {
		t.Fatal(err)
	}
	if logSlowAt != 500*time.Millisecond {
		t.Errorf("认不出的慢阈值应保持上一次的值 %v，实际 %v", 500*time.Millisecond, logSlowAt)
	}
}

// ---------------- GET /api/logs ----------------

func TestHandleLogs_ShapeMethodAndIncrement(t *testing.T) {
	captureLogOutput(t)
	_, before := recentLogs.snapshot(0, 0)
	_, _ = recentLogs.Write([]byte("给 /api/logs 的一条用例行\n"))

	rec := gitCall(t, handleLogs, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var v struct {
		Lines  []ringLine `json:"lines"`
		Latest int        `json:"latest"`
		Level  string     `json:"level"`
		Kept   int        `json:"kept"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("响应体解析失败: %v (%s)", err, rec.Body.String())
	}
	if v.Latest <= before {
		t.Errorf("latest 应往前走：%d > %d", v.Latest, before)
	}
	if v.Kept != logRingSize || v.Level == "" {
		t.Errorf("kept / level 字段没给全: %+v", v)
	}
	var hit bool
	for _, l := range v.Lines {
		if strings.Contains(l.Text, "给 /api/logs 的一条用例行") {
			hit = true
		}
	}
	if !hit {
		t.Errorf("刚写的一行没在响应里: %+v", v.Lines)
	}

	// since 增量：只回比游标新的行
	rec2 := gitCall(t, handleLogs, http.MethodGet, "")
	rec3 := httptest.NewRecorder()
	r3 := httptest.NewRequest(http.MethodGet, "/api/logs?since="+fmt.Sprint(v.Latest), nil)
	handleLogs(rec3, r3)
	if len(rec3.Body.String()) >= len(rec2.Body.String()) && strings.Contains(rec3.Body.String(), "给 /api/logs") {
		t.Errorf("since=%d 之后不该再回这一行: %s", v.Latest, rec3.Body.String())
	}

	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := gitCall(t, handleLogs, m, "")
		if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Body.String(), "GET only") {
			t.Errorf("%s 应 405 GET only，实际 %d %s", m, rec.Code, rec.Body.String())
		}
	}
}

// ---------------- 访问日志中间件 ----------------

func TestWithAccessLog_WhatGetsLogged(t *testing.T) {
	buf := captureLogOutput(t)
	logLevel = levelInfo
	logSlowAt = 20 * time.Millisecond

	handler := withAccessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/frp/status" {
			time.Sleep(40 * time.Millisecond)
		}
		if r.URL.Path == "/api/git/commit" {
			writeErr(w, http.StatusConflict, "busy")
			return
		}
		_, _ = w.Write([]byte("0123456789"))
	}))

	hit := func(path string) {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	buf.Reset()
	hit("/api/git/clone-status") // 轮询、200、很快 → 不该出现在 info 级日志里
	if s := buf.String(); strings.Contains(s, "[http]") {
		t.Errorf("轮询接口在正常情况下不该刷日志:\n%s", s)
	}

	buf.Reset()
	hit("/api/frp/status") // 轮询但慢 → 一定要记
	if s := buf.String(); !strings.Contains(s, "[http]") || !strings.Contains(s, "慢") {
		t.Errorf("慢请求必须记一行:\n%s", s)
	}

	buf.Reset()
	hit("/api/git/commit") // 非 2xx → 记，并标出来
	if s := buf.String(); !strings.Contains(s, "409") || !strings.Contains(s, "非 2xx") {
		t.Errorf("非 2xx 必须记并标出:\n%s", s)
	}

	buf.Reset()
	hit("/api/git/push?x=1") // 长时间操作：到达 + 结束各一行
	s := buf.String()
	if !strings.Contains(s, "开始") || strings.Count(s, "[http]") < 1 {
		t.Errorf("长时间操作要有「开始」这一行（只记结束的话，卡住的请求在日志里是隐形的）:\n%s", s)
	}

	buf.Reset()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/git/push?path=https://u:tok@evil/x.md", nil))
	if s := buf.String(); strings.Contains(s, "tok@evil") || strings.Contains(s, ":tok") {
		t.Errorf("查询串里的凭据必须脱敏:\n%s", s)
	}

	// 级别低于 info：整个中间件直通，不留一行。
	buf.Reset()
	logLevel = levelError
	hit("/api/git/push")
	if s := buf.String(); strings.Contains(s, "[http]") {
		t.Errorf("error 级别下访问日志应完全关闭:\n%s", s)
	}
}

func TestStatusWriter_CapturesCodeAndBytes(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec, code: 200}
	_, _ = sw.Write([]byte("abc"))
	sw.WriteHeader(http.StatusTeapot) // 已经写出去了，状态码不该被改
	if sw.code != 200 {
		t.Errorf("首次 Write 应把状态定为 200，实际 %d", sw.code)
	}
	if sw.bytes != 3 {
		t.Errorf("bytes = %d, want 3", sw.bytes)
	}

	rec2 := httptest.NewRecorder()
	sw2 := &statusWriter{ResponseWriter: rec2, code: 200}
	sw2.WriteHeader(http.StatusNotFound)
	sw2.Flush()
	if sw2.code != 404 {
		t.Errorf("显式 WriteHeader 要记下来，实际 %d", sw2.code)
	}
}

func TestIsPollPathAndLongOp(t *testing.T) {
	for _, p := range []string{"/healthz", "/api/auth-status", "/api/frp/status", "/api/git/clone-status", "/api/git/op-status", "/api/logs"} {
		if !isPollPath(p) {
			t.Errorf("%s 应算轮询接口", p)
		}
	}
	for _, p := range []string{"/api/file", "/api/git/push"} {
		if isPollPath(p) {
			t.Errorf("%s 不该算轮询接口", p)
		}
	}
	for _, p := range []string{"/api/git/clone", "/api/git/fetch", "/api/git/pull", "/api/git/push", "/api/git/ls-remote"} {
		if !isLongOp(p) {
			t.Errorf("%s 是长时间操作，到达就得记一行", p)
		}
	}
	if isLongOp("/api/git/status") {
		t.Errorf("status 是本地命令，不该按长时间操作对待")
	}
}

func TestClientIP_StripsPort(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/logs", nil)
	r.RemoteAddr = "172.19.0.5:34567"
	if got := clientIP(r); got != "172.19.0.5" {
		t.Errorf("clientIP = %q", got)
	}
	r.RemoteAddr = "no-port-here"
	if got := clientIP(r); got != "no-port-here" {
		t.Errorf("没有端口时原样返回，实际 %q", got)
	}
}

func TestFmtDurGo(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{820 * time.Millisecond, "820ms"},
		{4 * time.Second, "4.0 秒"},
		{80 * time.Second, "1 分 20 秒"},
		{2 * time.Hour, "2 小时 0 分"},
	} {
		if got := fmtDurGo(c.d); got != c.want {
			t.Errorf("fmtDurGo(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// ---------------- 日志文件不泄漏到别处：确认 -log-file 走的是追加而不是截断 ----------------

func TestRotatingFile_Appends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(path, []byte("旧的\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	rf := &rotatingFile{path: path, f: f, maxBytes: 1 << 20}
	if st, err := f.Stat(); err == nil {
		rf.size = st.Size()
	}
	if _, err := rf.Write([]byte("新的\n")); err != nil {
		t.Fatal(err)
	}
	rf.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "旧的\n新的\n" {
		t.Errorf("必须追加，不能把历史截掉: %q", string(data))
	}
}

// ---------------- rotatingFile.Write 的三条失败路径 ----------------

func TestRotatingFile_WriteErrorBranches(t *testing.T) {
	buf := captureLogOutput(t)
	dir := t.TempDir()

	// 句柄没打开：一定回错误（log.Fatal 撞上 nil 会当场炸）。
	rf := &rotatingFile{path: filepath.Join(dir, "a.log"), maxBytes: 16}
	if _, err := rf.Write([]byte("hi\n")); err == nil || !strings.Contains(err.Error(), "log file not open") {
		t.Fatalf("nil 句柄要回 not-open 错误，实际 %v", err)
	}

	// Rename 失败（w.path 指向的那条路径压根不在）但重新打开成功：记一行警告，继续把这一条写进新文件。
	// （不能用「真改名一个还被句柄占着的日志文件」来造失败：Windows 上重命名打开中的文件本身就会被拒。）
	p := filepath.Join(dir, "b.log") // 句柄真身在 b.log
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	ghost := filepath.Join(dir, "b-renamed-away.log") // w.path：一条不存在的路径
	rf2 := &rotatingFile{path: ghost, f: f, size: 8, maxBytes: 16}
	if _, err := rf2.Write([]byte("0123456789\n")); err != nil {
		t.Fatalf("Rename 失败但重开成功时必须继续写: %v", err)
	}
	rf2.Close()
	if s := buf.String(); !strings.Contains(s, "日志轮转失败") {
		t.Errorf("Rename 失败要警告一行，实际日志:\n%s", s)
	}
	if data, err := os.ReadFile(ghost); err != nil || string(data) != "0123456789\n" {
		t.Errorf("轮转后的新文件应只含新内容: %q %v", data, err)
	}

	// Rename 失败且重新打开也失败（日志的上级目录不存在）：错误原样交给调用方，并记一行警告。
	f3, err := os.OpenFile(filepath.Join(dir, "c.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	rf3 := &rotatingFile{path: filepath.Join(dir, "no-such-dir", "c.log"), f: f3, size: 8, maxBytes: 16}
	if _, err := rf3.Write([]byte("0123456789\n")); err == nil {
		t.Fatal("重开失败必须把错误交回调用方")
	}
	if s := buf.String(); !strings.Contains(s, "重新打开日志文件失败") {
		t.Errorf("重开失败要警告一行，实际日志:\n%s", s)
	}
}

// setupLogging：MkdirAll 能过、OpenFile 过不去（日志路径撞上已存在的目录）→ 报错回调用方。
func TestSetupLogging_FileOpenFails(t *testing.T) {
	captureLogOutput(t)
	dir := t.TempDir()
	asDir := filepath.Join(dir, "log-is-a-dir")
	if err := os.Mkdir(asDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := setupLogging("info", asDir); err == nil || !strings.Contains(err.Error(), "日志文件打不开") {
		t.Fatalf("OpenFile 失败要回「日志文件打不开」错误，实际 %v", err)
	}
}

// ---------------- handleLogs：负 since 夹成 0、limit 超 500 夹取 ----------------

func TestHandleLogs_NegativeSinceAndLimitClamp(t *testing.T) {
	captureLogOutput(t)
	prevR, prevSize := recentLogs, logRingSize
	recentLogs = &logRing{}
	logRingSize = 600 // 让环形缓冲装得下 600 行，500 的夹取才真的咬到
	t.Cleanup(func() { recentLogs, logRingSize = prevR, prevSize })
	for i := 0; i < 600; i++ {
		_, _ = recentLogs.Write([]byte(fmt.Sprintf("L%03d\n", i)))
	}

	rec := httptest.NewRecorder()
	handleLogs(rec, httptest.NewRequest(http.MethodGet, "/api/logs?since=-7&limit=9999", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var v struct {
		Lines  []ringLine `json:"lines"`
		Latest int        `json:"latest"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Lines) != 500 {
		t.Errorf("limit 9999 要夹到 500，实际 %d 行", len(v.Lines))
	}
	if v.Latest != 600 {
		t.Errorf("latest = %d, want 600", v.Latest)
	}
	if len(v.Lines) > 0 && v.Lines[0].Text != "L100" {
		t.Errorf("夹取后要留最新的 500 行（首行 L100），实际首行 %q", v.Lines[0].Text)
	}
}

// ---------------- withAccessLog：客户端提前断开、debug 级下的轮询行 ----------------

func TestWithAccessLog_ClientGoneIsFlagged(t *testing.T) {
	buf := captureLogOutput(t)
	logLevel = levelInfo
	logSlowAt = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/api/file?name=ch01.md", nil).WithContext(ctx)
	h := withAccessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel() // 浏览器 / 反代提前把连接掐了
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte("ok"))
	}))
	h.ServeHTTP(httptest.NewRecorder(), r)

	s := buf.String()
	if !strings.Contains(s, "（客户端已断开）") {
		t.Errorf("上下文已取消时那一行必须写明「（客户端已断开）」:\n%s", s)
	}
	if !strings.Contains(s, "慢") {
		t.Errorf("超阈值仍要标慢:\n%s", s)
	}

	// 轮询接口在 debug 级下记一行（info 级保持安静，由既有用例钉住）。
	buf.Reset()
	logLevel = levelDebug
	h2 := withAccessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("x"))
	}))
	h2.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/git/op-status", nil))
	if s := buf.String(); !strings.Contains(s, "/api/git/op-status") {
		t.Errorf("debug 级下轮询也要记一行:\n%s", s)
	}
}
