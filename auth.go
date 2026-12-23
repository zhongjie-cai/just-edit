// auth.go —— 登录：HTTP Basic 认证，由两个环境变量或两个命令行参数开关。
//
// 只按用户要求做「最简可用」的那一档：不做会话、不做 cookie、不做多用户、不写盘，
// 口令只在进程内存里活一份（来自参数 / 环境变量）。
//
// 开关：用户名与口令 **两个都非空**才启用。来源优先级与其它配置一致：
// 命令行参数（-login / -password）> 环境变量（JUST_EDIT_LOGIN_USER / JUST_EDIT_LOGIN_PASS）。
// 只提供了其中一个视为配错，会打警告并保持关闭 —— 半套配置等于谁也进不来，
// 与其静默变成「锁死」，不如显式提醒。
//
// 保护范围：所有 /api/* 接口。以下三类刻意不保护，都是必要豁免：
//   /healthz          存活探针（容器 / 编排器 / 测试脚本都在轮它），不含稿件数据
//   /api/auth-status  前端要先问「这台服务器要不要登录」才能决定弹不弹登录框
//   静态前端（"/" 兜底） 登录框本身就是前端的一部分；且静态资源里没有任何稿件数据
// 也就是说：不登录能看到界面壳子，但拿不到任何一篇稿件的内容。
//
// 文件末尾还有一小块「鉴权缺口的启动警告」：frp 隧道开着 / 监听地址不是回环，
// 而登录没开时，/api/* 就是裸的 —— 那两句 [boot] 警告的判定与文案都在这里的纯函数里。

package main

import (
	"crypto/subtle"
	"encoding/base64"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
)

const (
	envLoginUser = "JUST_EDIT_LOGIN_USER"
	envLoginPass = "JUST_EDIT_LOGIN_PASS" // 口令不做 TrimSpace：前后空格也可能是口令的一部分

	// 与两个环境变量等价的命令行参数名（优先级：参数 > 环境变量）。
	flagLoginUser = "login"
	flagLoginPass = "password"
)

// 包级配置：main 启动时读一次；测试里直接改这几个值也能跑（不用起子进程）。
var (
	authEnabled = false
	authUser    = ""
	authPass    = ""
)

// loginValues 按「命令行参数 > 环境变量」合并登录的两项配置（空 = 未提供）。
// 单独抽出来是为了能直接测优先级，不用去伪造 flag 解析。
// 环境变量沿用「只有空白视为未设置」的口径（裁掉两侧空白）；参数值原样保留，
// 这样「前后带空格的口令」也能老老实实用 -password 传进去。
func loginValues(flagUser, flagPass string) (string, string) {
	user, pass := flagUser, flagPass
	if strings.TrimSpace(user) == "" {
		user = strings.TrimSpace(os.Getenv(envLoginUser))
	}
	if strings.TrimSpace(pass) == "" {
		pass = strings.TrimSpace(os.Getenv(envLoginPass))
	}
	return user, pass
}

// setupLogin 接收「已经按优先级合并好」的用户名与口令（main 负责参数与环境变量的取舍），
// 返回登录是否启用。只提供了一个时打警告并按「未启用」处理。
// 用户名两侧空格清掉（复制粘贴常带空格），口令原样保留。
func setupLogin(user, pass string) bool {
	u := strings.TrimSpace(user)
	p := pass
	authUser, authPass = u, p
	authEnabled = u != "" && p != ""
	if (u == "") != (p == "") {
		logInfof("警告：登录用户名与口令只提供了其中一个（参数 -%s / -%s，或环境变量 %s / %s），登录未开启（需要两个都非空）",
			flagLoginUser, flagLoginPass, envLoginUser, envLoginPass)
	}
	return authEnabled
}

// loginRequiredFor 判断某个请求路径要不要登录。见文件头「保护范围」。
func loginRequiredFor(path string) bool {
	if path == "/healthz" || path == "/api/auth-status" {
		return false
	}
	return strings.HasPrefix(path, "/api/")
}

// basicCredentials 从 Authorization 头里取用户名与口令。
// 任何不合规的写法（没有头、不是 Basic、base64 坏、缺冒号）都算「没凭据」，返回 ok=false。
func basicCredentials(r *http.Request) (string, string, bool) {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" {
		return "", "", false
	}
	scheme, rest, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rest))
	if err != nil {
		return "", "", false
	}
	user, pass, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return "", "", false
	}
	return user, pass, true
}

// credentialsMatch 定长时间比较用户名与口令：不要因为用户名先错就提前返回，
// 时间差会被用来枚举存在的用户名。
func credentialsMatch(user, pass string) bool {
	sameUser := subtle.ConstantTimeCompare([]byte(user), []byte(authUser)) == 1
	samePass := subtle.ConstantTimeCompare([]byte(pass), []byte(authPass)) == 1
	return sameUser && samePass
}

// wantsLoginChallenge 判断这次请求是不是「浏览器导航」（人在地址栏直接打开 /api/…）。
// 两个信号：Sec-Fetch-Mode: navigate（现代浏览器都带），或 Accept 里明确要 text/html（老浏览器）。
// curl / Go http.Client 是 */* 或不带 Accept，页内 fetch 也是 */*，都不会被误判成导航。
func wantsLoginChallenge(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Mode"), "navigate") {
		return true
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// requireLogin 回 401 + {"error":"login required"}。
// WWW-Authenticate 这个 Basic 挑战**只对导航请求发**：直接在地址栏打开 /api/… 时浏览器会弹原生登录框，
// 这条便利留着；但页内 fetch / XHR 收到带挑战的 401 时，Chrome 会去弹它自己的认证对话框 ——
// 实测那个对话框弹不出来时（无头、或页面策略不允许）fetch 的 Promise 永远不 settle，
// 于是前端「用户名或口令不对」的提示和 api() 里 401 → 退回登录框的兜底全都走不到。
// 所以对页内请求只回状态码和 JSON，让前端自己的登录框去处理。
func requireLogin(w http.ResponseWriter, r *http.Request) {
	if wantsLoginChallenge(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="just-edit", charset="UTF-8"`)
	}
	writeErr(w, http.StatusUnauthorized, "login required")
}

// withAuth 是把登录检查套在路由表外面的中间件。放在 withCORS 里面一层，
// 所以 CORS 预检（OPTIONS，本来就不带凭据也不带数据）不会被它挡住。
func withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authEnabled || !loginRequiredFor(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		user, pass, ok := basicCredentials(r)
		if ok && credentialsMatch(user, pass) {
			next.ServeHTTP(w, r)
			return
		}
		// 登录失败一定留痕：只记来源、方法与路径，绝不记 Authorization 里的口令。
		// （访问日志会把同一个请求标成非 2xx，这里补的是「谁在试」。）
		who := "没带凭据"
		if ok {
			who = "用户名 " + logNameSafe(user)
		}
		logWarnf("[auth] 登录被拒：%s %s（来自 %s，%s）", r.Method, redactCred(r.URL.Path), clientIP(r), who)
		requireLogin(w, r)
	})
}

// logNameSafe 把用户名压成能安全写进日志的一小段：去掉控制字符（防日志注入）、限长。
// 用户名本身不算秘密，但它的长度与内容来自对端，不能原样拼进日志。
func logNameSafe(s string) string {
	if s == "" {
		return "（空）"
	}
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		b.WriteRune(r)
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

// handleAuthStatus 是前端开机第一问：这台服务器要不要登录。
// 只回答「要不要」，绝不下发用户名或口令。
func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"required": authEnabled})
}

// ---------------- 鉴权缺口：启动时该喊的两句警告 ----------------
//
// 为什么放在 auth.go：这两句说的都是同一件事 —— 「/api/* 现在没有鉴权」，
// 只是「谁能碰到」不同：
//   - frp 隧道（-frpc-config 非空）把本服务原样送到 frps 那一侧，等于把它放上公网；
//   - 非回环的监听地址（-addr 0.0.0.0:… / :8080）把本服务送给整个局域网。
// 以前这两种叠加时启动日志一句都不说，README 里只有文字提醒，界面上也看不出来。
//
// 判定做成纯函数（不读包级状态、不打日志），输入只有「有没有开登录 / 有没有配隧道 / 监听地址」三样，
// 表驱动可以把每种组合钉死；main.go 只留一句 logExposureWarnings，分支与文案都不进 main()。
// 文案与 [boot] 其它行同风格，只提参数名与环境变量名，**绝不**把口令内容写进日志。

// loginFixHint 是两句警告共用的「怎么修」。口令内容不出现，只出现参数名与环境变量名。
const loginFixHint = "修法：登录一开就不是这个样子 —— 同时提供 -" + flagLoginUser + " 与 -" + flagLoginPass +
	"（或环境变量 " + envLoginUser + " / " + envLoginPass + "），两个都非空才会启用登录。"

// addrIsLoopback 判断监听地址是不是只绑本机回环。
// ":8080"（host 为空）、"0.0.0.0:8080"、"[::]:8080" 都算「所有网卡都在听」；
// 127.0.0.1 / 127.x、[::1]、localhost 算回环。认不出来的写法一律按「不是回环」处理（宁可多喊一句）。
func addrIsLoopback(addr string) bool {
	host := strings.TrimSpace(addr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h // 带端口的常规写法：只看 host 部分
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]") // 去掉 IPv6 的方括号
	if host == "" {
		return false // ":8080" 这种写法 = 所有网卡
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// frpExposureWarning：配了 frpc 且登录未开 → 一句 [boot] 警告；否则空串。
// 口径与 /api/frp/status 的 unprotected 一致（见 frpc.go）：只要给了 frpc 配置就算隧道风险，
// 至于是 bad-config 还是 connected 交给界面与启动检查自己说。
func frpExposureWarning(loginEnabled, frpcConfigured bool) string {
	if loginEnabled || !frpcConfigured {
		return ""
	}
	return "[boot] 警告：frp 隧道已启用但登录未开启 —— 隧道会把本服务原样暴露到 frps 那一侧，" +
		"而 /api/* 当前没有任何鉴权：任何能连上 frps 端口的人都能读稿件、改文件、动 Git 凭据。" + loginFixHint
}

// openAddrWarning：登录未开且监听地址不是回环 → 一句 [boot] 警告；否则空串。
// 地址按 strconv.Quote 写出来：它来自启动参数，控制字符不该原样进日志（防日志注入）。
func openAddrWarning(loginEnabled bool, addr string) string {
	if loginEnabled || addrIsLoopback(addr) {
		return ""
	}
	return "[boot] 警告：登录未启用，而监听地址 " + strconv.Quote(strings.TrimSpace(addr)) +
		" 绑的不是回环（\":8080\" / \"0.0.0.0:8080\" 这类写法等于所有网卡都在听）—— " +
		"同一网络里的任何设备都能直接读改写 /api/*。" + loginFixHint +
		"只想本机访问就把监听地址改成 127.0.0.1:8080。"
}

// exposureWarnings 汇总本次启动该打的鉴权缺口警告（0–2 条，顺序固定：先隧道、再监听地址）。
// 纯函数：表驱动可以直接把每种组合钉住（见 auth_test.go）。
func exposureWarnings(loginEnabled, frpcConfigured bool, addr string) []string {
	out := []string{}
	if w := frpExposureWarning(loginEnabled, frpcConfigured); w != "" {
		out = append(out, w)
	}
	if w := openAddrWarning(loginEnabled, addr); w != "" {
		out = append(out, w)
	}
	return out
}

// logExposureWarnings 把上面的警告逐条走 logWarnf 打出来（quiet 级别下不出，与其余警告同一门槛）。
// main.go 只调这一句：判断和文案都在纯函数里，测试不用伪造 flag 也不用起进程。
func logExposureWarnings(loginEnabled, frpcConfigured bool, addr string) {
	for _, w := range exposureWarnings(loginEnabled, frpcConfigured, addr) {
		logWarnf("%s", w)
	}
}
