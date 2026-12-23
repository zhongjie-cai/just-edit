// frp 隧道监督：拉起 frpc、接管日志并判定连线状态、持续对外汇报、退出时收掉子进程。
//
// 「全修」批次 3 定下的对外契约：
//   - /api/frp/status 只允许 GET，误用方法 → 405 "GET only"（与其它只读接口同一文案）；
//   - frpcSt 的初值就是 off / "未启用"，三个数组字段非 nil，所以 phase 不会出现枚举外的空串；
//   - admin 段（配了 frpc 管理接口时才有）在任何探测结果下键集合一致，缺的值补零值。
//
// 之后补的一条安全契约：响应顶层恒带一个布尔 `unprotected` = 「配了 frpc 隧道」且「登录未启用」，
// 也就是 /api/* 完全裸奔。前端据此把顶栏徽标切成警示态，界面上不再只有 README 里的文字提醒。

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------------- frp 隧道（可选：启动时拉起 frpc，并持续汇报连线状态） ----------------

// envFrpcConfig 与 -frpc-config 等价；envFrpcBin 可显式指定 frpc 可执行文件（默认自动查找）。
const (
	envFrpcConfig = "JUST_EDIT_FRPC_CONFIG"
	envFrpcBin    = "JUST_EDIT_FRPC_BIN"
)

const (
	frpcCheckWindow = 15 * time.Second // 启动后等待 frpc 报「已连上服务器」的时间窗
	frpcLogKeep     = 60               // 内存中保留的最近 frpc 日志行数
)

// frpcStatus 是对外暴露的隧道状态快照，绝不包含 token / secretKey 之类的敏感值。
// phase：off（未配置）| bad-config（路径无效）| no-frpc（找不到 frpc）|
//
//	starting | connecting | connected | exited
//
// phase 只会是上面枚举里的值：连「没跑过 startFrpc」的初值也是 off（见 frpcInitialStatus）。
type frpcStatus struct {
	Enabled      bool     `json:"enabled"`
	Phase        string   `json:"phase"`
	Note         string   `json:"note"`
	Guard        string   `json:"guard,omitempty"` // 退出兜底方式：pdeathsig（Linux）| signals-only（其它平台）
	ConfigPath   string   `json:"configPath,omitempty"`
	BinPath      string   `json:"binPath,omitempty"`
	Running      bool     `json:"running"`
	PID          int      `json:"pid,omitempty"`
	Connected    bool     `json:"connected"`
	RunID        string   `json:"runID,omitempty"`
	Proxies      []string `json:"proxies"`
	ReadyProxies []string `json:"readyProxies"`
	LastError    string   `json:"lastError,omitempty"`
	StartedAt    string   `json:"startedAt,omitempty"`
	ExitedAt     string   `json:"exitedAt,omitempty"`
	ExitErr      string   `json:"exitError,omitempty"`
	UptimeSec    int64    `json:"uptimeSeconds"`
	RecentLog    []string `json:"recentLog"`
}

var (
	frpcMu sync.Mutex
	// frpcSt 的初值就是「未启用」基线：任何绕过 main()（也就绕过 startFrpc）的挂载方式
	// —— API 契约测试、别人拿 newMux 直接挂路由 —— 对外都只会给出枚举内的 phase。
	frpcSt      = frpcInitialStatus()
	frpcCmd     *exec.Cmd
	frpcDone    chan struct{} // cmd.Wait() 返回后关闭，用来确认 frpc 真的没了
	frpcStarted time.Time
	frpcAdmin   *frpcAdminTarget // 配置里带 webServer / adminAddr 时，可向 frpc 自身要状态
)

// frpcInitialStatus 返回 frpcSt 的初值基线（phase=off、note=未启用，三个数组非 nil）。
// 测试复位包级状态时也用它，保证「初值」与「复位值」永远是同一份形状。
func frpcInitialStatus() frpcStatus {
	return frpcStatus{
		Phase:        "off",
		Note:         "未启用",
		Proxies:      []string{},
		ReadyProxies: []string{},
		RecentLog:    []string{},
	}
}

// frpcAdminTarget 是 frpc 自带的管理接口（frpc.toml 里的 webServer 段）。
type frpcAdminTarget struct {
	url      string // http://<addr>:<port>/api/status
	user     string
	password string
}

var (
	frpcAnsiRe     = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	frpcRunIDRe    = regexp.MustCompile(`get run id \[([^\]]*)\]`)
	frpcProxyAddRe = regexp.MustCompile(`proxy added: \[([^\]]*)\]`)
	frpcProxyOKRe  = regexp.MustCompile(`\[([^\]]+)\] start proxy success`)
	// frpc 的报错行里可能带上 token=… / secretKey = …，落日志或回前端前先抹掉。
	frpcSecretRe = regexp.MustCompile(`(?i)(token|secret[-_ ]?key|password)(\s*[=:]\s*)\S+`)
)

// redactFrp 去掉 frpc 日志里的令牌类字段，再复用 git 那套 URL 内嵌凭据脱敏。
func redactFrp(s string) string {
	s = frpcSecretRe.ReplaceAllString(s, "$1$2***")
	return redactCred(s)
}

// frpcBinNames 给出该平台上可能承载 frpc 的文件名。
// 分隔符做成参数（而不是就地读 filepath.Separator）是为了让覆盖率可证：
// filepath.Separator 是编译期常量，Linux 上「== '\\\\'」那条分支在原地永远不可达，
// 打桩也改不动它；参数化之后 Linux 那次跑也能把两个分支都执行到。
func frpcBinNames(sep rune) []string {
	names := []string{"frpc"}
	if sep == '\\' {
		names = append(names, "frpc.exe")
	}
	return names
}

// frpcFindBin 按「显式环境变量 → PATH → 当前目录 → 配置文件所在目录」的顺序找 frpc。
// Windows 上用户常把 frpc.exe 直接放在工作目录里，PATH 里没有也要能用。
func frpcFindBin(cfgPath string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(envFrpcBin)); v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			if st, e := os.Stat(abs); e == nil && !st.IsDir() {
				return abs, nil
			}
		}
		return "", fmt.Errorf("%s 指向的文件不存在: %s", envFrpcBin, v)
	}
	if p, err := exec.LookPath("frpc"); err == nil {
		return p, nil
	}
	names := frpcBinNames(filepath.Separator)
	dirs := []string{}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	if cfgPath != "" {
		dirs = append(dirs, filepath.Dir(cfgPath))
	}
	for _, d := range dirs {
		for _, n := range names {
			cand := filepath.Join(d, n)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("找不到 frpc 可执行文件（PATH / 当前目录 / 配置目录都没有）")
}

// frpcDetectAdmin 容忍式扫一遍 frpc 配置，认出 webServer（新版）或 adminAddr（旧版）段。
// 只读，不修改用户的配置文件。
func frpcDetectAdmin(cfgPath string) *frpcAdminTarget {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var addr, port, user, pass string
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "webserver.addr", "adminaddr":
			addr = v
		case "webserver.port", "adminport":
			port = v
		case "webserver.user", "adminuser":
			user = v
		case "webserver.password", "adminpassword":
			pass = v
		}
	}
	if port == "" {
		return nil
	}
	if addr == "" {
		addr = "127.0.0.1"
	}
	return &frpcAdminTarget{url: "http://" + addr + ":" + port + "/api/status", user: user, password: pass}
}

// startFrpc 在启动阶段拉起 frpc：配置为空就不启用；路径无效或找不到 frpc 只记录问题，
// 绝不因为隧道起不来而让 just-edit 自己起不来。
func startFrpc(cfgArg string) {
	cfgArg = strings.TrimSpace(cfgArg)
	if cfgArg == "" {
		frpcMu.Lock()
		frpcSt = frpcStatus{Enabled: false, Phase: "off", Note: "未配置 -frpc-config / " + envFrpcConfig,
			Proxies: []string{}, ReadyProxies: []string{}, RecentLog: []string{}}
		frpcMu.Unlock()
		return
	}
	abs, err := filepath.Abs(cfgArg)
	if err != nil {
		abs = cfgArg
	}
	// 幂等保护：已经有一个 frpc 在监督中就不要再拉一份 —— 多拉一份会多出两套日志管道
	// 和两个监督 goroutine，包级句柄还被覆盖，之前那个 frpc 就没人收了（stopFrpc 只认最后一次）。
	// stopFrpc 会把 frpcCmd 置 nil，所以「先停再起」仍然走得通。
	frpcMu.Lock()
	running, phase, pid := frpcCmd != nil && frpcSt.Running, frpcSt.Phase, frpcSt.PID
	frpcMu.Unlock()
	if running {
		logInfof("frpc 已在运行（phase=%s pid=%d），忽略重复的启动请求", phase, pid)
		return
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() {
		frpcMu.Lock()
		frpcSt = frpcStatus{Enabled: true, Phase: "bad-config", ConfigPath: abs,
			Note:    "配置文件不存在或不是普通文件",
			Proxies: []string{}, ReadyProxies: []string{}, RecentLog: []string{}}
		frpcMu.Unlock()
		logWarnf("frpc config invalid: %s (%v) — 隧道未启动", abs, err)
		return
	}
	bin, err := frpcFindBin(abs)
	if err != nil {
		frpcMu.Lock()
		frpcSt = frpcStatus{Enabled: true, Phase: "no-frpc", ConfigPath: abs,
			Note:    err.Error(),
			Proxies: []string{}, ReadyProxies: []string{}, RecentLog: []string{}}
		frpcMu.Unlock()
		logWarnf("frpc not available: %v — 隧道未启动", err)
		return
	}
	frpcAdmin = frpcDetectAdmin(abs)

	cmd := exec.Command(bin, "-c", abs)
	cmd.Dir = filepath.Dir(abs) // 配置里的相对路径（日志、unix socket）按配置所在目录解析
	cmd.Env = os.Environ()      // 不注入任何密钥；frpc 自己读配置文件
	// 日志管道自己造 os.Pipe，不用 io.Pipe：os/exec 把它的复制 goroutine 跑完时不会替我们
	// 关写入端，io.Pipe 的读端就永远等不到 EOF —— frpc 早就死了，这边还卡在读日志，
	// cmd.Wait 也就不会被调用，状态一直停在 running，退出时也没法确认 frpc 真的收掉了。
	// 真管道 + 起完立刻关掉本进程这一份写端，读端 EOF 就只取决于 frpc 的死活。
	logR, logW, perr := os.Pipe()
	if perr == nil {
		cmd.Stdout, cmd.Stderr = logW, logW // frpc 0.7x 把控制台日志写到 stdout，两个都接到同一个管道
	} else {
		logWarnf("frpc log pipe unavailable: %v（frpc 照常启动，只是看不到它的日志）", perr)
	}
	// 启动方式按平台走：Linux 上设 PDEATHSIG 并在一个永不退出的锁定线程上 fork，
	// 于是 kill -9 / OOM / 崩溃时内核也会把 frpc 收掉；其它平台就是普通 fork，只靠下面的信号处理。
	guard := "signals-only"
	note, err := startFrpcProcess(cmd)
	if err != nil {
		if logW != nil {
			_ = logW.Close()
		}
		if logR != nil {
			_ = logR.Close()
		}
		frpcMu.Lock()
		frpcSt = frpcStatus{Enabled: true, Phase: "exited", ConfigPath: abs, BinPath: bin,
			Note: "frpc 启动失败", ExitErr: err.Error(),
			Proxies: []string{}, ReadyProxies: []string{}, RecentLog: []string{}}
		frpcMu.Unlock()
		logWarnf("frpc start failed: %v", err)
		return
	}
	if note != "" {
		guard = "pdeathsig"
		logInfof("frpc guard: %s", note)
	}
	if logW != nil {
		_ = logW.Close() // 本进程不再持有写端，EOF 只代表 frpc 退出
	}

	done := make(chan struct{})
	frpcMu.Lock()
	frpcCmd = cmd
	frpcDone = done // 包级变量会被 stopFrpc 置 nil，下面的 goroutine 只认这个局部 done
	frpcStarted = now()
	frpcSt = frpcStatus{
		Enabled: true, Phase: "starting", Guard: guard, Note: "已拉起 frpc，等待连接服务器",
		ConfigPath: abs, BinPath: bin, Running: true, PID: cmd.Process.Pid,
		StartedAt: frpcStarted.Format(time.RFC3339),
		Proxies:   []string{}, ReadyProxies: []string{}, RecentLog: []string{},
	}
	frpcMu.Unlock()
	logInfof("frpc started: bin=%s config=%s pid=%d (admin api: %v)", bin, abs, cmd.Process.Pid, frpcAdmin != nil)

	// 先把日志读干净（读到 EOF 就说明 frpc 走了）再 Wait，反过来会有竞态。
	go func() {
		if logR != nil {
			frpcReadLogs(logR)
			_ = logR.Close()
		}
		err := cmd.Wait()
		close(done)
		frpcNoteExit(err)
	}()
	go frpcVerifyStart()
}

// frpcReadLogs 把 frpc 的日志逐行收进内存环形缓冲，并镜像到本服务日志
// （frpc 的控制台输出被我们接管了，不镜像的话 docker logs / 终端里就看不到了）。
func frpcReadLogs(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 64*1024)
	for sc.Scan() {
		line := strings.TrimSpace(frpcAnsiRe.ReplaceAllString(sc.Text(), ""))
		if line == "" {
			continue
		}
		line = redactFrp(line)
		frpcAbsorbLine(line)
		logInfof("frpc: %s", line)
	}
	if err := sc.Err(); err != nil {
		logWarnf("frpc log pipe read error: %v", err)
	}
}

// frpcAbsorbLine 从一行 frpc 日志里提取状态标记。标记字符串取自 frpc 0.71 的实际输出。
func frpcAbsorbLine(line string) {
	frpcMu.Lock()
	defer frpcMu.Unlock()

	keep := append([]string{}, frpcSt.RecentLog...)
	keep = append(keep, line)
	if len(keep) > frpcLogKeep {
		keep = keep[len(keep)-frpcLogKeep:]
	}
	frpcSt.RecentLog = keep

	switch {
	case strings.Contains(line, "login to server success"):
		frpcSt.Connected = true
		frpcSt.Phase = "connected"
		frpcSt.Note = "已连上 frps"
		if m := frpcRunIDRe.FindStringSubmatch(line); len(m) == 2 {
			frpcSt.RunID = m[1]
		}
	case strings.Contains(line, "start proxy success"):
		if m := frpcProxyOKRe.FindStringSubmatch(line); len(m) == 2 && !containsStr(frpcSt.ReadyProxies, m[1]) {
			frpcSt.ReadyProxies = append(frpcSt.ReadyProxies, m[1])
		}
	case strings.Contains(line, "proxy added"):
		if m := frpcProxyAddRe.FindStringSubmatch(line); len(m) == 2 {
			for _, n := range strings.Fields(m[1]) {
				if !containsStr(frpcSt.Proxies, n) {
					frpcSt.Proxies = append(frpcSt.Proxies, n)
				}
			}
		}
	}
	if strings.Contains(line, "[E]") ||
		strings.Contains(line, "connect to server error") ||
		strings.Contains(line, "start new connection to server error") ||
		strings.Contains(line, "login to the server failed") {
		frpcSt.LastError = line
		if !frpcSt.Connected {
			frpcSt.Phase = "connecting"
			frpcSt.Note = "连不上 frps：检查 serverAddr / 端口 / token / 防火墙"
		}
	}
	if !frpcSt.Connected && frpcSt.Phase == "starting" && strings.Contains(line, "try to connect to server") {
		frpcSt.Phase = "connecting"
		frpcSt.Note = "正在连接 frps"
	}
}

// frpcNoteExit 记录 frpc 退出。loginFailExit=false 的配置下进程一般不会自己退出。
func frpcNoteExit(err error) {
	frpcMu.Lock()
	defer frpcMu.Unlock()
	frpcSt.Running = false
	frpcSt.PID = 0
	frpcSt.ExitedAt = now().Format(time.RFC3339)
	frpcSt.Phase = "exited"
	frpcSt.Note = "frpc 进程已退出"
	if err != nil {
		frpcSt.ExitErr = redactFrp(err.Error())
	}
	if frpcSt.Connected {
		frpcSt.Note = "曾经连上过，随后 frpc 进程退出"
	}
	logWarnf("frpc exited (connected=%v): %v", frpcSt.Connected, err)
}

// frpcVerifyStart 就是「后台验证是否启动成功」：时间窗到点后把结论写进状态并打进日志。
func frpcVerifyStart() {
	time.Sleep(frpcCheckWindow)
	frpcMu.Lock()
	defer frpcMu.Unlock()
	switch {
	case frpcSt.Connected:
		logInfof("frpc startup check: ok (connected, proxies=%d, run id=%s)", len(frpcSt.ReadyProxies), frpcSt.RunID)
	case frpcSt.Running:
		frpcSt.Note = "进程在跑，但还没连上 frps（检查 serverAddr / 端口 / token / 防火墙）"
		logInfof("frpc startup check: not connected yet, still running. last error: %s", frpcSt.LastError)
	default:
		logWarnf("frpc startup check: failed, process already exited: %s", frpcSt.ExitErr)
	}
}

// frpcAdminProbe 向 frpc 自己的管理接口要一份权威状态（需要在 frpc.toml 里配 webServer）。
// 返回 nil 只有一种情况：压根没配管理接口（那时 handleFrpcStatus 连 admin 字段都不带）。
//
// 只要不是 nil，键集合就与状态无关：url / reachable / httpStatus / status / reconnecting /
// connections / error / note —— 探测失败时 reachable=false、error 是原因，其余补零值
// （httpStatus 0、status 与 note 空串、reconnecting false、connections 空数组）。
// 前端因此永远不必按「某个键存不存在」分支，只看值。
func frpcAdminProbe() map[string]any {
	frpcMu.Lock()
	t := frpcAdmin
	frpcMu.Unlock()
	if t == nil {
		return nil
	}
	out := map[string]any{
		"url":          t.url,
		"reachable":    false,
		"httpStatus":   0,
		"status":       "",
		"reconnecting": false,
		"connections":  []map[string]any{},
		"error":        "",
		"note":         "",
	}
	req, err := http.NewRequest(http.MethodGet, t.url, nil)
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	if t.user != "" {
		req.SetBasicAuth(t.user, t.password)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	var parsed struct {
		Status       string `json:"status"`
		Reconnecting bool   `json:"reconnecting"`
		Connections  []struct {
			Name         string `json:"name"`
			Type         string `json:"type"`
			LastErr      string `json:"lastErr"`
			TrafficCount int64  `json:"trafficCount"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		out["error"] = "frpc 管理接口返回的不是预期 JSON (HTTP " + strconv.Itoa(res.StatusCode) + ")"
		return out
	}
	conns := []map[string]any{}
	for _, c := range parsed.Connections {
		conns = append(conns, map[string]any{
			"name": c.Name, "type": c.Type,
			"lastError": redactFrp(c.LastErr), "trafficCount": c.TrafficCount,
		})
	}
	out["reachable"] = res.StatusCode == http.StatusOK
	out["httpStatus"] = res.StatusCode
	out["status"] = parsed.Status
	out["reconnecting"] = parsed.Reconnecting
	out["connections"] = conns
	if parsed.Status == "" && len(conns) == 0 {
		// frpc 0.7x 的 /api/status 实测返回 {}，此时连线判断只能以 frpc 日志为准。
		out["note"] = "接口可达但没返回内容（frpc 0.7x 起 /api/status 是空对象），连线状态以 frpc 日志为准"
	}
	return out
}

// handleFrpcStatus 供前端轮询：进程状态 + 日志推导出的连线状态 + （若可用）frpc 自身状态。
// 方法守卫的文案与其它只读接口一致（英文 "GET only"）。
// frpcPID 返回当前 frpc 子进程的 pid（0 = 没有在跑）。git 侧收尸时要避开它：
// 那是本文件自己在 wait 的进程，退出状态被抢走会让 frpc 的退出日志出错。
func frpcPID() int {
	frpcMu.Lock()
	defer frpcMu.Unlock()
	if frpcCmd != nil {
		return frpcSt.PID
	}
	return 0
}

func handleFrpcStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	frpcMu.Lock()
	snap := frpcSt
	snap.Proxies = append([]string{}, frpcSt.Proxies...)
	snap.ReadyProxies = append([]string{}, frpcSt.ReadyProxies...)
	snap.RecentLog = append([]string{}, frpcSt.RecentLog...)
	// unprotected：给了 frpc 配置（隧道会把本服务送到 frps 那边）而登录没开 → /api/* 没有任何鉴权。
	// 口径与 main.go 那两句启动警告一致（见 auth.go 的 frpExposureWarning），
	// 差别只在这里连 bad-config / no-frpc 都算「配了隧道」：配置写错了随时可能修好并连上。
	// 前端拿到 true 就把顶栏徽标切成警示态（登录一开这个字段就回 false，警示自动收起）。
	unprotected := snap.Enabled && !authEnabled
	if !frpcStarted.IsZero() {
		end := now()
		if !frpcSt.Running && frpcSt.ExitedAt != "" {
			if t, err := time.Parse(time.RFC3339, frpcSt.ExitedAt); err == nil {
				end = t
			}
		}
		snap.UptimeSec = int64(end.Sub(frpcStarted).Seconds())
	}
	frpcMu.Unlock()
	resp := map[string]any{"ok": true, "frpc": snap, "unprotected": unprotected}
	if admin := frpcAdminProbe(); admin != nil {
		resp["admin"] = admin
	}
	writeJSON(w, http.StatusOK, resp)
}

// stopFrpc 在 just-edit 退出时顺手收掉 frpc 子进程，避免留下孤儿隧道。
// Kill 之后等 frpcDone 关闭（即 cmd.Wait 返回），这样日志里的 "frpc terminated" 是真的终止，
// 不是「我发过 Kill 了」。等多久都有上限，别让退出卡住。
func stopFrpc(wait time.Duration) {
	frpcMu.Lock()
	cmd, done := frpcCmd, frpcDone
	frpcCmd, frpcDone = nil, nil
	frpcMu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	// 先请 frpc 自己退：Linux 上 frpc 会处理 SIGTERM，隧道干净断开，frps 侧不会留半开连接。
	if serr := cmd.Process.Signal(syscall.SIGTERM); serr == nil && frpcClosed(done, 2*time.Second) {
		logInfof("frpc terminated by SIGTERM (pid %d)", pid)
		return
	}
	kerr := cmd.Process.Kill()
	if done == nil {
		if kerr != nil {
			logInfof("stop frpc failed: %v (pid %d)", kerr, pid)
			return
		}
		logInfof("frpc terminated (pid %d)", pid)
		return
	}
	// 等 cmd.Wait 返回再下结论。注意 Kill 报错不一定是「没收到」：
	// 对已经结束的进程再发信号会返回「process already finished」之类的错误，
	// 那种情况其实是我们想要的结果。
	select {
	case <-done:
		if kerr != nil {
			logInfof("frpc terminated (pid %d；Kill 返回 %v，但它本来就已经在退出了)", pid, kerr)
			return
		}
		logInfof("frpc terminated (pid %d)", pid)
	case <-time.After(wait):
		logWarnf("frpc (pid %d) 已发 SIGTERM+Kill 但未确认退出（Kill: %v）；Linux 上本进程退出时内核的 PDEATHSIG 还会再兜一道", pid, kerr)
	}
}

// frpcClosed 在 d 时间内等 done 关闭（= cmd.Wait 已返回，frpc 真的没了）。
func frpcClosed(done chan struct{}, d time.Duration) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}
