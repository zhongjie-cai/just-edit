// logging.go —— 日志基础设施与 HTTP 访问日志。
//
// 为什么要有这一份：NAS / 容器部署时人不在终端旁边，「点了推送没反应」这种问题
// 只能靠服务器自己说清楚。所以这里提供三件事：
//   1) 级别开关（quiet / error / info / debug）：默认 info 记下所有关键事件，debug 再补每条 git 命令与每个请求；
//   2) 内存环形缓冲 + GET /api/logs：不用进容器、不用 docker logs，网页上就能看最近几百行；
//   3) HTTP 访问日志：慢请求、非 2xx、以及「长时间操作」的**到达**与**结束**都记一行，
//      这样「到底有没有收到这次 push」不再靠猜。
//
// 约定：所有正文自带子系统标签（[boot] [git] [http] [auth] [api] [frp]），
// 方便在 docker logs 里 grep；写进环形缓冲的每一行再过一次 redactCred，
// 万一哪天某个上游把 https://user:token@host 打出来，也不会顺着 /api/logs 漏出去。

package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 配置名：与其它配置同口径（命令行参数 > 环境变量 > 默认值）。
const (
	envLogLevel  = "JUST_EDIT_LOG_LEVEL"
	envLogFile   = "JUST_EDIT_LOG_FILE"
	envLogSlowMs = "JUST_EDIT_LOG_SLOW_MS"

	flagLogLevel = "log-level"
	flagLogFile  = "log-file"
)

// 日志级别（数值越大越啰嗦）。
const (
	levelQuiet = 0 // 只留错误（logErrorf 一定出）
	levelError = 1 // 错误 + 警告
	levelInfo  = 2 // 默认：再加关键事件（每个 git 失败、慢请求、登录失败）
	levelDebug = 3 // 全部细节：每条 git 命令、每个 HTTP 请求（含轮询）
)

var (
	logLevel = levelInfo
	// logSlowAt：超过这个时长的请求一定记一行（默认 1 秒）。
	logSlowAt = time.Second
	// logRingSize：/api/logs 能回溯多少行。
	logRingSize = 400
	// currentLogFile：-log-file 打开的那个句柄（换 / 关时用得上，也避免 Windows 上句柄悬着）。
	currentLogFile *rotatingFile
)

// logKind 把 "info" / "DEBUG" / "调试" 这类写法折成级别；认不出来返回 ok=false。
func parseLogLevel(s string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return levelInfo, true
	case "quiet", "off", "none", "silent", "静默":
		return levelQuiet, true
	case "error", "err", "fatal", "错误":
		return levelError, true
	case "warn", "warning", "info", "information", "默认":
		return levelInfo, true
	case "debug", "trace", "verbose", "调试":
		return levelDebug, true
	}
	return levelInfo, false
}

func logName(l int) string {
	switch l {
	case levelQuiet:
		return "quiet"
	case levelError:
		return "error"
	case levelDebug:
		return "debug"
	default:
		return "info"
	}
}

// 四个级别门：写日志的地方只用这四个（别处一律走 logInfo，保证 -log-level 真的管用）。
// logErrorf 一定出：quiet 的含义是「只留错误」，不是「什么都不说」。
func logErrorf(format string, a ...any) { log.Printf(format, a...) }
func logWarnf(format string, a ...any) {
	if logLevel >= levelError {
		log.Printf(format, a...)
	}
}
func logInfof(format string, a ...any) {
	if logLevel >= levelInfo {
		log.Printf(format, a...)
	}
}
func logDebugf(format string, a ...any) {
	if logLevel >= levelDebug {
		log.Printf(format, a...)
	}
}

// ---------------- 内存环形缓冲：/api/logs 的数据源 ----------------

type ringLine struct {
	Seq  int    `json:"seq"`
	At   string `json:"at"`
	Text string `json:"text"`
}

// logRing 是挂在 std log 输出上的一个 io.Writer：按行切、只留最近 logRingSize 行。
// 做成 Writer 而不是让每处调用去登记，是因为这样**所有**日志（包括 frpc 转发的行、
// 以后新加的行）自动可回溯，不需要谁记得调登记函数。
type logRing struct {
	mu      sync.Mutex
	seq     int
	lines   []ringLine
	pending []byte
}

func (r *logRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = append(r.pending, p...)
	for {
		i := bytes.IndexByte(r.pending, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(r.pending[:i]), "\r")
		r.pending = r.pending[i+1:]
		if strings.TrimSpace(line) == "" {
			continue
		}
		r.seq++
		r.lines = append(r.lines, ringLine{
			Seq: r.seq,
			// 用**本地时间**：std log 的行首时间戳也是本地时间（log.LstdFlags），
			// 这里若用 UTC，界面上就会出现「一行两个时间戳、还差几个时区」的怪相。
			At:   time.Now().Format("2006-01-02 15:04:05.000"),
			Text: redactCred(line), // 兜底：绝不让令牌顺着 /api/logs 漏出去
		})
		if len(r.lines) > logRingSize {
			r.lines = r.lines[len(r.lines)-logRingSize:]
		}
	}
	// 上游要是不换行（比如某个库直接往 logger 里灌二进制），别让 pending 无界增长。
	if len(r.pending) > 64*1024 {
		r.pending = nil
	}
	return len(p), nil
}

// snapshot 取 seq 大于 since 的行（since=0 = 全部），最多 limit 行，另给最新序号。
func (r *logRing) snapshot(since, limit int) ([]ringLine, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []ringLine{}
	for _, l := range r.lines {
		if l.Seq > since {
			out = append(out, l)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, r.seq
}

var recentLogs = &logRing{}

// ---------------- 可选的日志文件（带一次轮转） ----------------

// rotatingFile 在超过 maxBytes 时把当前文件改名成 <path>.1 再开新的：
// 只留一份历史。日志写在 NAS 卷里时这点很重要 —— 无限涨下去迟早把卷撑满。
type rotatingFile struct {
	mu       sync.Mutex
	path     string
	f        *os.File
	size     int64
	maxBytes int64
}

func (w *rotatingFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, fmt.Errorf("log file not open")
	}
	if w.size+int64(len(p)) > w.maxBytes {
		_ = w.f.Close()
		if err := os.Rename(w.path, w.path+".1"); err != nil {
			logWarnf("[boot] 日志轮转失败（%s → %s.1）：%v", w.path, w.path, err)
		}
		f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			logWarnf("[boot] 重新打开日志文件失败（%s）：%v", w.path, err)
			return 0, err
		}
		w.f = f
		w.size = 0
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingFile) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
}

// setupLogging 装配日志：级别、可选文件、时间戳精度、环形缓冲。
// 返回一句给启动日志用的说明。参数已经按「参数 > 环境变量」合并好（main.go 负责）。
func setupLogging(level, file string) (string, error) {
	lvl, ok := parseLogLevel(level)
	if !ok {
		logWarnf("警告：%s=%q 认不出（可用 quiet / error / info / debug），按 info 处理", envLogLevel, level)
		lvl = levelInfo
	}
	logLevel = lvl
	if raw := strings.TrimSpace(os.Getenv(envLogSlowMs)); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
			logSlowAt = time.Duration(ms) * time.Millisecond
		} else if err != nil {
			logWarnf("警告：%s=%q 不是毫秒数，按 %s 处理", envLogSlowMs, raw, logSlowAt)
		}
	}
	// 微秒精度：一次 push 里「git 开始」与「HTTP 结束」两行能不能对上，全靠这个。
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	// 换文件时先关掉上一个句柄（Windows 上留着句柄会让目录删不掉，测试里就会现原形）。
	if currentLogFile != nil {
		currentLogFile.Close()
		currentLogFile = nil
	}
	out := io.MultiWriter(os.Stderr, recentLogs)
	note := "stderr"
	if p := strings.TrimSpace(file); p != "" {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", fmt.Errorf("日志目录建不出来（%s）：%w", filepath.Dir(p), err)
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			return "", fmt.Errorf("日志文件打不开（%s）：%w", p, err)
		}
		rf := &rotatingFile{path: p, f: f, maxBytes: 2 << 20}
		if st, err := f.Stat(); err == nil {
			rf.size = st.Size()
		}
		out = io.MultiWriter(out, rf)
		currentLogFile = rf
		note = p + "（超过 2 MiB 轮转一份 .1）"
	}
	log.SetOutput(out)
	return fmt.Sprintf("级别 %s，写到 %s，最近 %d 行可通过 /api/logs 回看，慢请求阈值 %s",
		logName(logLevel), note, logRingSize, logSlowAt), nil
}

// ---------------- GET /api/logs ----------------

// handleLogs 把环形缓冲里的最近日志给界面：?since=<seq> 增量取，?limit= 限制条数（≤500）。
// 走 /api/ 子树，所以启用了登录时它同样要登录；内容已按行脱敏（见 logRing.Write）。
func handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	q := r.URL.Query()
	since, _ := strconv.Atoi(q.Get("since"))
	if since < 0 {
		since = 0
	}
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 {
		limit = logRingSize
	}
	if limit > 500 {
		limit = 500
	}
	lines, latest := recentLogs.snapshot(since, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"lines":  lines,
		"latest": latest,
		"level":  logName(logLevel),
		"kept":   logRingSize,
	})
}

// ---------------- HTTP 访问日志 ----------------

// statusWriter 记下一次响应的状态码与字节数（http.ResponseWriter 本身不暴露这两样）。
type statusWriter struct {
	http.ResponseWriter
	code    int
	bytes   int
	started bool
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.started {
		s.code, s.started = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if !s.started {
		s.code, s.started = 200, true
	}
	n, err := s.ResponseWriter.Write(p)
	s.bytes += n
	return n, err
}

// Flush 透传：万一以后有流式接口，中间件不该把它堵住（http.Flusher 断在包装层后面很常见）。
func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// isPollPath 是前端在定时轮的那几个接口。默认不记（每台开着的页面每 6 秒一条，
// 会把真正有用的行冲走），但慢了或出错了就一定记。
func isPollPath(p string) bool {
	switch p {
	case "/healthz", "/api/auth-status", "/api/frp/status", "/api/git/clone-status", "/api/git/op-status", "/api/logs":
		return true
	}
	return false
}

// isLongOp 是「可能要跑很久」的接口。这些一定记两条：**到达**一条、**结束**一条 ——
// 只记结束那条的话，卡住的请求在现场上是完全隐形的，而这正是本次要解决的问题。
func isLongOp(p string) bool {
	switch p {
	case "/api/git/clone", "/api/git/fetch", "/api/git/pull", "/api/git/push", "/api/git/ls-remote":
		return true
	}
	return false
}

// clientIP 取对端地址（去掉端口）。不解析 X-Forwarded-For：那东西谁都能写，
// 记进日志只会污染现场。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// withAccessLog 是最外层中间件：每个请求一行（轮询除外），非 2xx 与慢请求标出来。
func withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if logLevel < levelInfo {
			next.ServeHTTP(w, r)
			return
		}
		path := redactCred(r.URL.RequestURI())
		if isLongOp(r.URL.Path) {
			logInfof("[http] → %s %s 开始（from %s）", r.Method, path, clientIP(r))
		}
		start := now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		d := now().Sub(start)
		slow := d >= logSlowAt
		bad := sw.code >= 400
		switch {
		case isPollPath(r.URL.Path) && !slow && !bad:
			logDebugf("[http] %s %s → %d %s (%d B)", r.Method, path, sw.code, fmtDurGo(d), sw.bytes)
		case bad || slow:
			flag := ""
			if bad {
				flag = " ← 非 2xx"
			}
			if slow {
				flag += fmt.Sprintf(" ← 慢（阈值 %s）", logSlowAt)
			}
			if r.Context().Err() != nil {
				// 浏览器/Frp/反代提前把连接掐了：服务器这边还在跑，现场得写清楚。
				flag += "（客户端已断开）"
			}
			logInfof("[http] %s %s → %d %s (%d B, from %s)%s", r.Method, path, sw.code, fmtDurGo(d), sw.bytes, clientIP(r), flag)
		default:
			logDebugf("[http] %s %s → %d %s (%d B)", r.Method, path, sw.code, fmtDurGo(d), sw.bytes)
		}
	})
}

// fmtDurGo 把时长写成人类一眼能读的形式（界面里的 fmtDur 是同一口径的 JS 版）。
func fmtDurGo(d time.Duration) string {
	switch {
	case d < time.Second:
		return d.Round(time.Millisecond).String()
	case d < time.Minute:
		return fmt.Sprintf("%.1f 秒", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%d 分 %d 秒", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%d 小时 %d 分", int(d.Hours()), int(d.Minutes())%60)
	}
}
