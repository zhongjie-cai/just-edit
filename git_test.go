package main

// git.go 纯逻辑部分单元测试：凭据助手子命令判定、一次性 helper 的执行
// （stdin/stdout/stderr 换成临时文件，绝不真起进程）、自身可执行文件路径缓存、
// 内存凭据视图（脱敏）、git 输出脱敏/截断、gitFailure 分类表（表驱动 + 「脱敏先于分类」回归）、
// respondGitFailure 的状态码/类别/脱敏，远端名与分支名合法性检查。
// 运行（必须带 -gcflags=all=-l，否则 gomocker 打桩不生效）：
//
//	go test -gcflags=all=-l -coverprofile=coverage_git.out github.com/zhongjie-cai/just-edit

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// ---------------- 全局状态隔离辅助 ----------------

// withGitRepo 临时改全局 isGitRepo，测完还原（本包测试全部串行）。
func withGitRepo(t *testing.T, v bool) {
	t.Helper()
	old := isGitRepo
	isGitRepo = v
	t.Cleanup(func() { isGitRepo = old })
}

// withCredStore 临时替换全局 gitCredStore（带锁读写），测完还原。
func withCredStore(t *testing.T, c *gitCred) {
	t.Helper()
	credMu.Lock()
	old := gitCredStore
	gitCredStore = c
	credMu.Unlock()
	t.Cleanup(func() {
		credMu.Lock()
		gitCredStore = old
		credMu.Unlock()
	})
}

// withIdent 临时替换全局提交身份 gitIdentStore（带锁读写），测完还原。
func withIdent(t *testing.T, id *gitIdentity) {
	t.Helper()
	identMu.Lock()
	old := gitIdentStore
	gitIdentStore = id
	identMu.Unlock()
	t.Cleanup(func() {
		identMu.Lock()
		gitIdentStore = old
		identMu.Unlock()
	})
}

// resetHelperOnce 复位 selfHelperPath 的 sync.Once 缓存。
// 只赋零值、从不拷贝旧值，避免复制 sync.Mutex。
func resetHelperOnce(t *testing.T) {
	t.Helper()
	helperOnce = sync.Once{}
	helperPath = ""
	helperErr = nil
	t.Cleanup(func() {
		helperOnce = sync.Once{}
		helperPath = ""
		helperErr = nil
	})
}

// ---------------- stdin/stdout/stderr 换向辅助 ----------------

// swapStdin 用临时文件替换 os.Stdin（内容即 git 喂给 helper 的键值行）。
func swapStdin(t *testing.T, content string) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "stdin.txt")
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatalf("写入 stdin 临时文件失败: %v", err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatalf("打开 stdin 临时文件失败: %v", err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() {
		os.Stdin = old
		_ = f.Close()
	})
}

// captureStd 把 pp 指向的标准流（os.Stdout / os.Stderr）换成临时文件，
// 返回的 finish 会先还原再读出捕获到的内容。
func captureStd(t *testing.T, name string, pp **os.File) func() string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), name+".txt"))
	if err != nil {
		t.Fatalf("创建 %s 捕获文件失败: %v", name, err)
	}
	old := *pp
	*pp = f
	var (
		captured string
		done     bool
	)
	finish := func() string {
		if !done {
			*pp = old
			_ = f.Close()
			done = true
			b, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatalf("读取 %s 捕获文件失败: %v", name, err)
			}
			captured = string(b)
		}
		return captured
	}
	t.Cleanup(func() { finish() })
	return finish
}

func captureStdout(t *testing.T) func() string { return captureStd(t, "stdout", &os.Stdout) }
func captureStderr(t *testing.T) func() string { return captureStd(t, "stderr", &os.Stderr) }

// ---------------- isCredentialHelperCall ----------------

func TestIsCredentialHelperCall_TooFewArgs(t *testing.T) {
	// 分支：len(argv) < 2 → false
	for _, argv := range [][]string{nil, {}, {"just-edit"}} {
		if isCredentialHelperCall(argv) {
			t.Fatalf("参数不足时应为 false: %v", argv)
		}
	}
}

func TestIsCredentialHelperCall_RecognizedSubcommands(t *testing.T) {
	// 分支：argv[1] 恰为 get / store / erase → true
	for _, sub := range []string{"get", "store", "erase"} {
		if !isCredentialHelperCall([]string{"just-edit", sub}) {
			t.Fatalf("子命令 %q 应识别为凭据助手调用", sub)
		}
	}
}

func TestIsCredentialHelperCall_OtherArgsRejected(t *testing.T) {
	// 分支：其它参数（含大小写不符、普通启动参数）→ 走 switch 默认与末尾 return false
	for _, argv := range [][]string{
		{"just-edit", "serve"},
		{"just-edit", "-root", "."},
		{"just-edit", "Get"}, // 大小写敏感
		{"just-edit", ""},
	} {
		if isCredentialHelperCall(argv) {
			t.Fatalf("不应识别为凭据助手调用: %v", argv)
		}
	}
}

// ---------------- runCredentialHelper ----------------

func TestRunCredentialHelper_GetPrintsCreds(t *testing.T) {
	// 分支：argv 只有程序名（mode 默认 get）；stdin 含空行 / 纯空白行 / 无 = 的行（跳过）；
	// host 环境变量为空 → 不做 host 校验，直接吐凭据。
	t.Setenv(helperEnvUser, "alice")
	t.Setenv(helperEnvPass, "s3cr3t")
	t.Setenv(helperEnvHost, "")
	swapStdin(t, "protocol=https\n\n  \nnot-a-keyvalue-line\nhost=github.com\n")
	stdout := captureStdout(t)

	if code := runCredentialHelper([]string{"just-edit"}); code != 0 {
		t.Fatalf("退出码 = %d, want 0", code)
	}
	if got, want := stdout(), "username=alice\npassword=s3cr3t\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunCredentialHelper_ScanErrorReturnsOne(t *testing.T) {
	// 分支：sc.Err() != nil（行超过 Scanner 的 64 KiB 上限）→ 报错到 stderr 并返回 1，
	// 绝不能把凭据发给可能不完整解析的 host。
	t.Setenv(helperEnvUser, "alice")
	t.Setenv(helperEnvPass, "s3cr3t")
	t.Setenv(helperEnvHost, "")
	swapStdin(t, "protocol=https\n"+strings.Repeat("a", 70000)+"\nhost=github.com\n")
	stdout := captureStdout(t)
	stderr := captureStderr(t)

	if code := runCredentialHelper([]string{"just-edit", "get"}); code != 1 {
		t.Fatalf("读取失败时退出码 = %d, want 1", code)
	}
	if got := stdout(); got != "" {
		t.Fatalf("读取失败时不应吐凭据, 得到 %q", got)
	}
	if got := stderr(); !strings.Contains(got, "读取 git 输入失败") {
		t.Fatalf("stderr 应包含读取失败说明, 得到 %q", got)
	}
}

func TestRunCredentialHelper_StoreEraseSilentlyZero(t *testing.T) {
	// 分支：mode != "get"（store / erase）→ 静默返回 0，不持久化也不输出。
	t.Setenv(helperEnvUser, "alice")
	t.Setenv(helperEnvPass, "s3cr3t")
	for _, mode := range []string{"store", "erase"} {
		t.Run(mode, func(t *testing.T) {
			swapStdin(t, "protocol=https\nhost=github.com\nusername=alice\npassword=whatever\n")
			stdout := captureStdout(t)
			if code := runCredentialHelper([]string{"just-edit", mode}); code != 0 {
				t.Fatalf("退出码 = %d, want 0", code)
			}
			if got := stdout(); got != "" {
				t.Fatalf("store/erase 不应有任何输出, 得到 %q", got)
			}
		})
	}
}

func TestRunCredentialHelper_GetMissingEnvCredsSilent(t *testing.T) {
	// 分支：user == ""（短路）与 pass == ""（两侧都覆盖）→ 返回 0、不输出。
	cases := []struct {
		name string
		user string
		pass string
	}{
		{"缺密码", "alice", ""},
		{"缺用户名", "", "s3cr3t"},
		{"两者都缺", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(helperEnvUser, c.user)
			t.Setenv(helperEnvPass, c.pass)
			t.Setenv(helperEnvHost, "")
			swapStdin(t, "protocol=https\nhost=github.com\n")
			stdout := captureStdout(t)
			if code := runCredentialHelper([]string{"just-edit", "get"}); code != 0 {
				t.Fatalf("退出码 = %d, want 0", code)
			}
			if got := stdout(); got != "" {
				t.Fatalf("无凭据时不应有输出, 得到 %q", got)
			}
		})
	}
}

func TestRunCredentialHelper_GetHostMismatchSilent(t *testing.T) {
	// 分支：限定了 host 且 git 送来的 host 非空但不匹配 → 不吐凭据（令牌不外流）。
	t.Setenv(helperEnvUser, "alice")
	t.Setenv(helperEnvPass, "s3cr3t")
	t.Setenv(helperEnvHost, "github.com")
	swapStdin(t, "protocol=https\nhost=gitlab.com\n")
	stdout := captureStdout(t)
	if code := runCredentialHelper([]string{"just-edit", "get"}); code != 0 {
		t.Fatalf("退出码 = %d, want 0", code)
	}
	if got := stdout(); got != "" {
		t.Fatalf("host 不匹配时不应吐凭据, 得到 %q", got)
	}
}

func TestRunCredentialHelper_GetHostMatchCaseInsensitivePrints(t *testing.T) {
	// 分支：host 匹配但大小写不同（EqualFold）→ 照常吐凭据。
	t.Setenv(helperEnvUser, "alice")
	t.Setenv(helperEnvPass, "s3cr3t")
	t.Setenv(helperEnvHost, "GitHub.com")
	swapStdin(t, "protocol=https\nhost=github.com\n")
	stdout := captureStdout(t)
	if code := runCredentialHelper([]string{"just-edit", "get"}); code != 0 {
		t.Fatalf("退出码 = %d, want 0", code)
	}
	if got, want := stdout(), "username=alice\npassword=s3cr3t\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRunCredentialHelper_GetHostEmptyFieldStillPrints(t *testing.T) {
	// 分支：限定了 host，但 git 送来的字段里没有 host（got == ""）→ 放行吐凭据。
	t.Setenv(helperEnvUser, "alice")
	t.Setenv(helperEnvPass, "s3cr3t")
	t.Setenv(helperEnvHost, "github.com")
	swapStdin(t, "protocol=https\npath=me/repo.git\n")
	stdout := captureStdout(t)
	if code := runCredentialHelper([]string{"just-edit", "get"}); code != 0 {
		t.Fatalf("退出码 = %d, want 0", code)
	}
	if got, want := stdout(), "username=alice\npassword=s3cr3t\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

// ---------------- selfHelperPath ----------------

func TestSelfHelperPath_ExecutableError(t *testing.T) {
	// 分支：os.Executable 报错 → helperErr 记下错误；sync.Once 缓存，第二次调用不再打桩。
	resetHelperOnce(t)
	m := gomocker.NewMocker(t)
	m.Mock(os.Executable).Expects().Returns("", errors.New("boom")).Once()

	p, err := selfHelperPath()
	if err == nil || err.Error() != "boom" {
		t.Fatalf("应返回 os.Executable 的错误, got %v", err)
	}
	if p != "" {
		t.Fatalf("出错时路径应为空, got %q", p)
	}
	// 再来一次：Once 已执行完，结果原样复用（os.Executable 的 Mock 只允许 1 次）。
	p2, err2 := selfHelperPath()
	if p2 != p || (err2 == nil || err2.Error() != "boom") {
		t.Fatalf("缓存结果不一致: p2=%q err2=%v", p2, err2)
	}
}

func TestSelfHelperPath_EmptyExecutableError(t *testing.T) {
	// 分支：os.Executable 返回空串（无错误）→ 自造 "cannot locate own executable"。
	resetHelperOnce(t)
	m := gomocker.NewMocker(t)
	m.Mock(os.Executable).Expects().Returns("", nil).Once()

	p, err := selfHelperPath()
	if err == nil || err.Error() != "cannot locate own executable" {
		t.Fatalf("空可执行文件路径应报错, got %v", err)
	}
	if p != "" {
		t.Fatalf("出错时路径应为空, got %q", p)
	}
}

func TestSelfHelperPath_SuccessConvertsToSlash(t *testing.T) {
	// 分支：正常返回 → filepath.ToSlash 转正斜杠（git -c credential.helper= 需要）。
	// 反斜杠→正斜杠只在 Windows 上真正发生（Linux/macOS 的 Separator 就是 '/'，ToSlash 是恒等），
	// 所以桩返回值与期望都按平台给，断言强度两边一致。
	resetHelperOnce(t)
	in, want := selfHelperPathFixture()
	m := gomocker.NewMocker(t)
	m.Mock(os.Executable).Expects().Returns(in, nil).Once()

	p, err := selfHelperPath()
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if p != want {
		t.Fatalf("helperPath = %q, want %q", p, want)
	}
	if helperPath != p {
		t.Fatalf("全局 helperPath = %q, 应已缓存 %q", helperPath, p)
	}
}

// selfHelperPathFixture 给出（os.Executable 的桩返回值, 期望缓存值）。
func selfHelperPathFixture() (in, want string) {
	if runtime.GOOS == "windows" {
		return `C:\Users\me\just-edit.exe`, `C:/Users/me/just-edit.exe`
	}
	return `/home/me/just-edit`, `/home/me/just-edit`
}

// ---------------- credPublic ----------------

func TestCredPublic_NilStoreReportsNotConfigured(t *testing.T) {
	// 分支：gitCredStore == nil → configured=false，但仍然带上提交身份那三个字段
	// （身份与凭据是两回事：公开仓库不用凭据，commit 也一样需要身份）。
	withCredStore(t, nil)
	withIdent(t, nil)
	withGitRepo(t, false)
	got := credPublic()
	if got["configured"] != false || got["isRepo"] != false || len(got) != 6 {
		t.Fatalf("无凭据时视图不对: %#v", got)
	}
	if got["identitySet"] != false || got["name"] != "" || got["email"] != "" || got["nameSource"] != "" {
		t.Errorf("没有提交身份时应显式给空: %#v", got)
	}
	for _, k := range []string{"password", "token", "secret"} {
		if _, ok := got[k]; ok {
			t.Errorf("视图里不该出现 %q", k)
		}
	}
	withGitRepo(t, true)
	if got := credPublic(); got["configured"] != false || got["isRepo"] != true {
		t.Fatalf("isRepo 应跟随全局: %#v", got)
	}
}

func TestCredPublic_MemoryCredHidesPassword(t *testing.T) {
	// 分支：有凭据、FromEnv=false → source=memory；任何字段都不得含密码。
	withCredStore(t, &gitCred{
		Username: "alice",
		Password: "s3cr3t",
		Host:     "github.com",
		SetAt:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	})
	withGitRepo(t, true)
	got := credPublic()
	if got["configured"] != true || got["isRepo"] != true {
		t.Fatalf("configured/isRepo 不对: %#v", got)
	}
	if got["username"] != "alice" || got["host"] != "github.com" || got["source"] != "memory" {
		t.Fatalf("username/host/source 不对: %#v", got)
	}
	if got["set_at"] != "2026-01-02T03:04:05Z" {
		t.Fatalf("set_at = %v, want RFC3339 格式", got["set_at"])
	}
	if _, ok := got["password"]; ok {
		t.Fatalf("视图里绝不能出现 password 字段: %#v", got)
	}
	for k, v := range got {
		if s, ok := v.(string); ok && strings.Contains(s, "s3cr3t") {
			t.Fatalf("字段 %q 泄漏了密码: %q", k, s)
		}
	}
}

func TestCredPublic_EnvSourcedShowsEnv(t *testing.T) {
	// 分支：FromEnv=true → source=env。
	withCredStore(t, &gitCred{Username: "bot", Password: "tok", FromEnv: true})
	got := credPublic()
	if got["source"] != "env" || got["configured"] != true {
		t.Fatalf("source 应为 env: %#v", got)
	}
}

// ---------------- redactCred ----------------

func TestRedactCred_Variants(t *testing.T) {
	// 分支：含 ://user:token@ 的 URL 被脱敏（scheme 大小写不敏感）；不含的不受影响。
	cases := []struct {
		in   string
		want string
	}{
		{"https://user:token@github.com/a.git", "https://***@github.com/a.git"},
		{"git push https://u@h/x 完成", "git push https://***@h/x 完成"},
		{"HTTPS://Admin:P@ss.example.com/x", "HTTPS://***@ss.example.com/x"},
		{"git@ssh.example.com:b/repo.git", "git@ssh.example.com:b/repo.git"},
		{"", ""},
	}
	for _, c := range cases {
		if got := redactCred(c.in); got != c.want {
			t.Fatalf("redactCred(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ---------------- capGitOut ----------------

func TestCapGitOut_ShortTrimmed(t *testing.T) {
	// 分支：len(s) <= max → 只脱敏 + TrimSpace 后原样返回。
	if got := capGitOut("  M main.go\n  \t"); got != "M main.go" {
		t.Fatalf("capGitOut = %q", got)
	}
}

func TestCapGitOut_LongKeepsTailWithMarker(t *testing.T) {
	// 分支：len(s) > max → 前段丢弃、保留最后 6000 字节，并加截断标记。
	const max = 6000
	s := strings.Repeat("x", 5000) + " " + strings.Repeat("y", 2000) // 7001 字节
	got := capGitOut(s)
	if !strings.HasPrefix(got, "…(前段输出已截断)…\n") {
		t.Fatalf("缺少截断标记: %q", got[:40])
	}
	if len(got) != len("…(前段输出已截断)…\n")+max {
		t.Fatalf("截断后长度 = %d, want 标记+%d", len(got), max)
	}
	if !strings.HasSuffix(got, strings.Repeat("y", 2000)) {
		t.Fatalf("应保留结尾内容")
	}
}

func TestCapGitOut_RedactsBeforeTruncate(t *testing.T) {
	// 分支：脱敏发生在截断之前——藏在长输出尾部的令牌也必须被抹掉。
	s := strings.Repeat("z", 6500) + " https://user:tok@host/x"
	got := capGitOut(s)
	if strings.Contains(got, "tok@host") {
		t.Fatalf("截断后仍残留凭据: %q", got[len(got)-60:])
	}
	if !strings.Contains(got, "://***@") {
		t.Fatalf("应包含脱敏结果: %q", got[len(got)-60:])
	}
}

// ---------------- gitFailure ----------------

// 分类器表驱动单测：每一类都用真 git 实际会打印的 stderr 文案作样本
// （样本取自 git 2.4x 中英文输出，不自己编造分类）。
// wantCategory 为空串表示期望 unknown + 500（保留现状）。
func TestGitFailure_Table(t *testing.T) {
	cases := []struct {
		name     string
		stderr   string
		stdout   string
		wantCode int
		wantCat  string
	}{
		// ---- auth → 401 ----
		{"auth-authentication failed",
			"remote: Support for password authentication was removed.\nfatal: Authentication failed for 'https://github.com/zhongjie/edit.git/'",
			"", http.StatusUnauthorized, "auth"},
		{"auth-invalid credentials",
			"remote: error: invalid credentials\nfatal: Authentication failed",
			"", http.StatusUnauthorized, "auth"},
		{"auth-could not read Username（同时带 terminal prompts disabled）",
			"fatal: could not read Username for 'https://github.com': terminal prompts disabled",
			"", http.StatusUnauthorized, "auth"},
		{"auth-permission denied publickey",
			"git@github.com: Permission denied (publickey).\nfatal: Could not read from remote repository.",
			"", http.StatusUnauthorized, "auth"},
		{"auth-terminal prompts disabled",
			"fatal: terminal prompts disabled",
			"", http.StatusUnauthorized, "auth"},
		{"auth-authentication required（代理 407）",
			"error: The requested URL returned error: 407 Proxy Authentication Required while accessing https://example.com/x.git/info/refs",
			"", http.StatusUnauthorized, "auth"},
		// ---- network → 502 ----
		{"network-could not resolve host",
			"fatal: unable to access 'https://github.com/zhongjie/edit.git/': Could not resolve host: github.com",
			"", http.StatusBadGateway, "network"},
		{"network-failed to connect",
			"fatal: unable to access 'https://github.com/': Failed to connect to github.com port 443 after 132873 ms: Couldn't connect to server",
			"", http.StatusBadGateway, "network"},
		{"network-connection refused",
			"ssh: connect to host github.com port 22: Connection refused\nfatal: Could not read from remote repository.",
			"", http.StatusBadGateway, "network"},
		{"network-timed out",
			"fatal: unable to access 'https://github.com/': Operation timed out after 30002 milliseconds with 0 out of -1 bytes received",
			"", http.StatusBadGateway, "network"},
		{"network-unable to access",
			"fatal: unable to access 'https://gitee.com/x/y.git/': OpenSSL SSL_read: SSL_ERROR_SYSCALL, errno 10054",
			"", http.StatusBadGateway, "network"},
		{"network-remote end hung up unexpectedly",
			"fatal: the remote end hung up unexpectedly",
			"", http.StatusBadGateway, "network"},
		{"network-RPC failed",
			"error: RPC failed; curl 56 OpenSSL SSL_read: SSL_ERROR_SYSCALL, errno 10054\nfatal: the remote end hung up unexpectedly",
			"", http.StatusBadGateway, "network"},
		// ---- ref-missing → 404 ----
		{"ref-missing-pathspec did not match（git checkout 不存在的分支）",
			"error: pathspec 'nope' did not match any file(s) known to git",
			"", http.StatusNotFound, "ref-missing"},
		{"ref-missing-not a valid object name",
			"fatal: Not a valid object name: 'main'.",
			"", http.StatusNotFound, "ref-missing"},
		{"ref-missing-unknown revision",
			"fatal: ambiguous argument 'nope': unknown revision or path not in the working tree.\nUse '--' to separate paths from revisions, like this:\n'git <command> [<revision>...] -- [<file>...]",
			"", http.StatusNotFound, "ref-missing"},
		{"ref-missing-remote ref does not exist（删除不存在的远端分支）",
			"remote: error: unable to delete 'nope': remote ref does not exist\nerror: failed to push some refs to 'origin'",
			"", http.StatusNotFound, "ref-missing"},
		{"ref-missing-did not match any files（git add 不存在的文件，git 不说 “known to git”）",
			"fatal: pathspec 'ghost.md' did not match any files",
			"", http.StatusNotFound, "ref-missing"},
		// ---- conflict → 409 ----
		{"conflict-branch already exists",
			"fatal: A branch named 'dev' already exists.",
			"", http.StatusConflict, "conflict"},
		{"conflict-non-fast-forward（hint 里的 were rejected 现在也直接命中）",
			"To github.com:zhongjie/edit.git\n ! [rejected]        main -> main (non-fast-forward)\nerror: failed to push some refs to 'github.com:zhongjie/edit.git'\nhint: Updates were rejected because the tip of your current branch is behind",
			"", http.StatusConflict, "conflict"},
		{"conflict-only were rejected（没有 non-fast-forward 字样时也要归 conflict）",
			"error: failed to push some refs to 'https://github.com/zhongjie/edit.git'\nhint: Updates were rejected because the remote contains work that you do not have locally",
			"", http.StatusConflict, "conflict"},
		{"conflict-pull 合并冲突（CONFLICT (content) / Automatic merge failed）",
			"Auto-merging 章节/第一章.md\nCONFLICT (content): Merge conflict in 章节/第一章.md\nAutomatic merge failed; fix conflicts and then commit the result.",
			"", http.StatusConflict, "conflict"},
		{"conflict-was rejected（服务端钩子的字面文案）",
			"remote: error: push was rejected by pre-receive hook: 只允许快进合并\nerror: failed to push some refs to 'origin'",
			"", http.StatusConflict, "conflict"},
		{"conflict-cannot lock ref",
			"fatal: cannot lock ref 'refs/heads/main': is at 1a2b3c4 but expected 5d6e7f8",
			"", http.StatusConflict, "conflict"},
		{"conflict-local changes would be overwritten",
			"error: Your local changes to the following files would be overwritten by checkout:\n\t章节/第一章.md\nPlease commit your changes or stash them before you switch branches.",
			"", http.StatusConflict, "conflict"},
		{"conflict-untracked working tree file would be overwritten",
			"error: The following untracked working tree files would be overwritten by merge:\n\ta.md\nPlease move or remove them before you merge.",
			"", http.StatusConflict, "conflict"},
		// ---- usage → 400 ----
		{"usage-nothing to commit",
			"On branch main\nnothing to commit, working tree clean",
			"", http.StatusBadRequest, "usage"},
		{"usage-nothing added to commit",
			"On branch main\nUntracked files:\n\tnew.md\n\nnothing added to commit but untracked files present (use \"git add\" to track)",
			"", http.StatusBadRequest, "usage"},
		{"usage-usage:",
			"usage: git branch [<options>] [-r | -a] [--merged | --no-merged]\n   or: git branch [<options>] [-l] [-f] <branch-name> [<start-point>]",
			"", http.StatusBadRequest, "usage"},
		{"usage-not a git repository",
			"fatal: not a git repository (or any of the parent directories): .git",
			"", http.StatusBadRequest, "usage"},
		{"usage-does not appear to be a git repository",
			"fatal: 'https://github.com/zhongjie/nope' does not appear to be a git repository\nfatal: Could not read from remote repository.",
			"", http.StatusBadRequest, "usage"},
		{"usage-no such remote",
			"error: No such remote 'upstream'",
			"", http.StatusBadRequest, "usage"},
		{"usage-unknown command",
			"Error: unknown command 'foo'",
			"", http.StatusBadRequest, "usage"},
		// ---- unknown → 500（保留现状）----
		{"unknown-认不出的输出",
			"fatal: unable to write index", "", http.StatusInternalServerError, "unknown"},
		{"unknown-空输出", "", "", http.StatusInternalServerError, "unknown"},
		{"unknown-分支未合并（表里没有这条线索，故意不扩展）",
			"error: The branch 'dev' is not fully merged.\nIf you are sure you want to delete it, run 'git branch -D dev'.",
			"", http.StatusInternalServerError, "unknown"},
		// ---- 匹配口径 ----
		{"大小写不敏感（全大写）", "FATAL: NOT A GIT REPOSITORY", "", http.StatusBadRequest, "usage"},
		{"大小写混排（GitHub 文案原样）",
			"fatal: AUTHENTICATION failed for 'https://github.com/x/y.git/'", "", http.StatusUnauthorized, "auth"},
		{"stderr 优先于 stdout",
			"error: Your local changes would be overwritten by merge", "fatal: Authentication failed for https://x/",
			http.StatusConflict, "conflict"},
		{"stderr 认不出时才看 stdout",
			"hint: 没有可用线索", "nothing to commit, working tree clean", http.StatusBadRequest, "usage"},
		{"同一份文本里 auth 优先于 network（按表的声明顺序）",
			"fatal: unable to access 'https://x/': The requested URL returned error: 401 ... Authentication failed",
			"", http.StatusUnauthorized, "auth"},
		{"同一份文本里 network 优先于 ref-missing",
			"fatal: the remote end hung up unexpectedly; ref refs/heads/main does not exist",
			"", http.StatusBadGateway, "network"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, cat := gitFailure(c.stderr, c.stdout)
			if code != c.wantCode || cat != c.wantCat {
				t.Fatalf("gitFailure = (%d, %q), want (%d, %q)", code, cat, c.wantCode, c.wantCat)
			}
		})
	}
}

// 回归：脱敏必须先于分类。未脱敏的原文里，令牌本身就长得像分类关键字（"usage:"），
// 直接分类就会被它带偏；先过 capGitOut 之后那条线索必须一起消失，落到 unknown。
// 这也是「绝不用未脱敏文本做判定」的唯一可证伪形式：判定与写入响应看到的是同一份文本。
func TestGitFailure_RequiresRedactedTextBeforeClassify(t *testing.T) {
	raw := "remote: error while pushing https://u:usage:@example.com/x.git"
	// 先钉住样本本身有效：不脱敏就会被 usage: 误判成 400。
	if code, cat := gitFailure(raw, ""); code != http.StatusBadRequest || cat != "usage" {
		t.Fatalf("样本失效：未脱敏原文应命中 usage, got (%d, %q)", code, cat)
	}
	safeErr, safeOut := capGitOut(raw), capGitOut("")
	if strings.Contains(safeErr, "usage:") || !strings.Contains(safeErr, "https://***@") {
		t.Fatalf("capGitOut 没把凭据段整段抹掉: %q", safeErr)
	}
	if code, cat := gitFailure(safeErr, safeOut); code != http.StatusInternalServerError || cat != "unknown" {
		t.Fatalf("脱敏后应落到 unknown, got (%d, %q)", code, cat)
	}
}

// 分类表的形状也是契约：类别名、状态码、以及「表里没有 unknown」（unknown 是兜底 return）。
func TestGitFailureSpecs_Shape(t *testing.T) {
	wantByCategory := map[string]int{
		"auth":        http.StatusUnauthorized,
		"network":     http.StatusBadGateway,
		"ref-missing": http.StatusNotFound,
		"conflict":    http.StatusConflict,
		"identity":    http.StatusBadRequest, // 缺提交身份（容器里最常见）
		"usage":       http.StatusBadRequest,
	}
	if len(gitFailureSpecs) != len(wantByCategory) {
		t.Fatalf("分类表条目数 = %d, want %d", len(gitFailureSpecs), len(wantByCategory))
	}
	for _, spec := range gitFailureSpecs {
		want, ok := wantByCategory[spec.category]
		if !ok {
			t.Fatalf("分类表出现契约外的类别 %q", spec.category)
		}
		if spec.status != want {
			t.Errorf("类别 %q 的状态码 = %d, want %d", spec.category, spec.status, want)
		}
		if len(spec.patterns) == 0 {
			t.Errorf("类别 %q 没有 pattern", spec.category)
		}
		for _, p := range spec.patterns {
			if p != strings.ToLower(p) {
				t.Errorf("类别 %q 的 pattern %q 不是小写：匹配靠 ToLower，写成大写就永远命中不了", spec.category, p)
			}
		}
	}
}

// ---------------- respondGitFailure / respondGitResult 的状态码语义 ----------------

// respondGitFailure：状态码与 category 来自分类表；正文 = 脱敏 + 截断后的 stderr；
// prefix 只加在最前面（handler 自己的说明），且绝不含凭据原文。
func TestRespondGitFailure_StatusCategoryAndRedaction(t *testing.T) {
	cases := []struct {
		name     string
		stderr   string
		prefix   string
		wantCode int
		wantCat  string
	}{
		{"认证失败", "fatal: Authentication failed for 'https://github.com/x/y.git/'", "", http.StatusUnauthorized, "auth"},
		{"网络不可达", "fatal: could not resolve host: github.com", "", http.StatusBadGateway, "network"},
		{"引用不存在", "error: pathspec 'nope' did not match any file(s) known to git", "", http.StatusNotFound, "ref-missing"},
		{"冲突", "fatal: A branch named 'dev' already exists.", "", http.StatusConflict, "conflict"},
		{"用法", "nothing to commit, working tree clean", "", http.StatusBadRequest, "usage"},
		{"认不出保留 500", "fatal: unable to write index", "", http.StatusInternalServerError, "unknown"},
		{"带前缀", "error: Your local changes would be overwritten by checkout", "分支已创建，但切换失败: ", http.StatusConflict, "conflict"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			respondGitFailure(rec, c.stderr, "", c.prefix)
			if rec.Code != c.wantCode {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.wantCode, rec.Body.String())
			}
			v := decodeJSONMap(t, rec)
			if len(v) != 2 {
				t.Fatalf("错误响应字段应只有 error / category: %#v", v)
			}
			if v["category"] != c.wantCat {
				t.Fatalf("category = %v, want %q", v["category"], c.wantCat)
			}
			msg, _ := v["error"].(string)
			if !strings.HasPrefix(msg, c.prefix) || !strings.Contains(msg, strings.TrimSpace(c.stderr)) {
				t.Fatalf("error 正文不对: %q", msg)
			}
		})
	}
}

// 回归：走 respondGitFailure 的接口也不能把 stderr 里的令牌带出去（脱敏先于分类与写入）。
func TestRespondGitFailure_NeverLeaksTokenFromStderr(t *testing.T) {
	rec := httptest.NewRecorder()
	respondGitFailure(rec,
		"fatal: Authentication failed for 'https://caizh:ghp_LEAKEDTOKEN@github.com/zhongjie/edit.git/'", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "ghp_LEAKEDTOKEN") {
		t.Fatalf("响应体泄漏令牌: %s", truncate(body, 300))
	}
	if v := decodeJSONMap(t, rec); v["category"] != "auth" || !strings.Contains(v["error"].(string), "https://***@") {
		t.Fatalf("响应不对: %#v", v)
	}
}

// stderr 空得没法给用户看时正文退回 stdout：git 有几条结论写在 stdout
// （commit 在干净工作区上的 "nothing to commit, working tree clean" 就是），
// 分类同样看得到它。旧实现给的是空文案，这里只是补上，不减少任何字段。
func TestRespondGitFailure_FallsBackToStdoutWhenStderrEmpty(t *testing.T) {
	rec := httptest.NewRecorder()
	respondGitFailure(rec, "", "On branch main\nnothing to commit, working tree clean", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["category"] != "usage" {
		t.Fatalf("category = %v, want usage", v["category"])
	}
	if v["error"] != "On branch main\nnothing to commit, working tree clean" {
		t.Fatalf("error = %q, want 退回 stdout 的文案", v["error"])
	}
}

// ---------------- safeRemoteName ----------------

func TestSafeRemoteName_Table(t *testing.T) {
	// 分支：空/超长/短横开头/含 ../非法字符/合法字符集逐项判定。
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"普通名", "origin", true},
		{"下划线短横点数字", "up_x-1.2", true},
		{"两侧空白被裁剪", "  origin  ", true},
		{"恰好100字符", strings.Repeat("a", 100), true},
		{"超过100字符", strings.Repeat("a", 101), false},
		{"空串", "", false},
		{"只有空白", "   ", false},
		{"以短横开头", "-p", false},
		{"含连续点", "or..igin", false},
		{"含斜杠", "a/b", false},
		{"含空格", "or igin", false},
		{"含非ASCII", "远程", false},
	}
	for _, c := range cases {
		if got := safeRemoteName(c.in); got != c.want {
			t.Fatalf("%s: safeRemoteName(%q) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}

// ---------------- safeBranchName ----------------

func TestSafeBranchName_Table(t *testing.T) {
	// 分支：空/超长/短横开头/含 ../含空格/非 ASCII 控制字符；放行 CJK 与 _-/. 与字母数字。
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"普通分支名", "feature/x_1.2-rc", true},
		{"中文放行", "中文分支", true},
		{"两侧空白被裁剪", " dev ", true},
		{"恰好200字符", strings.Repeat("a", 200), true},
		{"超过200字符", strings.Repeat("a", 201), false},
		{"空串", "", false},
		{"以短横开头", "-x", false},
		{"含连续点", "a..b", false},
		{"含空格", "a b", false},
		{"含制表符", "a\tb", false},
		{"含换行符", "a\nb", false},
	}
	for _, c := range cases {
		if got := safeBranchName(c.in); got != c.want {
			t.Fatalf("%s: safeBranchName(%q) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}

// ---------------- 提交身份（git commit 用的 user.name / user.email） ----------------

func TestSafeIdentName(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"中文可以", "张三", true},
		{"名字里带空格是常态", "Caizh Zhang", true},
		{"以短横开头没事（值经 argv 直接给 git，不经 shell）", "-x", true},
		{"空", "", false},
		{"含换行", "a\nb", false},
		{"含制表", "a\tb", false},
		{"含回车", "a\rb", false},
		{"含尖括号（git 用它分隔 name 与 email）", "a<b>", false},
		{"含双引号", "a\"b", false},
		{"含单引号", "a'b", false},
		{"含反斜杠", `a\b`, false},
		{"超长（180 字节 > 128）", strings.Repeat("名", 60), false},
	}
	for _, c := range cases {
		if got := safeIdentName(c.in); got != c.want {
			t.Fatalf("%s: safeIdentName(%q) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}

func TestSafeIdentEmail(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"普通", "a@b.com", true},
		{"GitHub 的 noreply 形式", "caizh@users.noreply.github.com", true},
		{"内网域名", "编辑@git.local", true},
		{"空", "", false},
		{"没有 @", "abc", false},
		{"两个 @", "a@b@c", false},
		{"含空格", "a b@c.com", false},
		{"含尖括号", "a<b@c.com", false},
		{"含引号", `"a"@b.com`, false},
		{"含反斜杠", `a\b@c.com`, false},
		{"含换行", "a\n@b.com", false},
		{"超长（250 + 8 > 254）", strings.Repeat("x", 250) + "@a.com", false},
	}
	for _, c := range cases {
		if got := safeIdentEmail(c.in); got != c.want {
			t.Fatalf("%s: safeIdentEmail(%q) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}

// 测：identityArgs —— 没设身份时一个参数都不加；设了就用 -c 只作用于这一条命令（不落盘、不改配置）。
func TestIdentityArgs(t *testing.T) {
	withIdent(t, nil)
	if got := identityArgs(); got != nil {
		t.Errorf("没设身份时不该加任何参数: %v", got)
	}
	withIdent(t, &gitIdentity{Name: "张三", Email: "z@x.com"})
	want := []string{"-c", "user.name=张三", "-c", "user.email=z@x.com"}
	if got := identityArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("identityArgs = %v, want %v", got, want)
	}
}

// 测：setGitIdentity 两个都空 = 清除（回到「用仓库 / 全局配置」的原生行为）。
func TestSetGitIdentityClearsWhenBothEmpty(t *testing.T) {
	withIdent(t, nil)
	setGitIdentity("a", "a@b.com", false)
	if id := gitIdentStore; id == nil || id.Name != "a" || id.Email != "a@b.com" || id.FromEnv || id.SetAt.IsZero() {
		t.Fatalf("设置不对: %#v", id)
	}
	setGitIdentity("", "", true)
	if gitIdentStore != nil {
		t.Fatalf("两个都空应清除: %#v", gitIdentStore)
	}
}

// 测：环境变量预置提交身份（容器里没有 ~/.gitconfig 时的正路）。
// email 是唯一必需的：只给 email 就启用，name 留空到用时补（见 effectiveIdentityLocked）。
func TestLoadGitIdentityFromEnv(t *testing.T) {
	withIdent(t, nil)
	cases := []struct {
		name     string
		n, e     string
		wantSet  bool
		wantName string // 存进去的原始 name（空 = 留空待补）
	}{
		{"都没设", "", "", false, ""},
		{"只设 name（不能凭空造 email）", "张三", "", false, ""},
		{"只设 email（最常见：一个变量就够）", "", " z@x.com ", true, ""},
		{"name 含非法字符", "张<三>", "z@x.com", false, ""},
		{"email 非法", "张三", "not-an-email", false, ""},
		{"两个都给（前后空白 trim）", "  张三  ", " z@x.com ", true, "张三"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(envGitName, c.n)
			t.Setenv(envGitEmail, c.e)
			setGitIdentity("", "", false) // 每轮先清干净
			loadGitIdentityFromEnv()
			id := gitIdentStore
			if c.wantSet != (id != nil) {
				t.Fatalf("wantSet=%v, 实际 = %#v", c.wantSet, id)
			}
			if id == nil {
				return
			}
			if id.Name != c.wantName || id.Email != "z@x.com" || !id.FromEnv {
				t.Errorf("预置结果不对: %#v（wantName=%q）", id, c.wantName)
			}
		})
	}
}

// identityPartsForTest 按生产代码的锁顺序（credMu → identMu）读一次「真正会用的身份」。
func identityPartsForTest() (name, email, source string) {
	credMu.Lock()
	defer credMu.Unlock()
	identMu.Lock()
	defer identMu.Unlock()
	return effectiveIdentityLocked()
}

// 测：name 的回退顺序 —— 自己填的 > 登录账户名 > email 的 @ 前缀；email 永远不猜。
func TestEffectiveIdentityFallbacks(t *testing.T) {
	// 1) 没设身份：什么都没有
	withCredStore(t, nil)
	withIdent(t, nil)
	if n, e, src := identityPartsForTest(); e != "" || n != "" || src != "" {
		t.Errorf("没设身份时应全空: %q %q %q", n, e, src)
	}
	if got := identityArgs(); got != nil {
		t.Errorf("没设身份不该加参数: %v", got)
	}

	// 2) 自己填了 name → explicit
	withIdent(t, &gitIdentity{Name: "张三", Email: "z@x.com"})
	if n, e, src := identityPartsForTest(); n != "张三" || e != "z@x.com" || src != nameSourceExplicit {
		t.Errorf("填了 name 时: %q %q %q", n, e, src)
	}

	// 3) name 留空 + 有登录账户 → 用账户名
	withCredStore(t, &gitCred{Username: "caizh", Password: "tok", Host: "github.com"})
	withIdent(t, &gitIdentity{Email: "caizh@example.com"})
	if n, _, src := identityPartsForTest(); n != "caizh" || src != nameSourceAccount {
		t.Errorf("name 应回退到账户名: %q / %q", n, src)
	}
	if got := identityArgs(); !reflect.DeepEqual(got,
		[]string{"-c", "user.name=caizh", "-c", "user.email=caizh@example.com"}) {
		t.Errorf("identityArgs 没按回退结果拼: %v", got)
	}

	// 4) name 留空 + 没有账户（公开仓库）→ 用 email 前缀
	withCredStore(t, nil)
	withIdent(t, &gitIdentity{Email: "only-prefix@example.com"})
	if n, _, src := identityPartsForTest(); n != "only-prefix" || src != nameSourceEmail {
		t.Errorf("没有账户时 name 应回退到 email 前缀: %q / %q", n, src)
	}

	// 5) 有账户但账户名是空的（异常数据）→ 仍要能落到 email 前缀
	withCredStore(t, &gitCred{Username: "", Password: "tok"})
	withIdent(t, &gitIdentity{Email: "fallback@example.com"})
	if n, _, src := identityPartsForTest(); n != "fallback" || src != nameSourceEmail {
		t.Errorf("账户名为空时应落到 email 前缀: %q / %q", n, src)
	}

	// 6) 只有 name、没有 email（脏数据）→ 不构成长份身份，绝不加参数
	withCredStore(t, nil)
	withIdent(t, &gitIdentity{Name: "张三"})
	if n, e, src := identityPartsForTest(); n != "" || e != "" || src != "" {
		t.Errorf("没有 email 就不该凑身份: %q %q %q", n, e, src)
	}
	if got := identityArgs(); got != nil {
		t.Errorf("没有 email 不该加参数: %v", got)
	}

	// 7) email 没有可用的 @ 前缀（脏数据：@x.com / 不含 @）→ 同样不凑身份
	for _, bad := range []string{"@example.com", "没有 at 的地址"} {
		withIdent(t, &gitIdentity{Email: bad})
		if n, e, src := identityPartsForTest(); n != "" || e != "" || src != "" {
			t.Errorf("email=%q 时不该凑出身份: %q %q %q", bad, n, e, src)
		}
		if got := identityArgs(); got != nil {
			t.Errorf("email=%q 时不该加参数: %v", bad, got)
		}
	}
}

// ---------------- 提交的文件参数与凭据的形状校验 ----------------

// 测：commit 的 files 直达 `git add --`，要按 git 的语法挡掉选项与 pathspec magic。
// 我们从不拼 shell，所以这里防的不是注入，而是「参数被 git 解释成别的东西」。
func TestSafeGitPathspec_table(t *testing.T) {
	bad := []struct {
		in  string
		why string
	}{
		{"", "空路径"},
		{"-", "单独的减号"},
		{"-A", "会被当成 git add 的选项"},
		{"--all", "同上"},
		{":/etc/passwd", "pathspec magic：仓库绝对"},
		{":(glob)*.md", "pathspec magic：带属性的模式"},
		{"!:a.md", "pathspec magic：取反"},
		{"/abs.md", "根绝对路径"},
		{"a/../b.md", "含 .. 段"},
		{"..", "就是 .."},
		{"./a.md", "含 . 段"},
		{"a\nb.md", "含换行"},
		{"a\x00b.md", "含 NUL"},
		{strings.Repeat("x", 1025), "超长"},
	}
	for _, c := range bad {
		if why := safeGitPathspec(c.in); why == "" {
			t.Errorf("safeGitPathspec(%q) 放行了（%s）", c.in, c.why)
		}
	}
	ok := []string{
		"a.md", "第一章/稿.md", "sub/deep/x.markdown", "we;ird.md", `it's.md`, "a b.md",
		"a%20b.md", "dot.hidden.md", strings.Repeat("x", 1024),
	}
	for _, p := range ok {
		if why := safeGitPathspec(p); why != "" {
			t.Errorf("safeGitPathspec(%q) 误伤: %s", p, why)
		}
	}
}

// 测：凭据里不许带换行 / NUL —— git 的 credential 协议按行传值，带了就是一条记录被劈成两半。
func TestBadCredField_rejectsLineBreaks(t *testing.T) {
	if got := badCredField("octocat", "ghp_abc123", "github.com"); got != "" {
		t.Errorf("正常凭据被判不合法: %q", got)
	}
	for _, bad := range []string{"pass\nword", "pass\rword", "pass\x00word"} {
		if got := badCredField("octocat", bad, ""); !strings.Contains(got, "密码 / Token") {
			t.Errorf("password=%q 应被拦下并点明是哪一项，实际: %q", bad, got)
		}
	}
	if got := badCredField("use\nr", "p", ""); !strings.Contains(got, "用户名") {
		t.Errorf("username 带换行应被拦下: %q", got)
	}
	if got := badCredField("u", "p", "github.com\nx"); !strings.Contains(got, "host") {
		t.Errorf("host 带换行应被拦下: %q", got)
	}
}

// 测：JUST_EDIT_GIT_DISABLE_HOOKS 的开关口径（与其它布尔型环境变量一致：1/true/yes/on）。
func TestGitHooksDisabled_switch(t *testing.T) {
	for _, on := range []string{"1", "true", "TRUE", "yes", "on", " On "} {
		t.Setenv(envGitNoHooks, on)
		if !gitHooksDisabled() {
			t.Errorf("%s=%q 应当算开", envGitNoHooks, on)
		}
	}
	for _, off := range []string{"", "0", "false", "no", "off", "随便什么"} {
		t.Setenv(envGitNoHooks, off)
		if gitHooksDisabled() {
			t.Errorf("%s=%q 不该算开", envGitNoHooks, off)
		}
	}
}

// 测：禁用 hook 靠的是「指向一个不存在的目录」，为此不该在盘上真建目录。
func TestDisabledHooksPath_isNotCreated(t *testing.T) {
	p := disabledHooksPath()
	if !strings.HasPrefix(p, os.TempDir()) {
		t.Errorf("禁用 hook 的假路径应在临时目录下: %q", p)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("这个路径必须是「不存在」的（git 找不到 hook 就当没有），err = %v", err)
	}
}

// ---------------- /api/git/diff 的纯逻辑：?? 判定、未跟踪拼 diff、字节上限、响应形状 ----------------

// 测：未跟踪判定按行扫 porcelain。整段先 TrimSpace 会把首行 " M x" 的 X 列削掉（同一个文件
// 一会儿算已跟踪一会儿算未跟踪，就是这里最容易写错的地方）。
func TestGitStatusUntracked(t *testing.T) {
	for _, c := range []struct {
		out  string
		want bool
	}{
		{"", false},
		{" M ch01.md\n", false},
		{"M  ch01.md\nA  ch02.md\nD  ch03.md\n", false},
		{"R  old.md -> new.md\n", false},
		{"!! ignored.md\n", false},
		{"?? new.md\n", true},
		{"?? \"带空格 new.md\"\n", true}, // 带空格 / 非 ASCII 的路径 git 会加引号，前缀仍是 ??
		{" M ch01.md\r\n?? new.md\r\n", true},
		{"?? new.md", true},   // 末行没有换行
		{"?", false},          // 半行不算
		{"??ch01.md\n", true}, // 少见但确实是以 ?? 开头的行
	} {
		if got := gitStatusUntracked(c.out); got != c.want {
			t.Errorf("gitStatusUntracked(%q) = %v, want %v", c.out, got, c.want)
		}
	}
}

// 测：未跟踪文件拼出来的「全是新增」diff。
// 关键口径：N 按 \n 数，末尾没有换行的那半行**也算一行**并补 `\ No newline at end of file`
// （不替用户补换行，也不省掉这一行）；空文件没有任何行可加，只给两个文件头、不给 @@ 段。
func TestUntrackedDiff(t *testing.T) {
	for _, c := range []struct {
		name string
		rel  string
		data string
		want string
	}{
		{
			"多行含中文", "第一卷/ch01.md", "# 第一章\n正文一行\n",
			"--- /dev/null\n+++ b/第一卷/ch01.md\n@@ -0,0 +1,2 @@\n+# 第一章\n+正文一行\n",
		},
		{
			"末尾没有换行", "tail.md", "一行\n最后半行",
			"--- /dev/null\n+++ b/tail.md\n@@ -0,0 +1,2 @@\n+一行\n+最后半行\n\\ No newline at end of file\n",
		},
		{
			"只有一行且没有换行", "one.md", "就一行",
			"--- /dev/null\n+++ b/one.md\n@@ -0,0 +1,1 @@\n+就一行\n\\ No newline at end of file\n",
		},
		{"空文件", "empty.md", "", "--- /dev/null\n+++ b/empty.md\n"},
		{"只有一个换行", "nl.md", "\n", "--- /dev/null\n+++ b/nl.md\n@@ -0,0 +1,1 @@\n+\n"},
		{"末尾空行也算一行", "blank.md", "a\n\n", "--- /dev/null\n+++ b/blank.md\n@@ -0,0 +1,2 @@\n+a\n+\n"},
		{"CRLF 稿件", "crlf.md", "a\r\nb\r\n", "--- /dev/null\n+++ b/crlf.md\n@@ -0,0 +1,2 @@\n+a\r\n+b\r\n"},
		{"以换行结尾的单行", "one.md", "a\n", "--- /dev/null\n+++ b/one.md\n@@ -0,0 +1,1 @@\n+a\n"},
	} {
		if got := untrackedDiff(c.rel, c.data); got != c.want {
			t.Errorf("%s: untrackedDiff(%q, %q) =\n%q\nwant\n%q", c.name, c.rel, c.data, got, c.want)
		}
	}
}

// 测：capDiffBytes 保留头部，且绝不拦腰截断 UTF-8 字符（三字节汉字、四字节 emoji 都试）。
// 上限本身也是契约（前端与文档都按 200 KiB 写）。
func TestCapDiffBytes(t *testing.T) {
	if got, cut := capDiffBytes("短\n", 100); got != "短\n" || cut {
		t.Errorf("没到上限不该动: %q cut=%v", got, cut)
	}
	if got, cut := capDiffBytes("123456", 6); got != "123456" || cut {
		t.Errorf("正好等于上限不该算截断: %q cut=%v", got, cut)
	}
	if got, cut := capDiffBytes("1234567", 6); got != "123456" || !cut {
		t.Errorf("ASCII 边界: %q cut=%v", got, cut)
	}
	long := strings.Repeat("x", 5) + "长短" // 字节 5/6/7 是一个汉字
	if got, cut := capDiffBytes(long, 6); got != "xxxxx" || !cut {
		t.Errorf("边界切进三字节汉字中间要整个退掉: %q cut=%v", got, cut)
	}
	if got, cut := capDiffBytes(long, 8); got != "xxxxx长" || !cut {
		t.Errorf("边界落在汉字之前要留着: %q cut=%v", got, cut)
	}
	if got, cut := capDiffBytes("ab😀x", 3); got != "ab" || !cut {
		t.Errorf("边界切进四字节 emoji 要整个退掉: %q cut=%v", got, cut)
	}
	if maxGitDiffBytes != 200<<10 {
		t.Errorf("diff 上限 = %d, want 200 KiB（改它要同步 API.md 与前端）", maxGitDiffBytes)
	}
}

// 测：成功响应的九个字段恰好是契约（两条出口都走这里，不会各写歪一次）。
func TestGitDiffBody_contractFields(t *testing.T) {
	v := gitDiffBody("ch01.md", "INDEX", true, false, false, true, 205000, "D")
	needKeys(t, v, "ok", "file", "target", "staged", "untracked", "binary", "truncated", "bytes", "truncatedBytes", "diff")
	if v["ok"] != true || v["file"] != "ch01.md" || v["target"] != "INDEX" || v["staged"] != true ||
		v["untracked"] != false || v["binary"] != false || v["truncated"] != true ||
		v["bytes"] != 205000 || v["diff"] != "D" {
		t.Fatalf("字段不对: %#v", v)
	}
	// 截断时 truncatedBytes = 被丢掉的字节数；没截断时恒为 0（界面直接拿它写「另有 N 字节未显示」）。
	if v["truncatedBytes"] != 205000-len("D") {
		t.Errorf("truncatedBytes = %#v, want %d", v["truncatedBytes"], 205000-len("D"))
	}
	if plain := gitDiffBody("ch01.md", "HEAD", false, false, false, false, 18, "abc"); plain["truncatedBytes"] != 0 {
		t.Errorf("没截断时 truncatedBytes = %#v, want 0", plain["truncatedBytes"])
	}
	// target 的两个取值本身就是对外契约（前端标题按它写「与上一次提交比对 / 与暂存区比对」）。
	if gitDiffTargetHead != "HEAD" || gitDiffTargetIndex != "INDEX" {
		t.Errorf("target 取值漂了: %q / %q（改它要同步 API.md 与前端）", gitDiffTargetHead, gitDiffTargetIndex)
	}
}
