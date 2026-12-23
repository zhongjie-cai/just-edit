package main

// frpc.go 的单元测试：每个函数逐分支覆盖（错误分支也触发）。
// 外部依赖全部打桩（gomocker v2）：exec.LookPath / startFrpcProcess / (*exec.Cmd).Wait /
// (*http.Client).Do / (*os.Process).Signal / (*os.Process).Kill / filepath.Abs / time.Sleep。
// 绝不允许真的拉起 frpc、真的联网：状态轮询用打桩的 (*http.Client).Do 返回构造的 *http.Response。
// 监督 goroutine（日志读取 + frpcVerifyStart）用「桩内阻塞的门」钉住，断言完状态后再放闸，
// 用例结束前让它干净退出，不泄漏 goroutine。
//
// 跑法（必须带 -gcflags=all=-l，否则打桩不生效）：
//
//	go test -gcflags=all=-l -coverprofile=coverage_frp.out github.com/zhongjie-cai/just-edit
//	go tool cover -func=coverage_frp.out | Select-String 'frpc.go|frpc_guard_other.go'

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// ---------------- 测试辅助 ----------------

// setupFrpcGlobals 快照并重置 frpc 的全部包级状态（frpcSt / frpcCmd / frpcDone / frpcStarted / frpcAdmin），
// 测试结束用 t.Cleanup 还原。本包测试串行跑（禁止 t.Parallel），不会互相打架。
func setupFrpcGlobals(t *testing.T) {
	t.Helper()
	frpcMu.Lock()
	oldSt, oldCmd, oldDone := frpcSt, frpcCmd, frpcDone
	oldStarted, oldAdmin := frpcStarted, frpcAdmin
	frpcSt = frpcInitialStatus() // 与包级初值同一份基线：phase=off / note=未启用 / 三个数组非 nil
	frpcCmd, frpcDone, frpcAdmin = nil, nil, nil
	frpcStarted = time.Time{}
	frpcMu.Unlock()
	t.Cleanup(func() {
		frpcMu.Lock()
		frpcSt, frpcCmd, frpcDone = oldSt, oldCmd, oldDone
		frpcStarted, frpcAdmin = oldStarted, oldAdmin
		frpcMu.Unlock()
	})
}

// setFrpcFields 在锁内改包级状态，供直接调用型用例摆好前置条件。
func setFrpcFields(st frpcStatus, cmd *exec.Cmd, done chan struct{}, started time.Time, admin *frpcAdminTarget) {
	frpcMu.Lock()
	frpcSt = st
	frpcCmd, frpcDone, frpcStarted, frpcAdmin = cmd, done, started, admin
	frpcMu.Unlock()
}

// frpcSnapshot 加锁读一份状态快照（断言用，避免和监督 goroutine 竞态）。
func frpcSnapshot() frpcStatus {
	frpcMu.Lock()
	defer frpcMu.Unlock()
	st := frpcSt
	st.Proxies = append([]string{}, st.Proxies...)
	st.ReadyProxies = append([]string{}, st.ReadyProxies...)
	st.RecentLog = append([]string{}, st.RecentLog...)
	return st
}

// waitUntil 轮询等待条件成立。注意这里刻意不用 time.Sleep：测试里 time.Sleep 常常正被打桩。
func waitUntil(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待超时（%v）：%s", d, what)
		}
		<-time.After(10 * time.Millisecond)
	}
}

// captureLogs 把标准 log 输出临时接到缓冲区，返回缓冲区（t.Cleanup 里还原）。
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldW := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldW) })
	return &buf
}

// frpcErrReader Read 永远报错（同时实现 io.ReadCloser），用来触发「管道/响应体读失败」分支（不碰真管道）。
type frpcErrReader struct{}

func (frpcErrReader) Read(p []byte) (int, error) { return 0, errors.New("管道读取 boom") }

func (frpcErrReader) Close() error { return nil }

// writeTempFile 在 dir 下写一个文件，返回完整路径。
func writeTempFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("写测试文件失败: %v", err)
	}
	return p
}

// localFrpcBinName 本地目录兜底时该建哪个文件名。
// 生产代码里 names 只在 Windows（filepath.Separator == '\\'）才追加 "frpc.exe"，
// Linux/macOS 只试 "frpc"。用例按平台挑名字，两边都真实命中同一份代码路径。
func localFrpcBinName() string {
	if runtime.GOOS == "windows" {
		return "frpc.exe"
	}
	return "frpc"
}

// dummyChildHarness 用本地哑子进程（绝不是 frpc）走一遍 startFrpc 的真实路径：
// 真 os.Pipe、真 cmd.Start（在 startFrpcProcess 桩的副作用里调，只为拿真句柄），
// 但把监督 goroutine 会调用的 (*exec.Cmd).Wait 与 frpcVerifyStart 的 time.Sleep 钉在「门」上，
// 让测试先断言启动后的状态，收尾时放闸：Wait 返回 → close(done) → noteExit → 状态 exited，
// VerifyStart 随后只在无竞态的 default 分支打日志。两个 goroutine 都在用例内干净结束。
type dummyChildHarness struct {
	bin       string // 本地哑子进程绝对路径
	children  []*exec.Cmd
	startErrs []error
	waitGate  chan struct{}
	sleepGate chan struct{}
	waitOnce  sync.Once
	sleepOnce sync.Once
}

// dummyChildBin 按平台挑一个无害的真可执行文件当「哑子进程」：
//   - Windows: ping.exe（拿到 -c <toml> 这种参数会因用法错误立刻退出）；
//   - Linux/其他 Unix: /bin/true（忽略参数，立刻以 0 退出，同样绝不会碰 frpc）。
//
// 两者都只是提供真实的进程句柄 + 真管道的 EOF，行为与 frpc 无关，所以按平台分支即可。
func dummyChildBin() (string, error) {
	if runtime.GOOS == "windows" {
		return exec.LookPath("ping")
	}
	for _, name := range []string{"/bin/true", "true"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errors.New("找不到 /bin/true 这样的哑子进程")
}

// reapDummyChildren 真实回收哑子进程。
// harness 把 (*exec.Cmd).Wait 打桩了，生产代码不会真 wait，Linux 上就会留下僵尸进程；
// 这里改用没有被打桩的 (*os.Process).Wait 收尸。Windows 上进程句柄由 Go 的 finalizer 处理，
// 保持原有用例行为，不做额外等待。
func reapDummyChildren(t *testing.T, children []*exec.Cmd) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	for _, c := range children {
		if c == nil || c.Process == nil {
			continue
		}
		pid := c.Process.Pid
		waited := make(chan error, 1)
		go func(p *os.Process) {
			_, err := p.Wait()
			waited <- err
		}(c.Process)
		select {
		case err := <-waited:
			if err != nil {
				t.Errorf("回收哑子进程 pid=%d 失败: %v", pid, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("哑子进程 pid=%d 迟迟没退出，僵尸没回收", pid)
		}
	}
}

func newDummyChildHarness(t *testing.T, m gomocker.Mocker, startNote string, times int) *dummyChildHarness {
	t.Helper()
	h := &dummyChildHarness{waitGate: make(chan struct{}), sleepGate: make(chan struct{})}
	// 打桩之前先真实解析哑子进程的路径（Windows 用 ping，Linux 用 /bin/true；都会很快自己退出）。
	bin, err := dummyChildBin()
	if err != nil {
		t.Fatalf("本测试需要本地哑子进程（不是 frpc）: %v", err)
	}
	h.bin = bin
	t.Cleanup(func() {
		h.waitOnce.Do(func() { close(h.waitGate) })
		h.sleepOnce.Do(func() { close(h.sleepGate) })
		reapDummyChildren(t, h.children)
	})
	m.Stub(exec.LookPath).Returns(bin, nil).Once() // frpcFindBin 在 PATH 命中；exec.Command 内部再查时 Stub 复用最后一段
	m.Stub(startFrpcProcess).
		Returns(startNote, nil).
		SideEffects(gomocker.ParamSideEffect(0, 1, func(c *exec.Cmd) {
			h.startErrs = append(h.startErrs, c.Start()) // 真 Start 只为拿真进程句柄；进程随后自己退出
			h.children = append(h.children, c)
		})).
		Times(times)
	m.Stub((*exec.Cmd).Wait).
		Returns(errors.New("哑子进程已退出（模拟）")).
		SideEffects(gomocker.GeneralSideEffect(0, func() { <-h.waitGate })). // 钉住监督 goroutine（此时哑子进程早已退出，真管道已 EOF）
		Times(times)
	m.Stub(time.Sleep).
		Returns().
		SideEffects(gomocker.GeneralSideEffect(0, func() { <-h.sleepGate })). // 钉住 frpcVerifyStart 的 15s 时间窗
		Times(times)
	return h
}

// releaseWait 放闸：监督 goroutine 的 Wait 返回，close(done) + frpcNoteExit 发生。
func (h *dummyChildHarness) releaseWait() { h.waitOnce.Do(func() { close(h.waitGate) }) }

// releaseSleep 放闸：frpcVerifyStart 醒来（状态已 exited，走 default 分支只打日志）。
func (h *dummyChildHarness) releaseSleep() { h.sleepOnce.Do(func() { close(h.sleepGate) }) }

// ---------------- frpcSt 的初值（批次 3 D） ----------------

// frpcPhaseEnum 是 frpcStatus.Phase 的文档化枚举（与 frpc.go 的注释一一对应）。
var frpcPhaseEnum = []string{"off", "bad-config", "no-frpc", "starting", "connecting", "connected", "exited"}

// 基线本身必须是「枚举内」的 off：phase=off、note=未启用、三个数组非 nil，
// 且不带任何启用 / 运行期字段 —— 否则任何绕过 main()（不跑 startFrpc）的挂载
// 都会把 phase:"" 端给 /api/frp/status。
func TestFrpcInitialStatus_isOffBaseline(t *testing.T) {
	st := frpcInitialStatus()
	if st.Phase != "off" || st.Note != "未启用" {
		t.Fatalf("初值 = phase %q / note %q, want off / 未启用", st.Phase, st.Note)
	}
	if !containsStr(frpcPhaseEnum, st.Phase) {
		t.Fatalf("初值 phase %q 不在文档化枚举内", st.Phase)
	}
	if st.Enabled || st.Running || st.Connected || st.PID != 0 {
		t.Fatalf("初值不该带启用 / 运行痕迹: %+v", st)
	}
	if st.Proxies == nil || st.ReadyProxies == nil || st.RecentLog == nil {
		t.Fatalf("三个数组必须是非 nil 的空数组: %+v", st)
	}
	if len(st.Proxies)+len(st.ReadyProxies)+len(st.RecentLog) != 0 {
		t.Fatalf("三个数组必须是空的: %+v", st)
	}
	if st.Guard != "" || st.ConfigPath != "" || st.BinPath != "" || st.RunID != "" ||
		st.LastError != "" || st.StartedAt != "" || st.ExitedAt != "" || st.ExitErr != "" || st.UptimeSec != 0 {
		t.Fatalf("初值不该带任何运行期字段: %+v", st)
	}
}

// 源码级钉住：包级 frpcSt 的声明就是用这份基线（改回 `frpcStatus{Proxies: …}` 那种
// 空 phase 的字面量，这条就会红 —— 包级初值本身没法在别的用例跑过之后再观察一次）。
func TestFrpcStatusPackageVarUsesInitialBaseline(t *testing.T) {
	src, err := os.ReadFile("frpc.go")
	if err != nil {
		t.Fatalf("读 frpc.go 失败: %v", err)
	}
	if !regexp.MustCompile(`frpcSt\s*=\s*frpcInitialStatus\(\)`).Match(src) {
		t.Fatal("frpc.go 里包级 frpcSt 的初值不再是 frpcInitialStatus()：phase 会退回枚举外的空串")
	}
}

// startFrpc 各分支写入的 phase 取值没被这批动过：全部仍在枚举内。
func TestFrpcBranchPhasesStayInEnum(t *testing.T) {
	src, err := os.ReadFile("frpc.go")
	if err != nil {
		t.Fatalf("读 frpc.go 失败: %v", err)
	}
	matches := regexp.MustCompile(`Phase:\s*"([a-z-]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(matches) < len(frpcPhaseEnum)-1 {
		t.Fatalf("frpc.go 里写 phase 的地方太少（%d 处），像是源码结构变了", len(matches))
	}
	for _, m := range matches {
		if !containsStr(frpcPhaseEnum, m[1]) {
			t.Fatalf("frpc.go 写入的 phase %q 不在枚举内", m[1])
		}
	}
}

// ---------------- redactFrp ----------------

// 分支：token / secretKey / password 字段脱敏 + URL 内嵌凭据脱敏；无敏感内容时原样返回。
func TestRedactFrp_secretsAndURLCred(t *testing.T) {
	got := redactFrp(`login token = abc123 secretKey=xyz pass word password: p@ss https://alice:s3cr3t@frps.example.com/x`)
	if !strings.Contains(got, "token = ***") || !strings.Contains(got, "secretKey=***") {
		t.Fatalf("token/secretKey 未脱敏: %q", got)
	}
	if strings.Contains(got, "abc123") || strings.Contains(got, "s3cr3t") {
		t.Fatalf("敏感值残留: %q", got)
	}
	if !strings.Contains(got, "https://***@frps.example.com/x") {
		t.Fatalf("URL 内嵌凭据未脱敏: %q", got)
	}
	if plain := redactFrp("[I] start proxy success"); plain != "[I] start proxy success" {
		t.Fatalf("无敏感内容不应被改动: %q", plain)
	}
}

// ---------------- frpcFindBin ----------------

// 分支：只有 Windows 的分隔符才追加 frpc.exe。
// 这段判断原来就地比较 filepath.Separator —— 它是编译期常量，Linux 上那条分支物理不可达，
// 打桩也救不了（没有可调用的入口）。frpcBinNames 把分隔符收成参数之后，两个分支在任一次
// 跑测里都能真正执行，Linux 侧覆盖率因此也能做到 100.0%。
func TestFrpcBinNames_windowsVersusPosix(t *testing.T) {
	win := frpcBinNames('\\')
	if len(win) != 2 || win[0] != "frpc" || win[1] != "frpc.exe" {
		t.Fatalf("Windows 分隔符应给出 frpc 与 frpc.exe: %v", win)
	}
	posix := frpcBinNames('/')
	if len(posix) != 1 || posix[0] != "frpc" {
		t.Fatalf("POSIX 分隔符不该追加 frpc.exe: %v", posix)
	}
}

// 分支：JUST_EDIT_FRPC_BIN 指向真实存在的文件 → 直接采用其绝对路径。
func TestFrpcFindBin_envBinValid(t *testing.T) {
	dir := t.TempDir()
	bin := writeTempFile(t, dir, "my-frpc.exe", "MZ")
	t.Setenv(envFrpcBin, bin)

	got, err := frpcFindBin("")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if want := filepath.Clean(bin); got != want {
		t.Fatalf("frpcFindBin = %q, want %q", got, want)
	}
}

// 分支：JUST_EDIT_FRPC_BIN 指向不存在的文件 / 目录 / Abs 失败 → 报「指向的文件不存在」。
func TestFrpcFindBin_envBinInvalid(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envFrpcBin, filepath.Join(dir, "not-exist.exe"))
	if _, err := frpcFindBin(""); err == nil || !strings.Contains(err.Error(), "指向的文件不存在") {
		t.Fatalf("不存在的 env bin 应报错, got %v", err)
	}
	t.Setenv(envFrpcBin, dir) // 指向目录也不行（!st.IsDir() 为假）
	if _, err := frpcFindBin(""); err == nil || !strings.Contains(err.Error(), "指向的文件不存在") {
		t.Fatalf("目录不应被当成 frpc, got %v", err)
	}

	// filepath.Abs 失败时也不该用相对路径继续，同样报「不存在」。
	m := gomocker.NewMocker(t)
	m.Stub(filepath.Abs).Returns("", errors.New("模拟：取不到工作目录")).Once()
	t.Setenv(envFrpcBin, "relative-frpc.exe")
	if _, err := frpcFindBin(""); err == nil || !strings.Contains(err.Error(), "指向的文件不存在") {
		t.Fatalf("Abs 失败应报错, got %v", err)
	}
}

// 分支：env 只有空白（视同未设置）+ exec.LookPath 命中 → 用 PATH 里的结果。
func TestFrpcFindBin_blankEnvLooksUpPATH(t *testing.T) {
	t.Setenv(envFrpcBin, "   ")
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("frpc").Returns("/usr/local/bin/frpc", nil).Once()

	got, err := frpcFindBin("")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != "/usr/local/bin/frpc" {
		t.Fatalf("frpcFindBin = %q", got)
	}
}

// 分支：LookPath 失败 + 当前目录里有 frpc（Windows 还会额外试 frpc.exe）→ 命中当前目录。
func TestFrpcFindBin_cwdFallback(t *testing.T) {
	dir := t.TempDir()
	name := localFrpcBinName()
	writeTempFile(t, dir, name, "MZ")
	t.Chdir(dir) // 测完自动还原原工作目录
	t.Setenv(envFrpcBin, "")
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("frpc").Returns("", exec.ErrNotFound).Once()

	got, err := frpcFindBin("")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != filepath.Join(dir, name) {
		t.Fatalf("frpcFindBin = %q, want 当前目录里的 %s", got, name)
	}
}

// 分支：LookPath 与当前目录都落空，但配置文件所在目录里有 frpc → 命中配置目录。
func TestFrpcFindBin_cfgDirFallback(t *testing.T) {
	empty := t.TempDir()
	t.Chdir(empty)
	cfgDir := t.TempDir()
	name := localFrpcBinName()
	writeTempFile(t, cfgDir, name, "MZ")
	cfg := writeTempFile(t, cfgDir, "frpc.toml", "serverAddr=\"1.2.3.4\"\n")
	t.Setenv(envFrpcBin, "")
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("frpc").Returns("", exec.ErrNotFound).Once()

	got, err := frpcFindBin(cfg)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != filepath.Join(cfgDir, name) {
		t.Fatalf("frpcFindBin = %q, want 配置目录里的 %s", got, name)
	}
}

// 分支：PATH / 当前目录 / 配置目录全落空 → 报「找不到 frpc 可执行文件」。
func TestFrpcFindBin_allMiss(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(envFrpcBin, "")
	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("frpc").Returns("", exec.ErrNotFound).Once()

	_, err := frpcFindBin(filepath.Join(t.TempDir(), "frpc.toml"))
	if err == nil || !strings.Contains(err.Error(), "找不到 frpc 可执行文件") {
		t.Fatalf("全落空应报错, got %v", err)
	}
}

// ---------------- frpcDetectAdmin ----------------

// 分支：配置文件读不出来（空路径 / 不存在）→ nil。
func TestFrpcDetectAdmin_missingFile(t *testing.T) {
	if got := frpcDetectAdmin(""); got != nil {
		t.Fatalf("空路径应为 nil, got %+v", got)
	}
	if got := frpcDetectAdmin(filepath.Join(t.TempDir(), "nope.toml")); got != nil {
		t.Fatalf("不存在的配置应为 nil, got %+v", got)
	}
}

// 分支：新版 webServer.addr/port/user/password → 拼出状态 URL；同时覆盖注释、空行、无 = 行的跳过。
func TestFrpcDetectAdmin_webServerSectionFull(t *testing.T) {
	cfg := writeTempFile(t, t.TempDir(), "frpc.toml",
		"\ufeff# 带 BOM\n\nwebServer.addr = '10.0.0.2'\nwebServer.port = \"7500\"\nwebServer.user = admin\nwebServer.password = 'pw'\n这行没有等号\n")
	got := frpcDetectAdmin(cfg)
	if got == nil {
		t.Fatal("应识别出 webServer 段")
	}
	if got.url != "http://10.0.0.2:7500/api/status" {
		t.Fatalf("url = %q", got.url)
	}
	if got.user != "admin" || got.password != "pw" {
		t.Fatalf("user/password = %q/%q", got.user, got.password)
	}
}

// 分支：只有 port（addr 缺省）→ 默认 127.0.0.1。
func TestFrpcDetectAdmin_defaultAddr(t *testing.T) {
	cfg := writeTempFile(t, t.TempDir(), "frpc.toml", "webServer.port=7500\n")
	got := frpcDetectAdmin(cfg)
	if got == nil || got.url != "http://127.0.0.1:7500/api/status" {
		t.Fatalf("缺 addr 应默认 127.0.0.1, got %+v", got)
	}
}

// 分支：只有 addr 没有 port → 不启用管理接口探测，nil。
func TestFrpcDetectAdmin_noPort(t *testing.T) {
	cfg := writeTempFile(t, t.TempDir(), "frpc.toml", "webServer.addr=\"1.2.3.4\"\n")
	if got := frpcDetectAdmin(cfg); got != nil {
		t.Fatalf("没有 port 应为 nil, got %+v", got)
	}
}

// 分支：旧版 adminAddr / adminPort / adminUser / adminPassword → 同样识别。
func TestFrpcDetectAdmin_legacyAdmin(t *testing.T) {
	cfg := writeTempFile(t, t.TempDir(), "frpc.toml",
		"adminAddr=\"frpc-local\"\nadminPort=7600\nadminUser=u1\nadminPassword=up1\n")
	got := frpcDetectAdmin(cfg)
	if got == nil || got.url != "http://frpc-local:7600/api/status" || got.user != "u1" || got.password != "up1" {
		t.Fatalf("旧版键未识别: %+v", got)
	}
}

// ---------------- startFrpc ----------------

// 分支：配置为空（含只有空白）→ 不启用，状态置 off，直接返回。
func TestStartFrpc_emptyConfigDisabled(t *testing.T) {
	setupFrpcGlobals(t)

	startFrpc("   ")
	snap := frpcSnapshot()
	if snap.Enabled || snap.Phase != "off" {
		t.Fatalf("空配置应为 Enabled=false Phase=off, got %+v", snap)
	}
	if !strings.Contains(snap.Note, envFrpcConfig) {
		t.Fatalf("Note 应提到环境变量名, got %q", snap.Note)
	}
	frpcMu.Lock()
	cmd, done := frpcCmd, frpcDone
	frpcMu.Unlock()
	if cmd != nil || done != nil {
		t.Fatal("空配置不该留下进程句柄")
	}
}

// 分支：配置路径不存在 / 是目录 → 状态置 bad-config，不起进程。
func TestStartFrpc_badConfig(t *testing.T) {
	setupFrpcGlobals(t)
	dir := t.TempDir()
	startFrpc(filepath.Join(dir, "不存在.toml"))
	snap := frpcSnapshot()
	if snap.Phase != "bad-config" || !snap.Enabled {
		t.Fatalf("不存在配置应 bad-config, got %+v", snap)
	}
	if snap.ConfigPath != filepath.Join(dir, "不存在.toml") {
		t.Fatalf("ConfigPath = %q", snap.ConfigPath)
	}
	if snap.Note != "配置文件不存在或不是普通文件" {
		t.Fatalf("Note = %q", snap.Note)
	}

	startFrpc(dir) // 存在但是目录（st.IsDir() 分支）
	if snap := frpcSnapshot(); snap.Phase != "bad-config" {
		t.Fatalf("目录配置应 bad-config, got %+v", snap)
	}
}

// 分支：filepath.Abs 失败 → 退回原始路径继续判定（仍走到 no-frpc）。
func TestStartFrpc_absErrorFallsBackToRawPath(t *testing.T) {
	setupFrpcGlobals(t)
	dir := t.TempDir()
	cfg := writeTempFile(t, dir, "frpc.toml", "serverAddr=\"1.2.3.4\"\n")
	t.Chdir(dir)
	t.Setenv(envFrpcBin, "")

	m := gomocker.NewMocker(t)
	m.Stub(filepath.Abs).Returns("", errors.New("模拟：取不到工作目录")).Once()
	m.Stub(exec.LookPath).Returns("", exec.ErrNotFound).Times(1)

	startFrpc(cfg)
	snap := frpcSnapshot()
	if snap.Phase != "no-frpc" {
		t.Fatalf("Abs 失败后应继续到 no-frpc, got %+v", snap)
	}
	if snap.ConfigPath != cfg {
		t.Fatalf("Abs 失败应保留原始路径, got %q want %q", snap.ConfigPath, cfg)
	}
}

// 分支：配置有效但 frpc 可执行文件找不到 → 状态置 no-frpc，Note 记查找失败原因。
func TestStartFrpc_binNotFound(t *testing.T) {
	setupFrpcGlobals(t)
	dir := t.TempDir()
	cfg := writeTempFile(t, dir, "frpc.toml", "serverAddr=\"1.2.3.4\"\n")
	t.Chdir(t.TempDir()) // 当前目录也没有 frpc(.exe)
	t.Setenv(envFrpcBin, "")

	m := gomocker.NewMocker(t)
	m.Mock(exec.LookPath).Expects("frpc").Returns("", exec.ErrNotFound).Once()

	startFrpc(cfg)
	snap := frpcSnapshot()
	if snap.Phase != "no-frpc" || !snap.Enabled {
		t.Fatalf("找不到 frpc 应 no-frpc, got %+v", snap)
	}
	if !strings.Contains(snap.Note, "找不到 frpc 可执行文件") {
		t.Fatalf("Note = %q", snap.Note)
	}
	if snap.ConfigPath != cfg {
		t.Fatalf("ConfigPath = %q", snap.ConfigPath)
	}
	frpcMu.Lock()
	admin := frpcAdmin
	frpcMu.Unlock()
	if admin != nil {
		t.Fatal("找不到 frpc 时不该解析出管理接口目标")
	}
}

// 分支：startFrpcProcess 返回错误 → 状态置 exited / Note=frpc 启动失败 / ExitErr 记录，
// 管道两端关闭，不留下进程句柄；同时覆盖 webServer 配置被解析进 frpcAdmin。
func TestStartFrpc_processStartFails(t *testing.T) {
	setupFrpcGlobals(t)
	dir := t.TempDir()
	cfg := writeTempFile(t, dir, "frpc.toml",
		"serverAddr=\"1.2.3.4\"\nwebServer.addr=\"127.0.0.1\"\nwebServer.port=7500\n")
	t.Setenv(envFrpcBin, "")

	m := gomocker.NewMocker(t)
	m.Stub(exec.LookPath).Returns("/usr/bin/frpc", nil).Once()
	m.Mock(startFrpcProcess).
		Expects(gomocker.Matches(func(c *exec.Cmd) bool { return c != nil && len(c.Args) == 3 && c.Args[1] == "-c" })).
		Returns("", errors.New("fork/exec /usr/bin/frpc: 拒绝访问（模拟）")).Once()

	startFrpc(cfg)
	snap := frpcSnapshot()
	if snap.Phase != "exited" || snap.Note != "frpc 启动失败" {
		t.Fatalf("启动失败应 exited/启动失败, got %+v", snap)
	}
	if snap.ExitErr != "fork/exec /usr/bin/frpc: 拒绝访问（模拟）" {
		t.Fatalf("ExitErr = %q", snap.ExitErr)
	}
	if snap.BinPath != "/usr/bin/frpc" || snap.ConfigPath != cfg {
		t.Fatalf("BinPath/ConfigPath = %q/%q", snap.BinPath, snap.ConfigPath)
	}
	frpcMu.Lock()
	cmd, done, admin := frpcCmd, frpcDone, frpcAdmin
	frpcMu.Unlock()
	if cmd != nil || done != nil {
		t.Fatal("启动失败不该留下句柄")
	}
	if admin == nil || admin.url != "http://127.0.0.1:7500/api/status" {
		t.Fatalf("frpcAdmin 应已按配置解析, got %+v", admin)
	}
}

// 分支：os.Pipe 创建失败 → 只打一行「管道不可用」日志，frpc 照常启动（logR/logW 均为 nil）。
func TestStartFrpc_pipeCreateFailureStillStarts(t *testing.T) {
	setupFrpcGlobals(t)
	cfg := writeTempFile(t, t.TempDir(), "frpc.toml", "serverAddr=\"1.2.3.4\"\n")
	t.Setenv(envFrpcBin, "")
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	h := newDummyChildHarness(t, m, "", 1)
	m.Stub(os.Pipe).Returns(nil, nil, errors.New("模拟：创建管道失败")).Once()

	startFrpc(cfg)
	if len(h.startErrs) != 1 || h.startErrs[0] != nil {
		t.Fatalf("哑子进程应照常启动: %v", h.startErrs)
	}
	if snap := frpcSnapshot(); !snap.Running || snap.Phase != "starting" {
		t.Fatalf("管道失败不该影响启动: %+v", snap)
	}
	if !strings.Contains(buf.String(), "frpc log pipe unavailable: 模拟：创建管道失败") {
		t.Fatalf("应记管道不可用日志, got %q", buf.String())
	}

	h.releaseWait()
	waitUntil(t, 5*time.Second, "状态转为 exited", func() bool {
		return frpcSnapshot().Phase == "exited"
	})
	h.releaseSleep()
}

// 分支：一切顺利 → 真管道接管 + 监督 goroutine 上线，状态 starting / Running / PID 真实，
// note 非空时 Guard 记 pdeathsig；随后放闸让 goroutine 干净退场（done 关闭 + 状态 exited）。
func TestStartFrpc_successStartsMonitor(t *testing.T) {
	setupFrpcGlobals(t)
	dir := t.TempDir()
	cfg := writeTempFile(t, dir, "frpc.toml", "serverAddr=\"1.2.3.4\"\n")
	t.Setenv(envFrpcBin, "")

	m := gomocker.NewMocker(t)
	h := newDummyChildHarness(t, m, "模拟：已设 PDEATHSIG", 1)

	startFrpc(cfg)
	if len(h.startErrs) != 1 || h.startErrs[0] != nil {
		t.Fatalf("哑子进程启动失败: %v", h.startErrs)
	}
	child := h.children[0]

	snap := frpcSnapshot()
	if !snap.Enabled || !snap.Running || snap.Phase != "starting" {
		t.Fatalf("启动成功后应 starting/Running, got %+v", snap)
	}
	if snap.Note != "已拉起 frpc，等待连接服务器" || snap.Guard != "pdeathsig" {
		t.Fatalf("Note/Guard = %q/%q", snap.Note, snap.Guard)
	}
	if snap.PID != child.Process.Pid || snap.BinPath != h.bin || snap.ConfigPath != cfg {
		t.Fatalf("PID/Bin/Config = %d/%q/%q", snap.PID, snap.BinPath, snap.ConfigPath)
	}
	if snap.StartedAt == "" {
		t.Fatal("StartedAt 应已记录")
	}
	frpcMu.Lock()
	gCmd, gDone := frpcCmd, frpcDone
	frpcMu.Unlock()
	if gCmd != child || gDone == nil {
		t.Fatal("frpcCmd/frpcDone 应指向刚启动的进程")
	}

	// 放闸收尾：Wait 桩返回 → close(done) → frpcNoteExit；goroutine 就此结束。
	h.releaseWait()
	waitUntil(t, 5*time.Second, "监督 goroutine 关闭 done", func() bool {
		select {
		case <-gDone:
			return true
		default:
			return false
		}
	})
	waitUntil(t, 5*time.Second, "状态转为 exited", func() bool {
		return frpcSnapshot().Phase == "exited"
	})
	snap = frpcSnapshot()
	if snap.Running || snap.PID != 0 || !strings.Contains(snap.ExitErr, "哑子进程已退出") {
		t.Fatalf("退出记录不对: %+v", snap)
	}

	// frpcVerifyStart 还钉在 time.Sleep 的门上；此刻状态已 exited，放闸后只会打日志。
	h.releaseSleep()
}

// 分支：startFrpcProcess 返回空 note → Guard 记 signals-only（Linux 上真 startFrpcProcess 一定带 note，
// 这条靠打桩喂空串覆盖；平台差异见 frpc_guard_linux_test.go / frpc_guard_other_test.go）。
func TestStartFrpc_emptyNoteGuardSignalsOnly(t *testing.T) {
	setupFrpcGlobals(t)
	cfg := writeTempFile(t, t.TempDir(), "frpc.toml", "serverAddr=\"1.2.3.4\"\n")
	t.Setenv(envFrpcBin, "")

	m := gomocker.NewMocker(t)
	h := newDummyChildHarness(t, m, "", 1)

	startFrpc(cfg)
	if len(h.startErrs) != 1 || h.startErrs[0] != nil {
		t.Fatalf("哑子进程启动失败: %v", h.startErrs)
	}
	if snap := frpcSnapshot(); snap.Guard != "signals-only" {
		t.Fatalf("空 note 时 Guard 应为 signals-only, got %q", snap.Guard)
	}
	h.releaseWait()
	waitUntil(t, 5*time.Second, "状态转为 exited", func() bool {
		return frpcSnapshot().Phase == "exited"
	})
	h.releaseSleep()
}

// 分支：重复 start 的幂等保护 —— 已经有一个 frpc 在被监督时，第二次调用直接返回：
// 不再拉进程、不覆盖 frpcCmd/frpcDone、不动状态快照。（早先没有这道保护，第二次会把句柄
// 覆盖掉，前一个 frpc 就没人收了。）收尾仍由本测试放闸，不留孤儿、不泄漏 goroutine。
func TestStartFrpc_secondStartIgnoredWhileRunning(t *testing.T) {
	setupFrpcGlobals(t)
	cfg := writeTempFile(t, t.TempDir(), "frpc.toml", "serverAddr=\"1.2.3.4\"\n")
	t.Setenv(envFrpcBin, "")

	m := gomocker.NewMocker(t)
	h := newDummyChildHarness(t, m, "", 1) // 只允许真的起一次

	startFrpc(cfg)
	frpcMu.Lock()
	cmd1, done1, snap1 := frpcCmd, frpcDone, frpcSt
	frpcMu.Unlock()
	if cmd1 == nil || done1 == nil {
		t.Fatal("第一次 start 应建立 frpcCmd 与 done 通道")
	}

	startFrpc(cfg) // 第二次必须被幂等保护挡在外面
	frpcMu.Lock()
	cmd2, done2, snap2 := frpcCmd, frpcDone, frpcSt
	frpcMu.Unlock()
	if len(h.children) != 1 {
		t.Fatalf("重复 start 不该再拉进程, 哑子进程数 = %d", len(h.children))
	}
	if cmd2 != cmd1 || done2 != done1 {
		t.Fatal("重复 start 不该覆盖 frpcCmd / frpcDone")
	}
	if snap2.PID != snap1.PID || snap2.Phase != snap1.Phase || snap2.StartedAt != snap1.StartedAt {
		t.Fatalf("重复 start 不该改动状态: before %+v after %+v", snap1, snap2)
	}

	// 放闸收尾：监督 goroutine 走完 Wait → close(done) → noteExit。
	h.releaseWait()
	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("监督 goroutine 没有干净退出")
	}
	h.releaseSleep()

	// stopFrpc 会把句柄清空，所以「先停再起」这条路依然走得通。
	stopFrpc(time.Second)
	frpcMu.Lock()
	cmdAfterStop := frpcCmd
	frpcMu.Unlock()
	if cmdAfterStop != nil {
		t.Fatal("stopFrpc 后 frpcCmd 应被清空，否则再也起不来")
	}
}

// ---------------- frpcReadLogs ----------------

// 分支：逐行读取 → 去 ANSI、Trim、跳过空行、脱敏后进环形缓冲并镜像到本服务日志。
func TestFrpcReadLogs_stripsRedactsAndSkipsBlanks(t *testing.T) {
	setupFrpcGlobals(t)
	long := strings.Repeat("长", 5000) // 超过 4096 初始缓冲，验证 sc.Buffer 扩容后仍能整行读入
	src := "2026-01-01T00:00:00Z [I] [service.go:360] login to server success\n" +
		"\x1b[32m绿色输出\x1b[0m 中文\n" +
		"   \t \n" +
		"raw token = topsecret 登录失败\n" +
		long + "\n"

	frpcReadLogs(strings.NewReader(src))

	snap := frpcSnapshot()
	if !snap.Connected { // 日志行应喂进 frpcAbsorbLine
		t.Fatal("login 行应置 Connected")
	}
	if len(snap.RecentLog) != 4 {
		t.Fatalf("应收 4 行（空行跳过）, got %d: %q", len(snap.RecentLog), snap.RecentLog)
	}
	if snap.RecentLog[1] != "绿色输出 中文" {
		t.Fatalf("ANSI 未剥离: %q", snap.RecentLog[1])
	}
	if snap.RecentLog[2] != "raw token = *** 登录失败" {
		t.Fatalf("token 未脱敏: %q", snap.RecentLog[2])
	}
	if snap.RecentLog[3] != long {
		t.Fatal("超长行应整行保留")
	}
}

// 分支：管道读失败（sc.Err() 非空）→ 记录一行错误日志后正常返回。
func TestFrpcReadLogs_pipeReadError(t *testing.T) {
	setupFrpcGlobals(t)
	buf := captureLogs(t)

	frpcReadLogs(frpcErrReader{})

	if !strings.Contains(buf.String(), "frpc log pipe read error") {
		t.Fatalf("管道读错误应记入日志, got %q", buf.String())
	}
}

// ---------------- frpcAbsorbLine ----------------

// 分支：普通日志行 → 只进环形缓冲，不改任何状态字段
// （批次 3 起基线是 off / 未启用，所以这里比对的是「基线原样保留」，不是「等于空串」）。
func TestFrpcAbsorbLine_plainLineOnlyBuffers(t *testing.T) {
	setupFrpcGlobals(t)
	before := frpcSnapshot() // 基线：phase=off / note=未启用 / 三个数组空
	if before.Phase != "off" || before.Note != "未启用" {
		t.Fatalf("复位基线不对: %+v", before)
	}
	frpcAbsorbLine("[I] 普通一行")
	snap := frpcSnapshot()
	if len(snap.RecentLog) != 1 || snap.RecentLog[0] != "[I] 普通一行" {
		t.Fatalf("RecentLog = %q", snap.RecentLog)
	}
	if snap.Connected || snap.LastError != "" || snap.Phase != before.Phase || snap.Note != before.Note ||
		snap.Running || snap.PID != 0 || snap.RunID != "" {
		t.Fatalf("普通行不该改状态: %+v（基线 %+v）", snap, before)
	}
}

// 分支：环形缓冲超过 frpcLogKeep 行 → 丢弃最旧，保留最近 60 行。
func TestFrpcAbsorbLine_ringTrimKeepsLatest(t *testing.T) {
	setupFrpcGlobals(t)
	old := make([]string, 0, frpcLogKeep)
	for i := 0; i < frpcLogKeep; i++ {
		old = append(old, "旧行")
	}
	setFrpcFields(frpcStatus{RecentLog: old}, nil, nil, time.Time{}, nil)

	frpcAbsorbLine("新行")
	snap := frpcSnapshot()
	if len(snap.RecentLog) != frpcLogKeep {
		t.Fatalf("应保留 %d 行, got %d", frpcLogKeep, len(snap.RecentLog))
	}
	if snap.RecentLog[len(snap.RecentLog)-1] != "新行" {
		t.Fatal("最新行应在末尾")
	}
	if strings.Count(strings.Join(snap.RecentLog, "\n"), "旧行") != frpcLogKeep-1 {
		t.Fatal("应恰好挤掉最旧一行")
	}
}

// 分支：login to server success（带 run id）→ Connected / connected / 已连上 frps / RunID。
func TestFrpcAbsorbLine_loginSuccessWithRunID(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Phase: "connecting"}, nil, nil, time.Time{}, nil)

	frpcAbsorbLine("[I] [service.go:360] login to server success get run id [run-42] server address: x")
	snap := frpcSnapshot()
	if !snap.Connected || snap.Phase != "connected" || snap.Note != "已连上 frps" {
		t.Fatalf("login 行状态不对: %+v", snap)
	}
	if snap.RunID != "run-42" {
		t.Fatalf("RunID = %q", snap.RunID)
	}
}

// 分支：login 成功但没有 run id（正则不命中）→ 仍置 Connected，RunID 留空。
func TestFrpcAbsorbLine_loginWithoutRunID(t *testing.T) {
	setupFrpcGlobals(t)
	frpcAbsorbLine("[I] login to server success")
	snap := frpcSnapshot()
	if !snap.Connected || snap.RunID != "" {
		t.Fatalf("无 run id 时 Connected 应置位且 RunID 留空: %+v", snap)
	}
}

// 分支：start proxy success → ReadyProxies 追加；重复同名不追加；正则不命中（无方括号）不动。
func TestFrpcAbsorbLine_proxySuccess(t *testing.T) {
	setupFrpcGlobals(t)
	frpcAbsorbLine("[I] [proxy_manager.go:266] [web] start proxy success")
	frpcAbsorbLine("[I] [proxy_manager.go:266] [web] start proxy success") // 重复
	frpcAbsorbLine("start proxy success 没有方括号")                            // 正则不命中
	snap := frpcSnapshot()
	if len(snap.ReadyProxies) != 1 || snap.ReadyProxies[0] != "web" {
		t.Fatalf("ReadyProxies = %q", snap.ReadyProxies)
	}
}

// 分支：proxy added → 按空格拆名字入 Proxies；重复名不重复入；无方括号不动。
func TestFrpcAbsorbLine_proxyAdded(t *testing.T) {
	setupFrpcGlobals(t)
	frpcAbsorbLine("[I] [service.go:578] proxy added: [web tcp ssh]")
	frpcAbsorbLine("[I] [service.go:578] proxy added: [web]") // 重复名
	frpcAbsorbLine("proxy added: 没有方括号")
	snap := frpcSnapshot()
	want := []string{"web", "tcp", "ssh"}
	if len(snap.Proxies) != 3 {
		t.Fatalf("Proxies = %q, want %q", snap.Proxies, want)
	}
	for i := range want {
		if snap.Proxies[i] != want[i] {
			t.Fatalf("Proxies = %q, want %q", snap.Proxies, want)
		}
	}
}

// 分支：错误行（未连接时）→ LastError 记录，Phase=connecting，Note 提示检查网络。
func TestFrpcAbsorbLine_errorWhileDisconnected(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Phase: "starting"}, nil, nil, time.Time{}, nil)

	frpcAbsorbLine("[E] [service.go:405] connect to server error: dial tcp 1.2.3.4:7000: connectex failed")
	snap := frpcSnapshot()
	if snap.LastError == "" || !strings.Contains(snap.LastError, "connect to server error") {
		t.Fatalf("LastError = %q", snap.LastError)
	}
	if snap.Phase != "connecting" || snap.Note != "连不上 frps：检查 serverAddr / 端口 / token / 防火墙" {
		t.Fatalf("未连接时错误行应改写 Phase/Note: %+v", snap)
	}
}

// 分支：错误行（已连接时）→ 只记 LastError，不动 Phase/Note。
func TestFrpcAbsorbLine_errorWhileConnected(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Connected: true, Phase: "connected", Note: "已连上 frps"}, nil, nil, time.Time{}, nil)

	frpcAbsorbLine("[E] login to the server failed: token mismatch")
	snap := frpcSnapshot()
	if !strings.Contains(snap.LastError, "login to the server failed") {
		t.Fatalf("LastError = %q", snap.LastError)
	}
	if snap.Phase != "connected" || snap.Note != "已连上 frps" {
		t.Fatalf("已连接时不该降级 Phase/Note: %+v", snap)
	}
}

// 分支：starting 且未连接时出现 try to connect to server → Phase=connecting / 正在连接 frps。
func TestFrpcAbsorbLine_tryConnectWhileStarting(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Phase: "starting"}, nil, nil, time.Time{}, nil)

	frpcAbsorbLine("[I] [service.go:353] try to connect to server...")
	snap := frpcSnapshot()
	if snap.Phase != "connecting" || snap.Note != "正在连接 frps" {
		t.Fatalf("try connect 应转 connecting: %+v", snap)
	}
}

// 分支：已连接时出现 try to connect to server → 不动（!Connected 短路）。
func TestFrpcAbsorbLine_tryConnectWhileConnected(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Connected: true, Phase: "connected", Note: "已连上 frps"}, nil, nil, time.Time{}, nil)

	frpcAbsorbLine("[I] try to connect to server...")
	snap := frpcSnapshot()
	if snap.Phase != "connected" || snap.Note != "已连上 frps" {
		t.Fatalf("已连接时不该回退状态: %+v", snap)
	}
}

// ---------------- frpcNoteExit ----------------

// 分支：err 为 nil 且未曾连接 → 记「frpc 进程已退出」，ExitErr 留空，Running/PID 清零。
func TestFrpcNoteExit_cleanExitNeverConnected(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Running: true, PID: 4242, Phase: "starting"}, nil, nil, time.Time{}, nil)

	frpcNoteExit(nil)
	snap := frpcSnapshot()
	if snap.Running || snap.PID != 0 || snap.Phase != "exited" || snap.Note != "frpc 进程已退出" {
		t.Fatalf("干净退出状态不对: %+v", snap)
	}
	if snap.ExitErr != "" {
		t.Fatalf("err=nil 时 ExitErr 应为空, got %q", snap.ExitErr)
	}
	if _, err := time.Parse(time.RFC3339, snap.ExitedAt); err != nil {
		t.Fatalf("ExitedAt 应为 RFC3339: %q (%v)", snap.ExitedAt, err)
	}
}

// 分支：err 非 nil 且曾经连接 → Note=「曾经连上过…」，ExitErr 记脱敏后的错误。
func TestFrpcNoteExit_errorAfterConnected(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Connected: true, Running: true}, nil, nil, time.Time{}, nil)

	frpcNoteExit(errors.New("exit reason token = s3cr3t"))
	snap := frpcSnapshot()
	if snap.Note != "曾经连上过，随后 frpc 进程退出" {
		t.Fatalf("Note = %q", snap.Note)
	}
	if snap.ExitErr != "exit reason token = ***" {
		t.Fatalf("ExitErr 应脱敏, got %q", snap.ExitErr)
	}
}

// ---------------- frpcVerifyStart ----------------

// 分支：时间窗到点时已连上 → 只打日志，状态不动。
func TestFrpcVerifyStart_connectedLogsOK(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Connected: true, Phase: "connected", RunID: "r1",
		ReadyProxies: []string{"web"}, RecentLog: []string{}}, nil, nil, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Stub(time.Sleep).Returns().Once() // 跳过 15s 时间窗

	frpcVerifyStart()
	if !strings.Contains(buf.String(), "frpc startup check: ok") {
		t.Fatalf("应打 ok 日志, got %q", buf.String())
	}
	if snap := frpcSnapshot(); snap.Note != "" || snap.Phase != "connected" {
		t.Fatalf("connected 分支不该改状态: %+v", snap)
	}
}

// 分支：时间窗到点进程还在跑但没连上 → Note 记「还没连上」提示。
func TestFrpcVerifyStart_runningButNotConnected(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Running: true, Phase: "starting", Note: "已拉起 frpc，等待连接服务器"}, nil, nil, time.Time{}, nil)

	m := gomocker.NewMocker(t)
	m.Stub(time.Sleep).Returns().Once()

	frpcVerifyStart()
	want := "进程在跑，但还没连上 frps（检查 serverAddr / 端口 / token / 防火墙）"
	if snap := frpcSnapshot(); snap.Note != want {
		t.Fatalf("Note = %q, want %q", snap.Note, want)
	}
}

// 分支：时间窗到点进程已经退出 → 只打失败日志，状态保持 exited。
func TestFrpcVerifyStart_alreadyExited(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{Running: false, Phase: "exited", Note: "frpc 进程已退出", ExitErr: "boom"}, nil, nil, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Stub(time.Sleep).Returns().Once()

	frpcVerifyStart()
	if !strings.Contains(buf.String(), "process already exited: boom") {
		t.Fatalf("应打 failed 日志, got %q", buf.String())
	}
	if snap := frpcSnapshot(); snap.Note != "frpc 进程已退出" {
		t.Fatalf("exited 分支不该改状态: %+v", snap)
	}
}

// ---------------- frpcAdminProbe ----------------

// frpcAdminKeysWant 是 admin 段在任何探测结果下都必须出现的键集合（批次 3 归一的 schema）。
// 以「可达」那一态的键为准，再补上 error / note 两个空串键：探测失败时它们装原因、
// 其余键装零值，前端因此永远不必按「某个键在不在」分支。
var frpcAdminKeysWant = []string{
	"url", "reachable", "httpStatus", "status", "reconnecting", "connections", "error", "note",
}

// needFrpcAdminSchema 断言 admin 段的键集合与值类型都符合那份统一 schema。
func needFrpcAdminSchema(t *testing.T, got map[string]any, what string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: admin 段不该为 nil（没配管理接口时 frpcAdminProbe 才返回 nil）", what)
	}
	if len(got) != len(frpcAdminKeysWant) {
		t.Fatalf("%s: admin 键数 = %d (%v), want 恰好 %v", what, len(got), apiKeys(got), frpcAdminKeysWant)
	}
	for _, k := range frpcAdminKeysWant {
		if _, ok := got[k]; !ok {
			t.Fatalf("%s: admin 缺键 %q（实际 %v）", what, k, apiKeys(got))
		}
	}
	if conns, ok := got["connections"].([]map[string]any); !ok || conns == nil {
		t.Fatalf("%s: connections 必须是非 nil 的 []map[string]any: %#v", what, got["connections"])
	}
	for _, k := range []string{"url", "status", "error", "note"} {
		if _, ok := got[k].(string); !ok {
			t.Fatalf("%s: %q 必须是字符串（缺值补空串）: %#v", what, k, got[k])
		}
	}
	for _, k := range []string{"reachable", "reconnecting"} {
		if _, ok := got[k].(bool); !ok {
			t.Fatalf("%s: %q 必须是 bool: %#v", what, k, got[k])
		}
	}
	if _, ok := got["httpStatus"].(int); !ok {
		t.Fatalf("%s: httpStatus 必须是 int（未知填 0）: %#v", what, got["httpStatus"])
	}
}

// 分支：没配置管理接口 → 直接返回 nil（这是 admin 字段整体缺席的唯一情形）。
func TestFrpcAdminProbe_nilWhenNotConfigured(t *testing.T) {
	setupFrpcGlobals(t)
	if got := frpcAdminProbe(); got != nil {
		t.Fatalf("未配置时应为 nil, got %+v", got)
	}
}

// 分支：URL 非法 → http.NewRequest 报错，out 带 error；其余键按统一 schema 补零值。
func TestFrpcAdminProbe_badURL(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{}, nil, nil, time.Time{}, &frpcAdminTarget{url: "http://[::1"})

	got := frpcAdminProbe()
	needFrpcAdminSchema(t, got, "非法 URL")
	if got["error"] == "" || got["reachable"] != false {
		t.Fatalf("非法 URL 应报 error, got %+v", got)
	}
	if got["url"] != "http://[::1" {
		t.Fatalf("url 字段应回填, got %v", got["url"])
	}
	if got["httpStatus"] != 0 || got["status"] != "" || len(got["connections"].([]map[string]any)) != 0 {
		t.Fatalf("探测没跑起来时其余键应是零值: %+v", got)
	}
}

// 分支：请求发不出去（Do 返回 error）→ out 带 error；同时覆盖 SetBasicAuth 分支。
func TestFrpcAdminProbe_doError(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{}, nil, nil, time.Time{},
		&frpcAdminTarget{url: "http://127.0.0.1:1/api/status", user: "u", password: "p"})

	m := gomocker.NewMocker(t)
	m.Stub((*http.Client).Do).Returns(nil, errors.New("dial 拒绝（模拟）")).Once()

	got := frpcAdminProbe()
	needFrpcAdminSchema(t, got, "Do 失败")
	if got["error"] != "dial 拒绝（模拟）" || got["reachable"] != false {
		t.Fatalf("Do 失败应报 error, got %+v", got)
	}
}

// 分支：响应体读取失败 → out 带 error（键集合不变）。
func TestFrpcAdminProbe_bodyReadError(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{}, nil, nil, time.Time{}, &frpcAdminTarget{url: "http://x/api/status"})

	m := gomocker.NewMocker(t)
	m.Stub((*http.Client).Do).Returns(&http.Response{StatusCode: 200, Body: frpcErrReader{}}, nil).Once()

	got := frpcAdminProbe()
	needFrpcAdminSchema(t, got, "读 body 失败")
	if got["error"] != "管道读取 boom" {
		t.Fatalf("读 body 失败应报 error, got %+v", got)
	}
}

// 分支：返回的不是预期 JSON → out 带「不是预期 JSON (HTTP 状态)」错误（键集合不变）。
func TestFrpcAdminProbe_badJSON(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{}, nil, nil, time.Time{}, &frpcAdminTarget{url: "http://x/api/status"})

	m := gomocker.NewMocker(t)
	m.Stub((*http.Client).Do).Returns(&http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader("<html>oops</html>")),
	}, nil).Once()

	got := frpcAdminProbe()
	needFrpcAdminSchema(t, got, "非 JSON 响应")
	if got["error"] != "frpc 管理接口返回的不是预期 JSON (HTTP 500)" {
		t.Fatalf("非 JSON 应报固定错误, got %+v", got)
	}
}

// 分支：正常 JSON → reachable/httpStatus/status/reconnecting/connections 齐全，lastErr 脱敏；
// note 键也在（可达且有内容时空串）。
func TestFrpcAdminProbe_okJSONWithConnections(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{}, nil, nil, time.Time{}, &frpcAdminTarget{url: "http://x/api/status"})

	m := gomocker.NewMocker(t)
	m.Stub((*http.Client).Do).Returns(&http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(
			`{"status":"online","reconnecting":true,"connections":[` +
				`{"name":"web","type":"tcp","lastErr":"dial token = s3cr3t","trafficCount":42}]}`)),
	}, nil).Once()

	got := frpcAdminProbe()
	needFrpcAdminSchema(t, got, "正常 JSON")
	if got["reachable"] != true || got["httpStatus"] != 200 {
		t.Fatalf("可达性不对: %+v", got)
	}
	if got["status"] != "online" || got["reconnecting"] != true {
		t.Fatalf("status/reconnecting 不对: %+v", got)
	}
	if got["error"] != "" {
		t.Fatalf("可达时 error 应为空串: %+v", got)
	}
	conns, _ := got["connections"].([]map[string]any)
	if len(conns) != 1 {
		t.Fatalf("connections = %+v", got["connections"])
	}
	if conns[0]["lastError"] != "dial token = ***" || conns[0]["trafficCount"] != int64(42) {
		t.Fatalf("connections 内容不对: %+v", conns[0])
	}
	if got["note"] != "" {
		t.Fatalf("有 status 时 note 应为空串（键仍在）: %+v", got)
	}
}

// 分支：接口可达但返回空对象（frpc 0.7x 的 /api/status）→ note 说明，reachable 按状态码算；
// 键集合与其它态一致（error 为空串）。
func TestFrpcAdminProbe_emptyObjectNote(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{}, nil, nil, time.Time{}, &frpcAdminTarget{url: "http://x/api/status"})

	m := gomocker.NewMocker(t)
	m.Stub((*http.Client).Do).Returns(&http.Response{
		StatusCode: http.StatusNoContent,
		Body:       io.NopCloser(strings.NewReader(`{}`)),
	}, nil).Once()

	got := frpcAdminProbe()
	needFrpcAdminSchema(t, got, "空对象响应")
	if got["reachable"] != false || got["httpStatus"] != 204 {
		t.Fatalf("204 时 reachable 应为 false: %+v", got)
	}
	if note, _ := got["note"].(string); note == "" {
		t.Fatalf("空对象应带说明 note: %+v", got)
	}
	if got["error"] != "" {
		t.Fatalf("空对象不是错误，error 应为空串: %+v", got)
	}
	if conns, _ := got["connections"].([]map[string]any); len(conns) != 0 {
		t.Fatalf("connections 应为空: %+v", conns)
	}
}

// ---------------- handleFrpcStatus ----------------

// decodeFrpcStatusResp 解析 /api/frp/status 的 JSON 响应。
func decodeFrpcStatusResp(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, body)
	}
	return out
}

// 分支：非 GET 方法 → 405，文案与其它只读接口一致（英文 "GET only"，批次 3 统一）。
func TestHandleFrpcStatus_methodNotAllowed(t *testing.T) {
	setupFrpcGlobals(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleFrpcStatus(rec, httptest.NewRequest(method, "/api/frp/status", nil))

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: 状态码 = %d, want 405", method, rec.Code)
		}
		body := decodeFrpcStatusResp(t, rec.Body.Bytes())
		if body["error"] != "GET only" {
			t.Fatalf("%s: error = %v, want GET only", method, body["error"])
		}
		if len(body) != 1 {
			t.Fatalf("%s: 405 响应应只有 error 一个字段: %v", method, body)
		}
	}
}

// 分支：没启动过（frpcStarted 零值）→ 不带 uptime；没配置管理接口 → 不带 admin；
// 状态就是 off / 未启用 的基线（批次 3：不再是枚举外的空 phase）。
func TestHandleFrpcStatus_neverStarted(t *testing.T) {
	setupFrpcGlobals(t)
	rec := httptest.NewRecorder()
	handleFrpcStatus(rec, httptest.NewRequest(http.MethodGet, "/api/frp/status", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	body := decodeFrpcStatusResp(t, rec.Body.Bytes())
	if body["ok"] != true {
		t.Fatalf("ok = %v", body["ok"])
	}
	frpcMap, _ := body["frpc"].(map[string]any)
	if frpcMap == nil || frpcMap["uptimeSeconds"] != float64(0) {
		t.Fatalf("未启动时 uptime 应为 0: %+v", frpcMap)
	}
	if frpcMap["phase"] != "off" || frpcMap["note"] != "未启用" {
		t.Fatalf("未启动的基线 = phase %v note %v, want off / 未启用", frpcMap["phase"], frpcMap["note"])
	}
	for _, k := range []string{"proxies", "readyProxies", "recentLog"} {
		if l, ok := frpcMap[k].([]any); !ok || len(l) != 0 {
			t.Fatalf("%s 必须序列化成空数组（不能是 null / 缺键）: %#v", k, frpcMap[k])
		}
	}
	if _, has := body["admin"]; has {
		t.Fatalf("未配置管理接口时不该带 admin: %+v", body)
	}
}

// 分支：运行中 → uptime 按 now-started 计算。
func TestHandleFrpcStatus_uptimeWhileRunning(t *testing.T) {
	setupFrpcGlobals(t)
	start := time.Now().Add(-60 * time.Second)
	setFrpcFields(frpcStatus{Running: true, Phase: "running"}, nil, nil, start, nil)

	rec := httptest.NewRecorder()
	handleFrpcStatus(rec, httptest.NewRequest(http.MethodGet, "/api/frp/status", nil))
	body := decodeFrpcStatusResp(t, rec.Body.Bytes())
	frpcMap, _ := body["frpc"].(map[string]any)
	up, _ := frpcMap["uptimeSeconds"].(float64)
	if up < 58 || up > 62 {
		t.Fatalf("uptime ≈60s, got %v", up)
	}
}

// 分支：已退出且 ExitedAt 可解析 → uptime 截到退出时刻。
func TestHandleFrpcStatus_uptimeUntilExitedAt(t *testing.T) {
	setupFrpcGlobals(t)
	start := time.Now().Add(-200 * time.Second)
	exited := start.Add(100 * time.Second).UTC().Format(time.RFC3339)
	setFrpcFields(frpcStatus{Running: false, ExitedAt: exited}, nil, nil, start, nil)

	rec := httptest.NewRecorder()
	handleFrpcStatus(rec, httptest.NewRequest(http.MethodGet, "/api/frp/status", nil))
	body := decodeFrpcStatusResp(t, rec.Body.Bytes())
	frpcMap, _ := body["frpc"].(map[string]any)
	up, _ := frpcMap["uptimeSeconds"].(float64)
	if up < 98 || up > 102 {
		t.Fatalf("uptime ≈100s, got %v", up)
	}
}

// 分支：已退出但 ExitedAt 解析失败 → uptime 退回按当前时刻算。
func TestHandleFrpcStatus_badExitedAtFallsBackToNow(t *testing.T) {
	setupFrpcGlobals(t)
	start := time.Now().Add(-30 * time.Second)
	setFrpcFields(frpcStatus{Running: false, ExitedAt: "不是时间"}, nil, nil, start, nil)

	rec := httptest.NewRecorder()
	handleFrpcStatus(rec, httptest.NewRequest(http.MethodGet, "/api/frp/status", nil))
	body := decodeFrpcStatusResp(t, rec.Body.Bytes())
	frpcMap, _ := body["frpc"].(map[string]any)
	up, _ := frpcMap["uptimeSeconds"].(float64)
	if up < 28 || up > 32 {
		t.Fatalf("uptime ≈30s, got %v", up)
	}
}

// 分支：配置了管理接口 → 响应附带 admin 探测结果，且键集合就是那份统一 schema。
func TestHandleFrpcStatus_includesAdminProbe(t *testing.T) {
	setupFrpcGlobals(t)
	setFrpcFields(frpcStatus{}, nil, nil, time.Time{}, &frpcAdminTarget{url: "http://x/api/status"})

	m := gomocker.NewMocker(t)
	m.Stub((*http.Client).Do).Returns(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"status":"online"}`)),
	}, nil).Once()

	rec := httptest.NewRecorder()
	handleFrpcStatus(rec, httptest.NewRequest(http.MethodGet, "/api/frp/status", nil))
	body := decodeFrpcStatusResp(t, rec.Body.Bytes())
	admin, _ := body["admin"].(map[string]any)
	if admin == nil || admin["reachable"] != true || admin["status"] != "online" {
		t.Fatalf("admin 探测结果不对: %+v", body["admin"])
	}
	// 从响应 JSON 看，键集合与其它态一致（值类型按 JSON 解码后的形态核对）。
	needKeys(t, admin, frpcAdminKeysWant...)
	if admin["error"] != "" || admin["note"] != "" || admin["httpStatus"] != float64(200) {
		t.Fatalf("可达时零值占位不对: %+v", admin)
	}
	if l, ok := admin["connections"].([]any); !ok || len(l) != 0 {
		t.Fatalf("connections 必须是空数组: %#v", admin["connections"])
	}
}

// ---------------- stopFrpc ----------------

// 分支：没有进程句柄（frpcCmd 为 nil / cmd.Process 为 nil）→ 直接返回并清空全局。
func TestStopFrpc_noProcessNoop(t *testing.T) {
	setupFrpcGlobals(t)

	stopFrpc(time.Second) // 全 nil：什么都不该发生

	doneCh := make(chan struct{})
	setFrpcFields(frpcStatus{Running: true}, &exec.Cmd{}, doneCh, time.Time{}, nil) // cmd 非空但 Process==nil
	stopFrpc(time.Second)
	frpcMu.Lock()
	cmd, done := frpcCmd, frpcDone
	frpcMu.Unlock()
	if cmd != nil || done != nil {
		t.Fatal("退出时全局句柄应被清空")
	}
	select {
	case <-doneCh:
		t.Fatal("不该关掉不属于本次 stop 的通道")
	default:
	}
}

// 分支：SIGTERM 送达且 done 很快关闭 → 走「terminated by SIGTERM」早返回，绝不 Kill。
func TestStopFrpc_sigTermConfirmsExit(t *testing.T) {
	setupFrpcGlobals(t)
	proc := &os.Process{Pid: 43210}
	doneCh := make(chan struct{})
	close(doneCh)
	setFrpcFields(frpcStatus{Running: true}, &exec.Cmd{Process: proc}, doneCh, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Mock((*os.Process).Signal).
		Expects(proc, gomocker.Matches(func(s os.Signal) bool { return s == syscall.SIGTERM })).
		Returns(nil).Once()
	m.Mock((*os.Process).Kill).NotCalled()

	stopFrpc(5 * time.Second)
	if !strings.Contains(buf.String(), "frpc terminated by SIGTERM (pid 43210)") {
		t.Fatalf("应记 SIGTERM 退出日志, got %q", buf.String())
	}
	frpcMu.Lock()
	cmd, done := frpcCmd, frpcDone
	frpcMu.Unlock()
	if cmd != nil || done != nil {
		t.Fatal("句柄应清空")
	}
}

// 分支：SIGTERM 送达但 2s 内没确认退出 → 升级 Kill 成功，done 关闭后记 terminated。
func TestStopFrpc_sigTermUnconfirmedThenKill(t *testing.T) {
	setupFrpcGlobals(t)
	proc := &os.Process{Pid: 43211}
	doneCh := make(chan struct{})
	setFrpcFields(frpcStatus{Running: true}, &exec.Cmd{Process: proc}, doneCh, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Mock((*os.Process).Signal).
		Expects(proc, gomocker.Matches(func(s os.Signal) bool { return s == syscall.SIGTERM })).
		Returns(nil).Once()
	m.Stub((*os.Process).Kill).Returns(nil).
		SideEffects(gomocker.GeneralSideEffect(0, func() { close(doneCh) })). // Kill 即退
		Once()

	start := time.Now()
	stopFrpc(5 * time.Second) // frpcClosed 的 2s 是真等待（SIGTERM 未确认）
	if waited := time.Since(start); waited < 1500*time.Millisecond {
		t.Fatalf("SIGTERM 未确认时应等满 2s, 实际只等了 %v", waited)
	}
	if !strings.Contains(buf.String(), "frpc terminated (pid 43211)") {
		t.Fatalf("应记 terminated 日志, got %q", buf.String())
	}
}

// 分支：SIGTERM 不可用（Windows 上 Signal 报错）+ 无 done + Kill 成功 → 记 terminated。
func TestStopFrpc_signalUnsupportedKillOKNoDone(t *testing.T) {
	setupFrpcGlobals(t)
	proc := &os.Process{Pid: 43212}
	setFrpcFields(frpcStatus{Running: true}, &exec.Cmd{Process: proc}, nil, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Mock((*os.Process).Signal).Expects(proc, gomocker.Anything()).
		Returns(errors.New("not supported (模拟)")).Once()
	m.Stub((*os.Process).Kill).Returns(nil).Once()

	stopFrpc(time.Second)
	if !strings.Contains(buf.String(), "frpc terminated (pid 43212)") {
		t.Fatalf("应记 terminated 日志, got %q", buf.String())
	}
}

// 分支：SIGTERM 不可用 + 无 done + Kill 也失败 → 记「stop frpc failed」。
func TestStopFrpc_killFailsNoDone(t *testing.T) {
	setupFrpcGlobals(t)
	proc := &os.Process{Pid: 43213}
	setFrpcFields(frpcStatus{Running: true}, &exec.Cmd{Process: proc}, nil, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Mock((*os.Process).Signal).Expects(proc, gomocker.Anything()).
		Returns(errors.New("not supported (模拟)")).Once()
	m.Stub((*os.Process).Kill).Returns(errors.New("拒绝访问（模拟）")).Once()

	stopFrpc(time.Second)
	if !strings.Contains(buf.String(), "stop frpc failed: 拒绝访问（模拟） (pid 43213)") {
		t.Fatalf("应记 stop failed 日志, got %q", buf.String())
	}
}

// 分支：Kill 报错但 done 已（即将）关闭 → 「它本来就已经在退出了」路径。
func TestStopFrpc_killErrorButAlreadyExiting(t *testing.T) {
	setupFrpcGlobals(t)
	proc := &os.Process{Pid: 43214}
	doneCh := make(chan struct{})
	setFrpcFields(frpcStatus{Running: true}, &exec.Cmd{Process: proc}, doneCh, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Mock((*os.Process).Signal).Expects(proc, gomocker.Anything()).
		Returns(errors.New("not supported (模拟)")).Once()
	m.Stub((*os.Process).Kill).Returns(errors.New("process already finished（模拟）")).
		SideEffects(gomocker.GeneralSideEffect(0, func() { close(doneCh) })).
		Once()

	stopFrpc(5 * time.Second)
	if !strings.Contains(buf.String(), "它本来就已经在退出了") {
		t.Fatalf("应记『本来就在退出』日志, got %q", buf.String())
	}
}

// 分支：SIGTERM+Kill 都发完仍未确认退出（done 一直不关）→ 等待超时兜底日志。
func TestStopFrpc_waitTimeout(t *testing.T) {
	setupFrpcGlobals(t)
	proc := &os.Process{Pid: 43215}
	doneCh := make(chan struct{}) // 永远不关：模拟僵死 frpc
	setFrpcFields(frpcStatus{Running: true}, &exec.Cmd{Process: proc}, doneCh, time.Time{}, nil)
	buf := captureLogs(t)

	m := gomocker.NewMocker(t)
	m.Mock((*os.Process).Signal).Expects(proc, gomocker.Anything()).
		Returns(errors.New("not supported (模拟)")).Once()
	m.Stub((*os.Process).Kill).Returns(nil).Once()

	stopFrpc(30 * time.Millisecond) // 短超时：不真等
	if !strings.Contains(buf.String(), "已发 SIGTERM+Kill 但未确认退出") {
		t.Fatalf("应记超时兜底日志, got %q", buf.String())
	}
}

// ---------------- frpcClosed ----------------

// 分支：done 为 nil → 直接 false（不等）。
func TestFrpcClosed_nilDoneFalse(t *testing.T) {
	if frpcClosed(nil, time.Hour) {
		t.Fatal("nil done 应为 false")
	}
}

// 分支：done 已关闭 → true。
func TestFrpcClosed_closedTrue(t *testing.T) {
	done := make(chan struct{})
	close(done)
	if !frpcClosed(done, time.Hour) {
		t.Fatal("已关闭的 done 应为 true")
	}
}

// 分支：done 未关闭 → 等满超时返回 false。
func TestFrpcClosed_timeoutFalse(t *testing.T) {
	start := time.Now()
	if frpcClosed(make(chan struct{}), 30*time.Millisecond) {
		t.Fatal("未关闭应为 false")
	}
	if time.Since(start) < 20*time.Millisecond {
		t.Fatal("应等满超时窗口")
	}
}

// 分支：顶层 unprotected = 「配了 frpc（Enabled）」且「登录没开」，与启动警告同口径。
// bad-config / no-frpc / exited 这些「配了但没连上」的相位同样算 true：
// 配置随时可能被修好并连上，界面上不该因为相位难看就放松警示。
func TestHandleFrpcStatus_unprotectedTracksTunnelAndLogin(t *testing.T) {
	cases := []struct {
		name     string
		st       frpcStatus
		loginOn  bool
		wantFlag bool
	}{
		{"connected + 无登录", frpcStatus{Enabled: true, Phase: "connected", Running: true, Connected: true}, false, true},
		{"connected + 有登录", frpcStatus{Enabled: true, Phase: "connected", Running: true, Connected: true}, true, false},
		{"bad-config + 无登录", frpcStatus{Enabled: true, Phase: "bad-config"}, false, true},
		{"no-frpc + 无登录", frpcStatus{Enabled: true, Phase: "no-frpc"}, false, true},
		{"exited + 无登录", frpcStatus{Enabled: true, Phase: "exited"}, false, true},
		{"off（没配隧道）+ 无登录", frpcInitialStatus(), false, false},
		{"off（没配隧道）+ 有登录", frpcInitialStatus(), true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setupFrpcGlobals(t)
			withLogin(t, c.loginOn, "editor", "S3cr3tP@ss")
			st := c.st
			st.Proxies, st.ReadyProxies, st.RecentLog = []string{}, []string{}, []string{}
			setFrpcFields(st, nil, nil, time.Time{}, nil)

			rec := httptest.NewRecorder()
			handleFrpcStatus(rec, httptest.NewRequest(http.MethodGet, "/api/frp/status", nil))
			body := decodeFrpcStatusResp(t, rec.Body.Bytes())
			flag, ok := body["unprotected"].(bool)
			if !ok {
				t.Fatalf("unprotected 必须是布尔且恒在: %#v", body["unprotected"])
			}
			if flag != c.wantFlag {
				t.Errorf("unprotected = %v, want %v", flag, c.wantFlag)
			}
			if strings.Contains(rec.Body.String(), "S3cr3tP@ss") {
				t.Errorf("响应里出现了口令: %s", rec.Body.String())
			}
		})
	}
}

// ---------------- frpcPID ----------------
// 分支：frpcCmd 为 nil → 0；frpcCmd 非 nil → 回状态快照里的 pid。
// git 侧收尸点名避开这个 pid 全靠 frpcPID，它是「两个 wait 不打架」的唯一入口。
func TestFrpcPID_ReportsRunningChild(t *testing.T) {
	setupFrpcGlobals(t)
	if got := frpcPID(); got != 0 {
		t.Fatalf("没在跑时应回 0，实际 %d", got)
	}
	st := frpcInitialStatus()
	st.PID = 4321
	setFrpcFields(st, exec.Command("frpc-不会真的起"), nil, time.Time{}, nil)
	if got := frpcPID(); got != 4321 {
		t.Errorf("有 frpc 在跑时应回快照里的 pid 4321，实际 %d", got)
	}
}
