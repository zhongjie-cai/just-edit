// just-edit: 面向长篇书稿的 Web 在线编辑与审阅工具。
// 单二进制 HTTP 服务：托管静态前端 + 提供文件读写与审阅标注 REST 接口。

package main

import (
	"embed"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ---------------- 全局配置 ----------------

// 启动参数的环境变量名。优先级：命令行参数 > 环境变量 > 默认值。
const (
	envRoot = "JUST_EDIT_ROOT" // 等价于 -root
	envAddr = "JUST_EDIT_ADDR" // 等价于 -addr
)

var (
	rootDir   string
	version   = "1.2.0"
	isGitRepo bool
)

// ---------------- 启动 ----------------

//go:embed static
var staticFolder embed.FS

func main() {
	// 被 git 当作凭据助手拉起时（<本程序> get|store|erase）：只吐凭据，不起服务。
	if isCredentialHelperCall(os.Args) {
		os.Exit(runCredentialHelper(os.Args))
	}

	// 配置优先级：命令行参数 > 环境变量 > 默认值（root "."、addr ":8080"、frpc-config ""、登录两项都空）。
	// 做法是把环境变量当作 flag 的默认值，显式给出的参数自然盖过它。
	// 唯一的例外是 -password：它的默认值刻意留空，否则 `just-edit -h` 会把环境变量里的口令打印出来。
	envRootVal, envAddrVal, envFrpcVal := os.Getenv(envRoot), os.Getenv(envAddr), os.Getenv(envFrpcConfig)
	envLoginUserVal, envLoginPassVal := os.Getenv(envLoginUser), os.Getenv(envLoginPass)
	var addr, frpcConfig, loginUser, loginPass, logLevelVal, logFileVal string
	flag.StringVar(&rootDir, "root", envOr(envRoot, "."), "稿件根目录：只允许读写该目录下的文件（也可用环境变量 "+envRoot+"）")
	flag.StringVar(&addr, "addr", envOr(envAddr, ":8080"), "监听地址，如 :8080 或 0.0.0.0:8080（也可用环境变量 "+envAddr+"）")
	flag.StringVar(&frpcConfig, "frpc-config", envOr(envFrpcConfig, ""),
		"frpc 配置文件路径：存在时启动即拉起 frpc 建隧道，状态见 /api/frp/status（也可用环境变量 "+envFrpcConfig+"；留空 = 不启用）")
	flag.StringVar(&loginUser, flagLoginUser, envOr(envLoginUser, ""),
		"登录用户名：与口令都非空才启用登录（也可用环境变量 "+envLoginUser+"）")
	flag.StringVar(&loginPass, flagLoginPass, "",
		"登录口令：留空则取环境变量 "+envLoginPass+"（口令写在命令行会进 shell 历史与进程列表，长期部署建议只用环境变量）")
	flag.StringVar(&logLevelVal, flagLogLevel, envOr(envLogLevel, "info"),
		"日志级别：quiet / error / info（默认）/ debug（也可用环境变量 "+envLogLevel+"；debug 会记下每条 git 命令与每个请求）")
	flag.StringVar(&logFileVal, flagLogFile, envOr(envLogFile, ""),
		"日志文件：非空时在 stderr 之外再追加写一份，超过 2 MiB 轮转成 .1（也可用环境变量 "+envLogFile+"；容器里可写在卷内，如 /opt/data/.just-edit/server.log）")
	flag.Parse()

	explicit := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	// 日志最先装好：后面每一条启动日志都要走级别门、可选文件和内存环形缓冲（/api/logs 读它）。
	logNote, err := setupLogging(logLevelVal, logFileVal)
	if err != nil {
		log.Fatalf("日志初始化失败：%v（只想用 docker logs 的话，把 -%s / %s 留空）", err, flagLogFile, envLogFile)
	}

	abs, err := filepath.Abs(rootDir)
	if err != nil {
		log.Fatal(err)
	}
	rootDir = abs
	frpcShown := strings.TrimSpace(frpcConfig)
	if frpcShown == "" {
		frpcShown = "(off)"
	}
	logInfof("[boot] 日志：%s（级别来自 %s，文件来自 %s）", logNote,
		configSource(explicit[flagLogLevel], envLogLevel, os.Getenv(envLogLevel)),
		configSource(explicit[flagLogFile], envLogFile, os.Getenv(envLogFile)))
	logInfof("[boot] config: root=%s (%s), addr=%s (%s), frpcConfig=%s (%s)",
		rootDir, configSource(explicit["root"], envRoot, envRootVal),
		addr, configSource(explicit["addr"], envAddr, envAddrVal),
		frpcShown, configSource(explicit["frpc-config"], envFrpcConfig, envFrpcVal))
	// 登录：用户名与口令都非空才启用。来源仍是「参数 > 环境变量」，日志只写启用与否、用户名和来源，口令本身绝不进日志。
	loginUser, loginPass = loginValues(loginUser, loginPass)
	if setupLogin(loginUser, loginPass) {
		logInfof("[boot] login required (HTTP Basic, user=%s, 用户名来自 %s, 口令来自 %s)", authUser,
			configSource(explicit[flagLoginUser], envLoginUser, envLoginUserVal),
			configSource(explicit[flagLoginPass], envLoginPass, envLoginPassVal))
	}
	// 鉴权缺口：frp 隧道会把本服务原样送到 frps 那一侧，非回环的监听地址会把它送给整个局域网。
	// 这两种情况下只要登录没开，/api/* 就是谁都能读能写 —— 必须启动时喊一句（判定与文案见 auth.go）。
	// 口令内容绝不进日志：这里只传「登录开没开 / 有没有配隧道 / 监听地址」三样。
	logExposureWarnings(authEnabled, strings.TrimSpace(frpcConfig) != "", addr)
	if err := os.MkdirAll(filepath.Join(rootDir, ".just-edit"), 0o755); err != nil {
		log.Fatal(err)
	}

	if _, e := exec.LookPath("git"); e != nil {
		// 这一行以前是空着的：git 不在 PATH 时 Git 菜单整个是死的，却一句日志都没有。
		logWarnf("[boot] 没找到 git（PATH 里没有，%v）：Git 菜单全部不可用。镜像里要带 git（本仓库的镜像带的是 git + git-lfs）。", e)
	} else {
		if out, _, err := runGit("rev-parse", "--is-inside-work-tree"); err == nil {
			isGitRepo = strings.TrimSpace(out) == "true"
		}
		logGitEnv()
		logGitLimits()
	}
	// 允许用环境变量预置凭据（容器场景常用），同样只在内存里，不写盘。
	if u, p := os.Getenv(helperEnvUser), os.Getenv(helperEnvPass); u != "" && p != "" {
		credMu.Lock()
		gitCredStore = &gitCred{Username: u, Password: p, Host: os.Getenv(helperEnvHost), SetAt: now(), FromEnv: true}
		credMu.Unlock()
		logInfof("[boot] preloaded git credentials from environment (user=%s host=%s)", u, os.Getenv(helperEnvHost))
	} else if u != "" || p != "" {
		logWarnf("[boot] 警告：%s / %s 只提供了其中一个，Git 凭据未预置（两个都要非空）", helperEnvUser, helperEnvPass)
	}
	// 提交身份（git commit 用的 user.name / user.email）也允许环境变量预置：
	// 容器里没有 ~/.gitconfig，git 会直接报 "Author identity unknown"。
	loadGitIdentityFromEnv()
	// 静态资源先解好：这样下面 startFrpc 之后再遇到 log.Fatal 的可能性就基本没有了，
	// 不会因为前端资源出问题而把已经起来的 frpc 丢成孤儿。
	static, err := fs.Sub(staticFolder, "static")
	if err != nil {
		log.Fatal(err)
	}
	// 可选的 frp 隧道：给了配置就在启动时拉起 frpc（起不来只记录问题，不影响本服务启动）。
	startFrpc(frpcConfig)
	mux := newMux(static)

	srv := &http.Server{
		Addr: addr,
		// 顺序：访问日志（最外层，401 也要记）→ CORS（含预检直接回 204）→ 登录检查 → 路由表。
		// 中间件本身在没配登录时是直通的（见 auth.go），所以默认行为跟以前完全一致。
		Handler:           withAccessLog(withCORS(withAuth(mux))),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// 退出兜底 1（所有平台）：Ctrl-C / SIGTERM（docker stop、systemd）/ SIGHUP（终端断开）时主动收 frpc。
	// 兜底 2（Linux）：frpc 是带 PDEATHSIG 起来的，主进程被 kill -9 / OOM / 崩溃时内核也会发 SIGTERM 给它。
	// 注意 syscall.SIGHUP 在 Windows 上能编译通过但永远不会送达，只是让这一行不必分平台写。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		s := <-sigCh
		logInfof("[boot] signal %s: stopping frpc and exiting", s)
		stopFrpc(3 * time.Second)
		os.Exit(0)
	}()

	logInfof("[boot] just-edit v%s listening on http://%s (root: %s, gitRepo: %v)", version, displayAddr(addr), rootDir, isGitRepo)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		// 端口被占之类的原因起不来时 frpc 已经在跑了，不收掉就是一条白送的孤儿隧道。
		logErrorf("[boot] http server stopped: %v", err)
		stopFrpc(3 * time.Second)
		os.Exit(1)
	}
}

// newMux 注册全部路由。抽出来是为了让 API 契约测试能用「线上同一张路由表」，
// 不会出现「测试里注册了、生产里没注册」或反过来少一路的情况。
func newMux(static fs.FS) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/api/auth-status", handleAuthStatus)
	mux.HandleFunc("/api/files", handleListFiles)
	mux.HandleFunc("/api/file", handleFile)
	mux.HandleFunc("/api/annotations", handleAnnotations)
	mux.HandleFunc("/api/annotations/add", handleAnnotationAdd)
	mux.HandleFunc("/api/annotations/update", handleAnnotationUpdate)
	mux.HandleFunc("/api/annotations/delete", handleAnnotationDelete)
	mux.HandleFunc("/api/export/json", handleExportJSON)
	mux.HandleFunc("/api/export/md", handleExportMD)
	mux.HandleFunc("/api/upload", handleUpload)
	mux.HandleFunc("/api/git/status", handleGitStatus)
	mux.HandleFunc("/api/git/branches", handleGitBranches)
	mux.HandleFunc("/api/git/branch", handleGitNewBranch)
	mux.HandleFunc("/api/git/checkout", handleGitCheckout)
	mux.HandleFunc("/api/git/commit", handleGitCommit)
	mux.HandleFunc("/api/git/cred-status", handleGitCredStatus)
	mux.HandleFunc("/api/git/cred", handleGitCredSet)
	mux.HandleFunc("/api/git/cred-clear", handleGitCredClear)
	mux.HandleFunc("/api/git/ident", handleGitIdent)
	mux.HandleFunc("/api/git/remotes", handleGitRemotes)
	mux.HandleFunc("/api/git/fetch", handleGitFetch)
	mux.HandleFunc("/api/git/pull", handleGitPull)
	mux.HandleFunc("/api/git/push", handleGitPush)
	mux.HandleFunc("/api/git/ls-remote", handleGitLsRemote)
	mux.HandleFunc("/api/git/clone", handleGitClone)
	mux.HandleFunc("/api/git/clone-status", handleGitCloneStatus)
	mux.HandleFunc("/api/git/op-status", handleGitOpStatus)
	mux.HandleFunc("/api/frp/status", handleFrpcStatus)
	// 最近日志（内存环形缓冲）：NAS / 容器部署时不用进容器就能看服务器自己说了什么。
	mux.HandleFunc("/api/logs", handleLogs)
	// /api/ 子树的兜底：没注册过的 API 路径一律 JSON 404，
	// 不让它们掉到下面的 "/" FileServer 上拿到 text/plain 的 "404 page not found"。
	// 已注册的精确 pattern（/api/file、/api/annotations/add…）比它更具体，优先级不受影响。
	mux.HandleFunc("/api/", handleUnknownAPI)
	// 最后兜底：静态前端（go:embed 出来的那份）
	mux.Handle("/", http.FileServer(http.FS(static)))
	return mux
}

// handleUnknownAPI 是 /api/ 的兜底 handler：对外形状和其它接口的错误响应完全一致
// （{"error":"…"} + application/json; charset=utf-8），只是状态码固定 404。
func handleUnknownAPI(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotFound, "unknown api endpoint")
}

// withCORS 允许局域网内其它前端调试（远端在线编辑场景）。
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
