package main

// main.go 的单元测试。
// withCORS 直接测；main() 用 gomocker v2 把「会真干活」的部件全部打桩（flag 注册与解析、
// 子进程、文件系统、HTTP 监听、进程信号、frpc 拉起与收拢、log.Fatal / os.Exit），
// 这样 main() 的每条分支都能在测试进程里跑完而不真的起服务、不动磁盘、不起 frpc。
//
// 跑法（必须带 -gcflags=all=-l，否则打桩不生效）：
//
//	go test -gcflags=all=-l -coverprofile=coverage_main.out github.com/zhongjie-cai/just-edit
//	go tool cover -func=coverage_main.out

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/zhongjie-cai/gomocker/v2"
)

// keepGlobalsRestored 还原 main() 会读写的包级变量，避免污染其它测试。
func keepGlobalsRestored(t *testing.T) {
	t.Helper()
	oldRoot, oldGit, oldCred := rootDir, isGitRepo, gitCredStore
	oldAuth := authEnabled
	oldAuthUser, oldAuthPass := authUser, authPass
	oldLevel, oldSlow := logLevel, logSlowAt
	oldFlags, oldOut := log.Flags(), log.Writer()
	t.Cleanup(func() {
		rootDir, isGitRepo, gitCredStore = oldRoot, oldGit, oldCred
		authEnabled, authUser, authPass = oldAuth, oldAuthUser, oldAuthPass
		// main() 里的 setupLogging 会换掉全局 logger 的输出口与时间戳精度，还有级别门。
		logLevel, logSlowAt = oldLevel, oldSlow
		log.SetFlags(oldFlags)
		log.SetOutput(oldOut)
	})
}

// clearStartupEnv 把启动相关的变量钉成空，避免测试被开发机上的真实环境变量影响。
func clearStartupEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envRoot, "")
	t.Setenv(envAddr, "")
	t.Setenv(envFrpcConfig, "")
	t.Setenv(helperEnvUser, "")
	t.Setenv(helperEnvPass, "")
	t.Setenv(helperEnvHost, "")
	t.Setenv(envLoginUser, "")
	t.Setenv(envLoginPass, "")
	t.Setenv(envLogLevel, "")
	t.Setenv(envLogFile, "")
	t.Setenv(envLogSlowMs, "")
	t.Setenv(envGitRemoteTimeout, "")
	t.Setenv(envGitLowSpeed, "")
}

// stubStartupBoilerplate 打桩 main() 开头那段「读参数 + 装日志」的固定动作。
// visitCallback 为 true 时，flag.Visit 的桩会把真回调叫起来一次（覆盖 main 里那个闭包）。
// stubStartupBoilerplate 打桩 main() 开头那段「读参数」的固定动作。
// visitCallback 为 true 时，flag.Visit 的桩会把真回调叫起来一次（覆盖 main 里那个闭包）。
//
// 不桩 log.Printf：启动日志不止一条（config / 日志装配 / git 现场 / 时限），
// 钉死条数只会让加一行日志就得改测试；这些用例也不看日志内容。
func stubStartupBoilerplate(m gomocker.Mocker, visitCallback bool) {
	m.Stub(flag.StringVar).Returns().Times(7) // root / addr / frpc-config / login / password / log-level / log-file
	m.Stub(flag.Parse).Returns().Once()
	if visitCallback {
		m.Mock(flag.Visit).Expects(gomocker.Anything()).Returns().
			SideEffects(gomocker.ParamSideEffect[func(*flag.Flag)](0, 1, func(visit func(*flag.Flag)) {
				visit(&flag.Flag{Name: "root"})
			})).Once()
	} else {
		m.Stub(flag.Visit).Returns().Once()
	}
}

// stubStartupTail 打桩 main() 后半段（静态资源 / frpc / 信号 / 监听），
// 让被 log.Fatal 或 os.Exit 打断后继续往下走的 main() 依旧不会真干活。
// 监听现在跑在 main 里的 goroutine：Stub 返回后 serveDone 收到值，main 的 select 走「服务退出」分支收尾。
func stubStartupTail(m gomocker.Mocker, listenErr error) {
	m.Stub(fs.Sub).Returns(os.DirFS(os.TempDir()), nil).Once()
	m.Stub(startFrpc).Returns().Once()
	m.Stub(signal.Notify).Returns().Once()
	m.Stub((*http.Server).ListenAndServe).Returns(listenErr).Once()
}

// stubShutdownFlow 把 Shutdown 与 ListenAndServe 桩成「真在监听」的配套行为：
// ListenAndServe 阻塞到 Shutdown 被调过才返回 http.ErrServerClosed（真服务的语义就是这一来一回），
// main 的 select 因此在「信号」与「serveDone」之间不会赛跑，用例完全确定。
// shutdownErr 用来模拟优雅关闭超时（context.DeadlineExceeded）等情形。
func stubShutdownFlow(m gomocker.Mocker, shutdownErr error, shutdownCalled chan struct{}) {
	m.Mock((*http.Server).Shutdown).Expects(gomocker.Anything(), gomocker.Anything()).Returns(shutdownErr).
		SideEffects(gomocker.GeneralSideEffect(0, func() { close(shutdownCalled) })).Once()
	m.Mock((*http.Server).ListenAndServe).Expects(gomocker.Anything()).Returns(http.ErrServerClosed).
		SideEffects(gomocker.GeneralSideEffect(0, func() { <-shutdownCalled })).Once()
}

// stubNotifyWithSignal 桩 signal.Notify：捕获 main 注册的信号通道，并当场喂一个 SIGTERM。
// 通道由 main 自己创建、缓冲 1，发送不会阻塞；main 到 select 时信号已经在队列里。
// （新 main() 的优雅关闭同步跑在 main 里，信号必须在 main() 返回前送达，不能再像旧写法那样 main 返回后补发。）
func stubNotifyWithSignal(m gomocker.Mocker, sigOut *chan<- os.Signal) {
	m.Stub(signal.Notify).Returns().
		SideEffects(gomocker.ParamSideEffect[chan<- os.Signal](0, 1, func(c chan<- os.Signal) {
			*sigOut = c
			c <- syscall.SIGTERM
		})).Once()
}

// ---------------- withCORS ----------------

func TestWithCORS_preflightShortCircuitsWithNoContent(t *testing.T) {
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusTeapot)
	})

	rec := httptest.NewRecorder()
	withCORS(next).ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/api/files", nil))

	if nextCalled {
		t.Fatal("OPTIONS 预检不该走到下一个 handler")
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("预检状态码 = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "GET, POST, OPTIONS" {
		t.Fatalf("Allow-Methods = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Content-Type, Authorization, If-Content-Hash" {
		t.Fatalf("Allow-Headers = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "X-Content-Hash" {
		t.Fatalf("Expose-Headers = %q（跨源客户端要能读水位）", got)
	}
}

func TestWithCORS_normalRequestPassesThrough(t *testing.T) {
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		writeJSON(w, http.StatusOK, map[string]string{"ok": "yes"})
	})

	rec := httptest.NewRecorder()
	withCORS(next).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))

	if !nextCalled {
		t.Fatal("普通请求必须透传给下一个 handler")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("普通请求也要带 CORS 头")
	}
}

// ---------------- newMux 的 /api/ 兜底（批次 2） ----------------

// 测：未注册的 /api/* 由 "/api/" 兜底 handler 接走 → 404 + {"error":"unknown api endpoint"}
// + application/json; charset=utf-8（不再是 "/" 静态兜底那个 text/plain 的 "404 page not found"）。
func TestHandleUnknownAPI_returnsJSON404(t *testing.T) {
	rec := httptest.NewRecorder()
	handleUnknownAPI(rec, httptest.NewRequest(http.MethodGet, "/api/nope", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want application/json; charset=utf-8", ct)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if len(body) != 1 || body["error"] != "unknown api endpoint" {
		t.Fatalf("响应体 = %#v, want 只有 error: unknown api endpoint", body)
	}
}

// 测：路由表自省——"/api/" 兜底只管未注册的 /api/*，已注册接口与静态兜底都不被它抢走。
func TestNewMux_unknownAPIFallbackDoesNotShadowRegisteredRoutes(t *testing.T) {
	mux := newMux(os.DirFS(t.TempDir()))
	cases := []struct {
		target      string
		wantPattern string
	}{
		{"/api/definitely-not-registered", "/api/"},
		{"/api/", "/api/"},
		{"/api/git/nope", "/api/"},
		{"/api/annotations/nope", "/api/"},
		{"/api/file", "/api/file"}, // 精确 pattern 优先于 "/api/"
		{"/api/annotations/add", "/api/annotations/add"},
		{"/api/frp/status", "/api/frp/status"},
		{"/healthz", "/healthz"},
		{"/", "/"},
		{"/js/app.js", "/"}, // 非 /api/ 的静态路径仍然是 FileServer 的地盘
	}
	for _, c := range cases {
		_, pattern := mux.Handler(httptest.NewRequest(http.MethodGet, c.target, nil))
		if pattern != c.wantPattern {
			t.Errorf("GET %s: 路由 pattern = %q, want %q", c.target, pattern, c.wantPattern)
		}
	}
}

// 测：兜底响应同样经过 withCORS，三个 CORS 头一个都不能少。
func TestNewMux_unknownAPIResponseStillCarriesCORSHeaders(t *testing.T) {
	h := withCORS(newMux(os.DirFS(t.TempDir())))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/definitely-not-registered", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "unknown api endpoint") {
		t.Fatalf("响应体 = %q", rec.Body.String())
	}
	for k, want := range map[string]string{
		"Access-Control-Allow-Origin":   "*",
		"Access-Control-Allow-Methods":  "GET, POST, OPTIONS",
		"Access-Control-Allow-Headers":  "Content-Type, Authorization, If-Content-Hash",
		"Access-Control-Expose-Headers": "X-Content-Hash",
	} {
		if got := rec.Header().Get(k); got != want {
			t.Errorf("兜底 404 的响应头 %s = %q, want %q", k, got, want)
		}
	}
}

// ---------------- main ----------------

// 分支 1：被 git 当凭据助手拉起（<本程序> get|store|erase）时只吐凭据，不该建隧道。
// os.Exit 被打桩成「记一下退出码然后返回」，所以 main() 会继续往下走；
// 后半段全部打桩保证它不会真起服务，断言只看退出码与两个关键调用。
func TestMain_runsAsGitCredentialHelper(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	rootDir = t.TempDir()
	exitCode := -1

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(true).Once()
	m.Mock(runCredentialHelper).Expects(gomocker.Anything()).Returns(7).Once()
	m.Mock(os.Exit).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.ParamSideEffect[int](0, 1, func(code int) { exitCode = code })).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	stubStartupTail(m, nil)

	main()

	if exitCode != 7 {
		t.Fatalf("退出码 = %d, want 7（runCredentialHelper 的返回值）", exitCode)
	}
}

// 分支 2：正常启动且是 git 仓库 + 环境里预置了凭据 + 收到退出信号 → 优雅关闭整序：
// 信号到达 → Shutdown 被调 → 收 frpc → os.Exit(0)。次序用 seq 钉死（三步都在 main 自己的 goroutine 里同步发生）。
func TestMain_happyPathDetectsGitRepoAndStopsOnSignal(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	t.Setenv(helperEnvUser, "caizh")
	t.Setenv(helperEnvPass, "s3cret")
	t.Setenv(helperEnvHost, "github.com")
	rootDir = t.TempDir()
	isGitRepo = false
	gitCredStore = nil

	var sigCh chan<- os.Signal
	startedFrpcWith := "unset"
	shutdownCalled := make(chan struct{})
	seq := []string{}
	exitCode := -1

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, true) // flag.Visit 里把真回调叫起来：explicit["root"] = true
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns(`C:\Program Files\Git\bin\git.exe`, nil).Once()
	m.Mock(runGit).Expects("rev-parse", "--is-inside-work-tree").Returns("true\n", "", nil).Once()
	// 启动自检（git 版本 / 目录属主 / 远端 / 时限）不是这个用例的关注点：桩成空操作。
	m.Stub(logGitEnv).Returns().Once()
	m.Stub(logGitLimits).Returns().Once()
	m.Mock(startFrpc).Expects("").Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { startedFrpcWith = "called" })).Once()
	// signal.Notify 是变参签名，这里捕获通道并当场喂 SIGTERM（见 stubNotifyWithSignal 的说明）。
	stubNotifyWithSignal(m, &sigCh)
	stubShutdownFlow(m, nil, shutdownCalled) // Shutdown 成功；ListenAndServe 等 Shutdown 之后才返回
	m.Mock(stopFrpc).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { seq = append(seq, "stopFrpc") })).Once()
	m.Mock(os.Exit).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.ParamSideEffect[int](0, 1, func(code int) { seq = append(seq, "exit"); exitCode = code })).Once()

	main()

	if startedFrpcWith != "called" {
		t.Fatal("没给 frpc 配置时 startFrpc 也应被调用（内部自己判断 off）")
	}
	if !isGitRepo {
		t.Fatal("git rev-parse 返回 true 时 isGitRepo 应为 true")
	}
	credMu.Lock()
	cred := gitCredStore
	credMu.Unlock()
	if cred == nil || cred.Username != "caizh" || cred.Password != "s3cret" || cred.Host != "github.com" || !cred.FromEnv {
		t.Fatalf("环境预置凭据没被加载: %#v", cred)
	}
	if sigCh == nil {
		t.Fatal("没拿到 main 注册的信号通道")
	}
	select {
	case <-shutdownCalled:
	default:
		t.Fatal("信号没触发 http.Server.Shutdown")
	}
	if len(seq) != 2 || seq[0] != "stopFrpc" || seq[1] != "exit" || exitCode != 0 {
		t.Fatalf("信号退出次序必须是 Shutdown→收frpc→Exit(0)，实际事件流：先 Shutdown（上面已钉），随后 %v code=%d", seq, exitCode)
	}
}

// 分支 2a'：Shutdown 超时（ctx 到点）→ 也要收 frpc 并 os.Exit(0)，日志里写清楚没关干净。
func TestMain_gracefulShutdownTimeoutStillExits(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	buf := captureLogOutput(t)
	rootDir = t.TempDir()
	shutdownCalled := make(chan struct{})
	seq := []string{}
	exitCode := -1

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Mock(setupLogging).Expects(gomocker.Anything(), gomocker.Anything()).Returns("stub note", nil).Once() // 保住日志捕获缓冲
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	var sigCh chan<- os.Signal
	stubNotifyWithSignal(m, &sigCh)
	stubShutdownFlow(m, context.DeadlineExceeded, shutdownCalled) // 模拟在 5s 上限内没关完
	m.Mock(stopFrpc).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { seq = append(seq, "stopFrpc") })).Once()
	m.Mock(os.Exit).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.ParamSideEffect[int](0, 1, func(code int) { seq = append(seq, "exit"); exitCode = code })).Once()

	main()

	if sigCh == nil {
		t.Fatal("没拿到信号通道")
	}
	if len(seq) != 2 || seq[0] != "stopFrpc" || seq[1] != "exit" || exitCode != 0 {
		t.Fatalf("Shutdown 超时后仍要收 frpc 并退出 0，实际 %v code=%d", seq, exitCode)
	}
	if s := buf.String(); !strings.Contains(s, "没能完整优雅关闭") {
		t.Errorf("超时至少要记一行：\n%s", s)
	}
}

// 分支 2b：配了 JUST_EDIT_LOGIN_USER / JUST_EDIT_LOGIN_PASS → main 里启用登录这一步走到
// （authEnabled 变 true，并多打一行「login required」日志；不配就是直通，见其它用例）。
func TestMain_enablesLoginWhenBothEnvSet(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	t.Setenv(envLoginUser, "编辑")
	t.Setenv(envLoginPass, "p@ss 词")
	rootDir = t.TempDir()
	authEnabled = false

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", exec.ErrNotFound).Once() // 没有 git，isGitRepo 保持 false
	m.Stub(startFrpc).Returns().Once()
	m.Stub(signal.Notify).Returns().Once()
	m.Mock((*http.Server).ListenAndServe).Expects(gomocker.Anything()).Returns(nil).Once()

	main()

	if !authEnabled {
		t.Fatal("两个登录环境变量都非空时 main 应当启用登录")
	}
	if authUser != "编辑" || authPass != "p@ss 词" {
		t.Fatalf("登录配置没读对: user=%q pass=%q", authUser, authPass)
	}
}

// 分支 3：filepath.Abs 失败 → log.Fatal。
func TestMain_fatalWhenRootAbsFails(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	rootDir = t.TempDir()
	fatalCalled := 0

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns("", errors.New("abs boom")).Once()
	m.Mock(log.Fatal).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { fatalCalled++ })).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once() // rootDir 随后被置空，必须别让真 MkdirAll 落盘
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	stubStartupTail(m, nil)

	main()

	if fatalCalled != 1 {
		t.Fatalf("filepath.Abs 失败应触发一次 log.Fatal, got %d", fatalCalled)
	}
}

// 分支 4：.just-edit 目录建不出来 → log.Fatal。
func TestMain_fatalWhenJustEditDirCreationFails(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	rootDir = t.TempDir()
	fatalCalled := 0

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Mock(os.MkdirAll).Expects(gomocker.Anything(), gomocker.Anything()).Returns(errors.New("mkdir boom")).Once()
	m.Mock(log.Fatal).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { fatalCalled++ })).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	stubStartupTail(m, nil)

	main()

	if fatalCalled != 1 {
		t.Fatalf("MkdirAll 失败应触发一次 log.Fatal, got %d", fatalCalled)
	}
}

// 分支 5：内嵌静态资源解不出来 → log.Fatal（顺带验证 git 探测失败时不会误判成仓库）。
func TestMain_fatalWhenStaticSubFails(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	rootDir = t.TempDir()
	isGitRepo = false
	fatalCalled := 0

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	m.Stub(fs.Sub).Returns(nil, errors.New("sub boom")).Once()
	m.Mock(log.Fatal).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { fatalCalled++ })).Once()
	m.Stub(startFrpc).Returns().Once()
	m.Stub(signal.Notify).Returns().Once()
	m.Stub((*http.Server).ListenAndServe).Returns(nil).Once()

	main()

	if fatalCalled != 1 {
		t.Fatalf("fs.Sub 失败应触发一次 log.Fatal, got %d", fatalCalled)
	}
	if isGitRepo {
		t.Fatal("git 不在 PATH 时不该把 isGitRepo 打开（探测整段跳过）")
	}
}

// 分支 6：ListenAndServe 报错（端口被占之类）→ 收掉 frpc 再 os.Exit(1)。
func TestMain_exitsOneWhenListenAndServeFails(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	rootDir = t.TempDir()
	exitCodes := []int{}
	stopped := 0

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	m.Stub(fs.Sub).Returns(os.DirFS(os.TempDir()), nil).Once()
	m.Stub(startFrpc).Returns().Once()
	m.Stub(signal.Notify).Returns().Once()
	m.Mock((*http.Server).ListenAndServe).Expects(gomocker.Anything()).Returns(errors.New("address already in use")).Once()
	m.Mock(stopFrpc).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { stopped++ })).Once()
	m.Mock(os.Exit).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.ParamSideEffect[int](0, 1, func(code int) { exitCodes = append(exitCodes, code) })).Once()

	main()

	if stopped != 1 {
		t.Fatalf("起不来时必须收掉 frpc, stopFrpc 调用 %d 次", stopped)
	}
	if len(exitCodes) != 1 || exitCodes[0] != 1 {
		t.Fatalf("起不来应 os.Exit(1), got %v", exitCodes)
	}
}

// 分支 7：服务正常关闭（http.ErrServerClosed）→ 不算错误，不收 frpc、不退出（防优雅关闭改动把它回归成错误分支）。
func TestMain_ignoresErrServerClosed(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	rootDir = t.TempDir()

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	m.Stub(fs.Sub).Returns(os.DirFS(os.TempDir()), nil).Once()
	m.Stub(startFrpc).Returns().Once()
	m.Stub(signal.Notify).Returns().Once()
	m.Mock((*http.Server).ListenAndServe).Expects(gomocker.Anything()).Returns(http.ErrServerClosed).Once()
	m.Mock((*http.Server).Shutdown).NotCalled()
	m.Mock(stopFrpc).NotCalled()
	m.Mock(os.Exit).NotCalled()

	main()
}

// 分支 8：setupLogging 失败 → log.Fatalf 收场（日志本身起不来就别往下走了）。
// 桩掉 log.Fatalf 后 main() 会继续往下走，所以后半段照例全部打桩，不让它真干活。
func TestMain_fatalWhenLoggingSetupFails(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	rootDir = t.TempDir()
	fatalCalled := 0

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Mock(setupLogging).Expects(gomocker.Anything(), gomocker.Anything()).Returns("", errors.New("log boom")).Once()
	m.Mock(log.Fatalf).Expects(gomocker.Anything(), gomocker.Anything(), gomocker.Anything(), gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { fatalCalled++ })).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	stubStartupTail(m, nil)

	main()

	if fatalCalled != 1 {
		t.Fatalf("setupLogging 失败应触发一次 log.Fatalf, got %d", fatalCalled)
	}
}

// 分支 9：凭据环境变量只给了一半（只有 user 没有 pass）→ 只警告，不预置凭据。
func TestMain_warnsWhenCredentialEnvIsHalf(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	t.Setenv(helperEnvUser, "half-user") // JUST_EDIT_GIT_PASS 不给
	rootDir = t.TempDir()
	isGitRepo = false
	gitCredStore = nil

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Stub(filepath.Abs).Returns(`C:\fake\root`, nil).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	m.Stub(startFrpc).Returns().Once()
	m.Stub(signal.Notify).Returns().Once()
	m.Mock((*http.Server).ListenAndServe).Expects(gomocker.Anything()).Returns(nil).Once()

	main()

	credMu.Lock()
	cred := gitCredStore
	credMu.Unlock()
	if cred != nil {
		t.Fatalf("只给一半时不该预置凭据: %#v", cred)
	}
}

// ---------------- -root 不能是文件系统根（footgun 兜底） ----------------

// 纯函数口径：根的父目录就是自己。两侧语义不同的写法（Windows 盘符）按 GOOS 分别期望；
// 关键是这条判定只吃 filepath.Abs 的产物（见下面的 ThroughAbs 用例），裸 "/" / "c:" 到不了它面前。
func TestIsFileSystemRoot_Table(t *testing.T) {
	isWin := runtime.GOOS == "windows"
	for _, tc := range []struct {
		in       string
		wantWin  bool
		wantUnix bool
	}{
		{"/", false, true},                  // Linux 根；Windows 上裸 "/" 是「当前盘的相对根」，Abs 会归一成 "C:\" 再被抓住
		{"/data", false, false},             // 正常容器数据目录
		{"/opt/books", false, false},        // 正常子目录
		{`C:\`, true, false},                // Windows 卷根（Abs 后的最终形态）
		{`c:\`, true, false},                // 小写盘符变体：判定必须一致
		{`C:`, false, false},                // 无分隔符的盘符名：Dir 给 "C:."；Abs("c:") 只会是「该盘当前目录」，本就不是根
		{`c:`, false, false},                // 同上 + 小写
		{`C:\Users\zhong\go`, false, false}, // 开发机上的正常 cwd
	} {
		want := tc.wantUnix
		if isWin {
			want = tc.wantWin
		}
		if got := isFileSystemRoot(tc.in); got != want {
			t.Errorf("isFileSystemRoot(%q) = %v, want %v (GOOS=%s)", tc.in, got, want, runtime.GOOS)
		}
	}
}

// 实战组合：判定吃的是 filepath.Abs 之后的值 —— 两侧平台上把 "/"（或本平台分隔符）喂给 Abs，结果都必须被判成根；
// 普通临时目录的 Abs 结果不得误伤。这正是 Dockerfile 无 WORKDIR 时 `-root .`（cwd=/）炸出的形态。
func TestIsFileSystemRoot_ThroughAbs(t *testing.T) {
	for _, in := range []string{"/", string(filepath.Separator)} {
		abs, err := filepath.Abs(in)
		if err != nil {
			t.Fatal(err)
		}
		if !isFileSystemRoot(abs) {
			t.Errorf("Abs(%q) = %s，必须被判成文件系统根", in, abs)
		}
	}
	dirAbs, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if isFileSystemRoot(dirAbs) {
		t.Errorf("正常临时目录 %s 不该被判成根", dirAbs)
	}
}

// main() 集成路径：filepath.Abs 解析出本平台根（Linux "/"、Windows `C:\`）→ 拒绝启动：
// logErrorf 说清楚该怎么改（-root /opt/data），并走 os.Exit(1) 的失败路径；绝不落 MkdirAll。
func TestMain_rejectsFileSystemRoot(t *testing.T) {
	keepGlobalsRestored(t)
	clearStartupEnv(t)
	buf := captureLogOutput(t)
	rootDir = "." // 就是那个 footgun 的默认值；Abs 桩成本平台根，模拟容器里没有 WORKDIR 的 cwd
	platformRoot := "/"
	if runtime.GOOS == "windows" {
		platformRoot = `C:\`
	}
	exitCodes := []int{}

	m := gomocker.NewMocker(t)
	stubStartupBoilerplate(m, false)
	m.Mock(isCredentialHelperCall).Expects(gomocker.Anything()).Returns(false).Once()
	m.Mock(setupLogging).Expects(gomocker.Anything(), gomocker.Anything()).Returns("stub note", nil).Once() // 保住日志捕获缓冲
	m.Stub(filepath.Abs).Returns(platformRoot, nil).Once()
	m.Mock(os.Exit).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.ParamSideEffect[int](0, 1, func(code int) { exitCodes = append(exitCodes, code) })).Once()
	m.Stub(os.MkdirAll).Returns(nil).Once() // 被桩 os.Exit 打断后 main 会继续：绝不能真往根上建目录
	m.Stub(exec.LookPath).Returns("", errors.New("git not found")).Once()
	stubStartupTail(m, nil)

	main()

	if len(exitCodes) != 1 || exitCodes[0] != 1 {
		t.Fatalf("root=文件系统根应 os.Exit(1) 一次, got %v", exitCodes)
	}
	s := buf.String()
	if !strings.Contains(s, "拒绝启动") || !strings.Contains(s, "文件系统根") {
		t.Errorf("要有一句说清拒绝原因:\n%s", s)
	}
	if !strings.Contains(s, "-root /opt/data") {
		t.Errorf("拒绝行要给出能照抄的修法（-root /opt/data）:\n%s", s)
	}
}

// ---------------- isGitRepo 新鲜度：失败即失效 / 顺手重探 ----------------

// markGitRepoStale：仓库态 + 「not a git repository」 → 翻 false 并记一行。
func TestMarkGitRepoStale_FlipsToFalseOnNotRepo(t *testing.T) {
	buf := captureLogOutput(t)
	withGitRepo(t, true)
	rootDir = t.TempDir()

	markGitRepoStale("fatal: not a git repository (or any of the parent directories): .git", "")

	if isGitRepo {
		t.Fatal("命中 not-a-git-repository 文案后状态必须失效")
	}
	if s := buf.String(); !strings.Contains(s, "[git]") || !strings.Contains(s, "失效") {
		t.Errorf("失效要记一行（[git] 标签）:\n%s", s)
	}
}

// markGitRepoStale：「does not appear to be a git repository」（fetch/ls-remote 的文案，在 stdout 里）。
// 大小写混杂也要命中（classifyGit 交给分类器的文本并不一律小写）。
func TestMarkGitRepoStale_ClonePhraseAndCaseInsensitive(t *testing.T) {
	captureLogOutput(t)
	withGitRepo(t, true)
	markGitRepoStale("", "fatal: 'https://gitee.com/x/y.git' DOES NOT appear to be a Git repository")
	if isGitRepo {
		t.Fatal("does-not-appear 文案（含大写变体、且出现在 stdout）也必须触发失效")
	}
}

// markGitRepoStale：已经是非仓库态 → 静默（不刷日志）；无关失败 → 状态不动。
func TestMarkGitRepoStale_QuietWhenAlreadyFalseOrUnrelated(t *testing.T) {
	buf := captureLogOutput(t)

	withGitRepo(t, false)
	markGitRepoStale("fatal: not a git repository (or any of the parent directories): .git", "")
	if s := buf.String(); s != "" {
		t.Errorf("本来就是非仓库态时不该再刷一行:\n%s", s)
	}

	withGitRepo(t, true)
	markGitRepoStale("remote: rejected (non-fast-forward)", "To https://github.com/x/y.git")
	if !isGitRepo {
		t.Fatal("与「不是仓库」无关的失败不该失效状态")
	}
	if s := buf.String(); s != "" {
		t.Errorf("无关失败同样不该记行:\n%s", s)
	}
}

// reprobeGitRepo：已是仓库 → 一次都不探（LookPath 与 runGit 都不许被叫到）。
func TestReprobeGitRepo_AlreadyRepoProbesNothing(t *testing.T) {
	captureLogOutput(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).NotCalled()
	m.Mock(runGit).NotCalled()
	reprobeGitRepo()
	if !isGitRepo {
		t.Fatal("重探不该把仓库态弄丢")
	}
}

// reprobeGitRepo：git 不在 PATH → 不白跑 rev-parse，状态保持 false。
func TestReprobeGitRepo_NoGitBinaryStaysFalse(t *testing.T) {
	captureLogOutput(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("git").Returns("", errors.New("not found")).Once()
	m.Mock(runGit).NotCalled()
	reprobeGitRepo()
	if isGitRepo {
		t.Fatal("没有 git 时不该把状态翻成仓库")
	}
}

// reprobeGitRepo：外面 git init 过了 → rev-parse 回 true，状态恢复并记一行。
func TestReprobeGitRepo_RecoversAfterGitInit(t *testing.T) {
	buf := captureLogOutput(t)
	withGitRepo(t, false)
	rootDir = t.TempDir()
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("git").Returns("/usr/bin/git", nil).Once()
	m.Mock(runGit).Expects("rev-parse", "--is-inside-work-tree").Returns("true\n", "", nil).Once()

	reprobeGitRepo()

	if !isGitRepo {
		t.Fatal("rev-parse 回 true 时必须恢复成仓库态")
	}
	if s := buf.String(); !strings.Contains(s, "[git]") || !strings.Contains(s, "恢复") {
		t.Errorf("恢复要记一行:\n%s", s)
	}
}

// reprobeGitRepo：探了但还不是仓库（回 false / 命令出错）→ 状态保持 false，也不记恢复行。
func TestReprobeGitRepo_StillNotARepo(t *testing.T) {
	buf := captureLogOutput(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("git").Returns("/usr/bin/git", nil).Once()
	m.Mock(runGit).Expects("rev-parse", "--is-inside-work-tree").Returns("false\n", "", nil).Once()

	reprobeGitRepo()

	if isGitRepo {
		t.Fatal("探回 false 就保持非仓库")
	}
	if s := buf.String(); strings.Contains(s, "恢复") {
		t.Errorf("没恢复成功不该记恢复行:\n%s", s)
	}
}

func TestReprobeGitRepo_ProbeErrorKeepsFalse(t *testing.T) {
	captureLogOutput(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("git").Returns("/usr/bin/git", nil).Once()
	m.Mock(runGit).Expects("rev-parse", "--is-inside-work-tree").Returns("", "", errors.New("git boom")).Once()

	reprobeGitRepo()

	if isGitRepo {
		t.Fatal("探测命令本身失败时保持非仓库")
	}
}
