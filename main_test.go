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
	"strings"
	"syscall"
	"testing"
	"time"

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
func stubStartupTail(m gomocker.Mocker, listenErr error) {
	m.Stub(fs.Sub).Returns(os.DirFS(os.TempDir()), nil).Once()
	m.Stub(startFrpc).Returns().Once()
	m.Stub(signal.Notify).Returns().Once()
	m.Stub((*http.Server).ListenAndServe).Returns(listenErr).Once()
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
	if got := rec.Header().Get("Access-Control-Allow-Headers"); got != "Content-Type, Authorization" {
		t.Fatalf("Allow-Headers = %q", got)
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
		"Access-Control-Allow-Origin":  "*",
		"Access-Control-Allow-Methods": "GET, POST, OPTIONS",
		"Access-Control-Allow-Headers": "Content-Type, Authorization",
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

// 分支 2：正常启动且是 git 仓库 + 环境里预置了凭据 + 收到退出信号。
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
	exitSeen := make(chan int, 4)
	stopped := make(chan struct{}, 2)
	startedFrpcWith := "unset"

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
	// signal.Notify 是变参签名，Mock 的 Expects 要把三个信号逐个写出来才比得上；
	// 这里只关心拿到那个通道，所以用 Stub + 参数副作用捕获。
	m.Stub(signal.Notify).Returns().
		SideEffects(gomocker.ParamSideEffect[chan<- os.Signal](0, 1, func(c chan<- os.Signal) { sigCh = c })).Once()
	m.Mock((*http.Server).ListenAndServe).Expects(gomocker.Anything()).Returns(nil).Once()
	m.Mock(stopFrpc).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { stopped <- struct{}{} })).Once()
	m.Mock(os.Exit).Expects(gomocker.Anything()).Returns().
		SideEffects(gomocker.ParamSideEffect[int](0, 1, func(code int) { exitSeen <- code })).Once()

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

	// 把信号喂给 main 里的退出兜底 goroutine。这个 goroutine 是「log → stopFrpc → os.Exit」三步，
	// 只等 stopFrpc 那一步就断言 os.Exit 会赶上竞态（桩已被 Cleanup 还原就可能记不到），
	// 所以两步都要等：先等 stopFrpc 落地，再等 os.Exit 被叫到。
	sigCh <- syscall.SIGTERM
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("信号没触发 stopFrpc")
	}
	select {
	case code := <-exitSeen:
		if code != 0 {
			t.Fatalf("信号退出应 os.Exit(0), got %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("没等到 os.Exit 被调用")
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

// 分支 7：服务正常关闭（http.ErrServerClosed）→ 不算错误，不收 frpc、不退出。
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
