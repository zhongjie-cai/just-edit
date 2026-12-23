// just-edit: 面向长篇书稿的 Web 在线编辑与审阅工具。
// 单二进制 HTTP 服务：托管静态前端 + 提供文件读写与审阅标注 REST 接口。

package main

import (
	"context"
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

// gracefulShutdownTimeout：收到退出信号后给在途请求（含前端刚 POST 到一半的保存）的收尾上限。
// 到点就不再等慢请求，照旧收 frpc 退出 —— 这个值必须明显小于容器编排的强制杀窗口。
const gracefulShutdownTimeout = 5 * time.Second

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
	// footgun 兜底：默认 -root "." 落在容器里（Dockerfile 的 runner 没有 WORKDIR，cwd 就是 /）
	// 会把**整个容器文件系统**变成稿件根 —— /api/file?path=etc/passwd 直接能读。
	// 绝对路径化之后只要「父目录等于自己」就是文件系统根（Linux "/"、Windows "C:\"），一律拒绝启动。
	if isFileSystemRoot(abs) {
		logErrorf("[boot] 拒绝启动：%s 解析出来是文件系统根（%s）。稿件根不能是整个文件系统 —— "+
			"这样容器/机器上的每一个文件都成了可读写稿件（/api/file?path=etc/passwd 之类直接命中）。"+
			"请把 -root 指到一个放稿件的数据子目录（例如 -root /opt/data，或环境变量 %s=/opt/data）。",
			rootDir, abs, envRoot)
		os.Exit(1)
	}
	rootDir = abs
	frpcShown := strings.TrimSpace(frpcConfig)
	if frpcShown == "" {
		frpcShown = "(off)"
	}
	logInfof("[boot] 日志：%s（级别来自 %s，文件来自 %s）", logNote,
		configSource(explicit[flagLogLevel], envLogLevel, os.Getenv(envLogLevel)),
		configSource(explicit[flagLogFile], envLogFile, os.Getenv(envLogFile)))
	// 稿件根单独一行：出事故时第一眼看的就是「它到底落在哪、是谁给的」。
	logInfof("[boot] root: %s（来源 %s；不能是文件系统根，容器里给数据目录，如 -root /opt/data）",
		rootDir, configSource(explicit["root"], envRoot, envRootVal))
	logInfof("[boot] config: addr=%s (%s), frpcConfig=%s (%s)",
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
		// 顺序：访问日志（最外层，401 与兜底 500 都要记）→ panic 兜底（handler 炸了也只回 500 JSON，进程不死；
		// 放在访问日志内侧，这条 500 才会被记成「→ 500 ← 非 2xx」）→ CORS（含预检直接回 204）→ 登录检查 → 路由表。
		// 中间件本身在没配登录时是直通的（见 auth.go），所以默认行为跟以前完全一致。
		Handler:           withAccessLog(withRecovery(withCORS(withAuth(mux)))),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// 退出兜底 1（所有平台）：Ctrl-C / SIGTERM（docker stop、systemd）/ SIGHUP（终端断开）时优雅关闭并主动收 frpc。
	// 兜底 2（Linux）：frpc 是带 PDEATHSIG 起来的，主进程被 kill -9 / OOM / 崩溃时内核也会发 SIGTERM 给它。
	// 注意 syscall.SIGHUP 在 Windows 上能编译通过但永远不会送达，只是让这一行不必分平台写。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)

	// 监听挪进 goroutine，由 main 自己在「退出信号」与「服务自己退出」之间等：
	// 优雅关闭的次序（Shutdown → 收 frpc → 退出）必须完整跑在同一处。
	// 旧写法是在信号 goroutine 里直接 os.Exit，可 Shutdown 会同时把 ListenAndServe 放回 main，
	// 两头赛跑时 stopFrpc 可能没跑完进程就没了；挪到 main 里就没有这个竞态。
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.ListenAndServe() }()

	logInfof("[boot] just-edit v%s listening on http://%s (root: %s, gitRepo: %v)", version, displayAddr(addr), rootDir, isGitRepo)
	select {
	case s := <-sigCh:
		// 先停止接受新连接，并给在途请求（前端刚 POST 到一半的保存也算）最多 gracefulShutdownTimeout 收尾；
		// 超时也照这条次序走 —— 宁可掐掉一个卡死的请求，不留一个不肯退的进程（docker stop 之后还有强制杀，但 frpc 靠我们收）。
		logInfof("[boot] signal %s: 先优雅关闭 HTTP 服务（上限 %s），再收 frpc 退出", s, gracefulShutdownTimeout)
		ctx, cancel := context.WithTimeout(context.Background(), gracefulShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			logErrorf("[boot] HTTP 服务没能完整优雅关闭（上限 %s）：%v —— 仍按序收 frpc 退出", gracefulShutdownTimeout, err)
		}
		// Shutdown 之后 ListenAndServe 会立刻返回（正常就是 http.ErrServerClosed），
		// 这里等那个 goroutine 收摊再收尾：不这么做，进程可能在监听器还没停的时候就跑完后面的清理，
		// 也让「监听到底起没起」这件事在测试里取决于调度器（Linux 上真的抖过一次）。
		<-serveDone
		stopFrpc(3 * time.Second)
		os.Exit(0)
	case err := <-serveDone:
		if err != nil && err != http.ErrServerClosed {
			// 端口被占之类的原因起不来时 frpc 已经在跑了，不收掉就是一条白送的孤儿隧道。
			logErrorf("[boot] http server stopped: %v", err)
			stopFrpc(3 * time.Second)
			os.Exit(1)
		}
		// http.ErrServerClosed 是优雅关闭时 ListenAndServe 的正常返回，不算错误；
		// 真线上它只会发生在上面信号分支把 Shutdown 跑完之后。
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
	mux.HandleFunc("/api/git/diff", handleGitDiff)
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
		// If-Content-Hash 是保存稿件正文时带的水位；不放行，跨源的客户端（含浏览器里的脚本
		// 从别的端口调本服务）连预检都过不了，乐观锁就只能同源用。
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, If-Content-Hash")
		// 默认情况下跨源 fetch 读不到自定义响应头，X-Content-Hash（读稿件时给出的水位）必须显式放行，
		// 否则跨源客户端根本拿不到水位 —— 只放 Allow-Headers 是不够的。
		w.Header().Set("Access-Control-Expose-Headers", "X-Content-Hash")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---------------- -root 与文件系统根 ----------------

// isFileSystemRoot 判断一个**绝对路径**是不是文件系统根：根的父目录就是它自己
// （filepath.Dir(abs) == abs）。Linux 的 "/" 与 Windows 的 "C:\" / "c:\" 都吃这一条，不必枚举盘符；
// 大小写与尾随分隔符不用管 —— 判定只看「父目录等于自己」，Abs 对同一磁盘各种写法给出的最终形态都满足它。
// 只在 filepath.Abs 之后调用：Windows 上裸 "/"、"C:" 这些中间形态 Abs 会归一成 "C:\" 再进来。
func isFileSystemRoot(abs string) bool { return filepath.Dir(abs) == abs }

// ---------------- isGitRepo 的新鲜度（失败即失效 / 顺手重探） ----------------
//
// isGitRepo 只在启动时探一次；外面的世界会把 .git 删掉，或者手工 git init。
// 两边都切在 git.go 的**一行钩子**上（钩子行见交付说明），这里只提供被调的函数：
//   markGitRepoStale —— classifyGit 分类完一次 git 失败后调：命中「不是仓库」文案就把状态翻回 false；
//   reprobeGitRepo   —— handleGitStatus（只在打开 Git 菜单时被调，不是轮询接口）在状态为 false 时调：
//                       重跑一次启动同款 rev-parse，成功就把状态补回来。
// 刻意不按请求轮询 git：rev-parse 只有几毫秒，但前端轮询会把这点成本乘上每一个开着的页面。

// gitNoRepoPhrases 是 git 在「这里不是仓库」时一定会说出口的文案（对照 git.go 分类表 usage 类那两条）。
var gitNoRepoPhrases = []string{"not a git repository", "does not appear to be a git repository"}

// markGitRepoStale：失败即失效。safeErr/safeOut 传 classifyGit 已脱敏的两段输出。
// 已经是非仓库态时什么都不做（不刷日志）；命中文案才翻状态、记一行。
func markGitRepoStale(safeErr, safeOut string) {
	if !isGitRepo {
		return
	}
	low := strings.ToLower(safeErr + "\n" + safeOut)
	hit := false
	for _, p := range gitNoRepoPhrases {
		if strings.Contains(low, p) {
			hit = true
			break
		}
	}
	if !hit {
		return
	}
	isGitRepo = false
	logWarnf("[git] Git 仓库状态失效：%s 里的 git 命令报「不是仓库」—— .git 多半被外面删了或挪走了，"+
		"界面与守卫已切回非仓库态（重新 git init / 克隆后打开 Git 菜单会自动恢复）", rootDir)
}

// reprobeGitRepo：恢复方向。isGitRepo 已为 true 时一次都不探；git 不在 PATH 时也不白跑进程。
// 探测命令与启动时那条完全同款（rev-parse --is-inside-work-tree），口径不会漂。
func reprobeGitRepo() {
	if isGitRepo {
		return
	}
	if _, e := exec.LookPath("git"); e != nil {
		return
	}
	if out, _, err := runGit("rev-parse", "--is-inside-work-tree"); err == nil && strings.TrimSpace(out) == "true" {
		isGitRepo = true
		logInfof("[git] Git 仓库状态恢复：%s 现在是一个 Git 仓库了", rootDir)
	}
}
