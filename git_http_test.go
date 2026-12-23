package main

// git.go 中 runGit / runGitAuth / respondGitResult / respondGitFailure 与全部 HTTP handler 的单元测试。
// 所有子进程调用（exec.LookPath、(*exec.Cmd).Run）与包内 runGit/runGitAuth 一律打桩，
// 绝不真的执行 git。handler 用 httptest 驱动。
// 例外只有两个，都在 %TEMP% 的临时目录里跑真 git（不联网、不 push/fetch 远端，用例结束由 t.TempDir 删掉）：
// TestHandleGitCheckout_RealGitMissingBranchIs404 钉「分类表照的是真 git 的文案」，
// TestHandleGitDiff_RealGitEndToEnd 钉「真 diff 文本 / 真 porcelain 口径 / 真脱敏与截断」。
// 运行：go test -gcflags=all=-l -coverprofile=coverage_git.out github.com/zhongjie-cai/just-edit

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zhongjie-cai/gomocker/v2"
)

// ---------------- handler 驱动辅助 ----------------

// gitCall 以给定方法/请求体调用 handler，返回响应记录器。
func gitCall(t *testing.T, h http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(method, "/api/git/x", strings.NewReader(body)))
	return rec
}

// decodeJSONMap 解析响应体为 map。
func decodeJSONMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	return v
}

// errOf 取出错误响应里的 error 字段。
func errOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	s, _ := decodeJSONMap(t, rec)["error"].(string)
	return s
}

// gitErrOf 取出 git 失败响应的 (error, category)，并钉住「错误体只有这两个字段」
// （只增不减：error 的形状没变，多的那一个就是 category）。
func gitErrOf(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	v := decodeJSONMap(t, rec)
	if len(v) != 2 {
		t.Fatalf("git 失败响应字段应恰好是 error / category: %#v", v)
	}
	msg, _ := v["error"].(string)
	cat, _ := v["category"].(string)
	if msg == "" || cat == "" {
		t.Fatalf("git 失败响应的 error / category 不该为空: %#v", v)
	}
	return msg, cat
}

// ---------------- runGit / runGitAuth ----------------

func TestRunGit_PassesThroughRunGitAuthUseAuthFalse(t *testing.T) {
	// 分支：runGit 恒以 useAuth=false 委托 runGitAuth，并把 (stdout, stderr, err) 原样透传。
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(false, "rev-parse", "HEAD").Returns("h-out", "h-err", nil).Once()
	m.Mock(runGitAuth).Expects(false).Returns("", "", errors.New("boom")).Once()

	out, eerr, err := runGit("rev-parse", "HEAD")
	if err != nil || out != "h-out" || eerr != "h-err" {
		t.Fatalf("透传不对: out=%q eerr=%q err=%v", out, eerr, err)
	}
	out, eerr, err = runGit()
	if err == nil || err.Error() != "boom" || out != "" || eerr != "" {
		t.Fatalf("空参数透传不对: out=%q eerr=%q err=%v", out, eerr, err)
	}
}

func TestRunGitAuth_NoAuth_BuildsCmdAndPropagatesRunError(t *testing.T) {
	// 分支：useAuth=false；不查凭据、不注助手；Run 报错；stderr 缓冲区内容原样返回。
	withRootDir(t, t.TempDir())
	m := gomocker.NewMocker(t)
	m.Stub(exec.LookPath).Returns("C:/fake/git.exe", nil).Once()

	var captured *exec.Cmd
	m.Stub((*exec.Cmd).Run).
		Returns(errors.New("exit status 1")).
		SideEffects(gomocker.ParamSideEffect[*exec.Cmd](0, 1, func(c *exec.Cmd) {
			captured = c
			if w, ok := c.Stderr.(*progressWriter); ok {
				_, _ = w.Write([]byte("fatal: boom")) // 模拟 git 写到 stderr 的内容
			}
		})).
		Once()

	out, eerr, err := runGitAuth(false, "status", "--porcelain")
	if err == nil || err.Error() != "exit status 1" {
		t.Fatalf("Run 的错误应原样返回, got %v", err)
	}
	if out != "" || eerr != "fatal: boom" {
		t.Fatalf("out=%q eerr=%q, want \"\" 与 \"fatal: boom\"", out, eerr)
	}
	if captured == nil {
		t.Fatal("未捕获到被执行 (*exec.Cmd)")
	}
	// 每条 git 命令都自带 safe.directory（容器里 NAS 卷属主与镜像用户不同 uid 时，git 会拒绝干活）。
	if want := []string{"git", "-c", "safe.directory=" + rootDir, "status", "--porcelain"}; !reflect.DeepEqual(captured.Args, want) {
		t.Fatalf("参数 = %v, want %v", captured.Args, want)
	}
	if captured.Path != "C:/fake/git.exe" {
		t.Fatalf("可执行路径 = %q, want LookPath 桩的返回值", captured.Path)
	}
	if captured.Dir != rootDir {
		t.Fatalf("cmd.Dir = %q, want rootDir %q", captured.Dir, rootDir)
	}
	if !containsStr(captured.Env, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("必须带 GIT_TERMINAL_PROMPT=0, env=%v", captured.Env)
	}
	for _, kv := range captured.Env {
		if strings.HasPrefix(kv, helperEnvUser+"=") || strings.HasPrefix(kv, helperEnvPass+"=") {
			t.Fatalf("useAuth=false 时不应注入凭据环境变量: %q", kv)
		}
	}
}

func TestRunGitAuth_UseAuthNoCred_NoHelperInjection(t *testing.T) {
	// 分支：useAuth=true 但内存无凭据（c==nil）→ 不查自身路径、参数保持原样。
	withRootDir(t, t.TempDir())
	withCredStore(t, nil)
	m := gomocker.NewMocker(t)
	m.Mock(selfHelperPath).NotCalled()
	m.Stub(exec.LookPath).Returns("C:/fake/git.exe", nil).Once()

	var captured *exec.Cmd
	m.Stub((*exec.Cmd).Run).
		Returns(nil).
		SideEffects(gomocker.ParamSideEffect[*exec.Cmd](0, 1, func(c *exec.Cmd) { captured = c })).
		Once()

	out, eerr, err := runGitAuth(true, "pull", "origin")
	if err != nil || out != "" || eerr != "" {
		t.Fatalf("Run 桩返回 nil 时应零输出零错误: out=%q eerr=%q err=%v", out, eerr, err)
	}
	// pull 会走网络 → 除 safe.directory 外还带低速看门狗（见 netSpeedArgs）。
	want := append([]string{"git", "-c", "safe.directory=" + rootDir}, netSpeedArgs()...)
	want = append(want, "pull", "origin")
	if !reflect.DeepEqual(captured.Args, want) {
		t.Fatalf("无凭据时只该带 safe.directory + 网络看门狗，不该有 credential.helper: %v", captured.Args)
	}
}

func TestRunGitAuth_UseAuthHelperPathError_KeepsPlainArgs(t *testing.T) {
	// 分支：有凭据但 selfHelperPath 失败（err != nil）→ 跳过注入，参数与环境不变。
	withRootDir(t, t.TempDir())
	withCredStore(t, &gitCred{Username: "alice", Password: "s3cr3t", Host: "github.com"})
	m := gomocker.NewMocker(t)
	m.Stub(selfHelperPath).Returns("", errors.New("no self exe")).Once()
	m.Stub(exec.LookPath).Returns("C:/fake/git.exe", nil).Once()

	var captured *exec.Cmd
	m.Stub((*exec.Cmd).Run).
		Returns(nil).
		SideEffects(gomocker.ParamSideEffect[*exec.Cmd](0, 1, func(c *exec.Cmd) { captured = c })).
		Once()

	if _, _, err := runGitAuth(true, "fetch"); err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if want := append(append([]string{"git", "-c", "safe.directory=" + rootDir}, netSpeedArgs()...), "fetch"); !reflect.DeepEqual(captured.Args, want) {
		t.Fatalf("selfHelperPath 失败时不该带 credential.helper，但 safe.directory 与网络看门狗仍要在: %v", captured.Args)
	}
	for _, kv := range captured.Env {
		if strings.HasPrefix(kv, helperEnvPass+"=") {
			t.Fatalf("selfHelperPath 失败时不应注入凭据: %q", kv)
		}
	}
}

func TestRunGitAuth_UseAuthInjectsHelperArgsAndEnv(t *testing.T) {
	// 分支：有凭据且 selfHelperPath 成功 → 前置两条 -c（先清空已有助手再设本程序），
	// 并通过子进程环境变量传用户名/密码/host。
	withRootDir(t, t.TempDir())
	withCredStore(t, &gitCred{Username: "alice", Password: "s3cr3t", Host: "github.com"})
	m := gomocker.NewMocker(t)
	m.Stub(selfHelperPath).Returns("C:/app/just-edit.exe", nil).Once()
	m.Stub(exec.LookPath).Returns("C:/fake/git.exe", nil).Once()

	var captured *exec.Cmd
	m.Stub((*exec.Cmd).Run).
		Returns(nil).
		SideEffects(gomocker.ParamSideEffect[*exec.Cmd](0, 1, func(c *exec.Cmd) { captured = c })).
		Once()

	if _, _, err := runGitAuth(true, "fetch", "origin"); err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	want := []string{
		"git",
		"-c", "safe.directory=" + rootDir,
		"-c", "credential.helper=",
		"-c", "credential.helper=C:/app/just-edit.exe",
	}
	want = append(want, netSpeedArgs()...) // fetch 会走网络 → 再加低速看门狗
	want = append(want, "fetch", "origin")
	if !reflect.DeepEqual(captured.Args, want) {
		t.Fatalf("参数 = %v, want %v", captured.Args, want)
	}
	for _, kv := range []string{
		helperEnvUser + "=alice",
		helperEnvPass + "=s3cr3t",
		helperEnvHost + "=github.com",
		"GIT_TERMINAL_PROMPT=0",
	} {
		if !containsStr(captured.Env, kv) {
			t.Fatalf("环境应包含 %q", kv)
		}
	}
}

// 测：JUST_EDIT_GIT_DISABLE_HOOKS 只影响**带凭据**的命令，加上的是「指向不存在目录」的
// core.hooksPath（实测：正常时 pre-commit 会跑；加上这条后 hook 不跑、命令照常成功）。
// 默认不开 —— 禁用 hook 会连带废掉 git-lfs 的 pre-push，那是真会坏事的。
func TestRunGitAuth_HooksDisabledSwitchOnlyWithCredentials(t *testing.T) {
	withRootDir(t, t.TempDir())
	wantArg := "core.hooksPath=" + disabledHooksPath()

	// captureArgs 起一次带打桩的 git，把真正的 argv 抓回来。
	captureArgs := func(useAuth bool, args ...string) []string {
		t.Helper()
		m := gomocker.NewMocker(t)
		if useAuth {
			m.Stub(selfHelperPath).Returns("C:/app/just-edit.exe", nil).Once()
		}
		m.Stub(exec.LookPath).Returns("C:/fake/git.exe", nil).Once()
		var captured *exec.Cmd
		m.Stub((*exec.Cmd).Run).
			Returns(nil).
			SideEffects(gomocker.ParamSideEffect[*exec.Cmd](0, 1, func(c *exec.Cmd) { captured = c })).
			Once()
		if _, _, err := runGitAuth(useAuth, args...); err != nil {
			t.Fatalf("不该报错: %v", err)
		}
		return captured.Args
	}
	hasHooksPath := func(argv []string) bool {
		for i := 1; i < len(argv); i++ {
			if argv[i] == wantArg && argv[i-1] == "-c" {
				return true
			}
		}
		return false
	}

	withCredStore(t, &gitCred{Username: "alice", Password: "s3cr3t", Host: "github.com"})
	t.Setenv(envGitNoHooks, "1")
	if !hasHooksPath(captureArgs(true, "push", "origin")) {
		t.Error("开关开着、带凭据时应禁用 hook")
	}

	t.Setenv(envGitNoHooks, "")
	if hasHooksPath(captureArgs(true, "push", "origin")) {
		t.Error("开关没开就不该动 hook（git-lfs 的 pre-push 还要跑）")
	}

	withCredStore(t, nil)
	t.Setenv(envGitNoHooks, "on")
	if hasHooksPath(captureArgs(false, "status", "--porcelain")) {
		t.Error("不带凭据的命令没有可防的泄露面，不该改变行为")
	}
}

// ---------------- respondGitResult / respondGitFailure ----------------

func TestRespondGitResult_ErrorBranchRedactsAndJoins(t *testing.T) {
	// 分支：err != nil → 正文 = capGitOut(stderr+"\n"+stdout)（凭据脱敏、两段都在），
	// 这段文案认不出分类 → 500 + category=unknown（500 这一档保留现状）。
	rec := httptest.NewRecorder()
	respondGitResult(rec, "x", "remote: at https://u:tok@github.com/a", errors.New("exit status 128"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	got, cat := gitErrOf(t, rec)
	if cat != "unknown" {
		t.Fatalf("category = %q, want unknown", cat)
	}
	if !strings.Contains(got, "https://***@github.com/a") || !strings.Contains(got, "x") {
		t.Fatalf("错误正文不对: %q", got)
	}
	if strings.Contains(got, "tok@") {
		t.Fatalf("错误正文残留凭据: %q", got)
	}
}

// 批次 3 的新语义：远端操作失败按 gitFailure 分类给状态码 + category，
// 且分类与正文都建立在脱敏之后的文本上（响应体里绝不出现令牌原文）。
func TestRespondGitResult_ErrorBranchClassifiesFailure(t *testing.T) {
	cases := []struct {
		name     string
		out      string
		eerr     string
		wantCode int
		wantCat  string
	}{
		{"认证失败", "", "remote: Support for password authentication was removed.\nfatal: Authentication failed for 'https://github.com/x/y.git/'", http.StatusUnauthorized, "auth"},
		{"网络不可达", "", "fatal: unable to access 'https://github.com/x/y.git/': Could not resolve host: github.com", http.StatusBadGateway, "network"},
		{"远端断流", "", "error: RPC failed; curl 18 transferred a broken 85e34230a\nfatal: the remote end hung up unexpectedly", http.StatusBadGateway, "network"},
		{"非快进", "", " ! [rejected]        main -> main (non-fast-forward)\nhint: Updates were rejected because the tip of your current branch is behind", http.StatusConflict, "conflict"},
		{"远端引用不存在", "", "remote: error: unable to delete 'nope': remote ref does not exist", http.StatusNotFound, "ref-missing"},
		{"远端不是仓库", "", "fatal: 'https://github.com/zhongjie/nope' does not appear to be a git repository", http.StatusBadRequest, "usage"},
		{"线索只在 stdout", "usage: git fetch [<options>] [<repository> [<refspec>…]", "hint: 见上", http.StatusBadRequest, "usage"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			respondGitResult(rec, c.out, c.eerr, errors.New("exit status 128"))
			if rec.Code != c.wantCode {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.wantCode, rec.Body.String())
			}
			if _, cat := gitErrOf(t, rec); cat != c.wantCat {
				t.Fatalf("category = %q, want %q", cat, c.wantCat)
			}
		})
	}
}

// 回归：真正带令牌的失败文案，走 respondGitResult 也必须先脱敏再分类再写响应。
func TestRespondGitResult_ErrorBranchNeverLeaksToken(t *testing.T) {
	rec := httptest.NewRecorder()
	respondGitResult(rec, "", "fatal: Authentication failed for 'https://caizh:ghp_LEAKEDTOKEN@github.com/zhongjie/edit.git/'",
		errors.New("exit status 128"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}
	msg, cat := gitErrOf(t, rec)
	if cat != "auth" || !strings.Contains(msg, "https://***@") {
		t.Fatalf("响应不对: %q / %q", msg, cat)
	}
	if strings.Contains(rec.Body.String(), "ghp_LEAKEDTOKEN") {
		t.Fatalf("响应体泄漏令牌: %s", truncate(rec.Body.String(), 300))
	}
}

func TestRespondGitResult_OkBranchTrims(t *testing.T) {
	// 分支：err == nil → 200 ok:true，output = capGitOut(out+"\n"+eerr)（成功形状一字未改）。
	rec := httptest.NewRecorder()
	respondGitResult(rec, "已拉取\n", "来自 origin", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	if v["ok"] != true || v["output"] != "已拉取\n\n来自 origin" {
		t.Fatalf("响应不对: %#v", v)
	}
	if _, has := v["category"]; has {
		t.Fatalf("成功响应不该带 category: %#v", v)
	}
}

// ---------------- handleGitStatus ----------------

// 分支：批次 3 给 /api/git/status 补上了 GET-only 守卫，且方法守卫排在 isGitRepo 之前
// （非仓库态误用方法同样是 405，不再漂到 400 / 不再按成功返回）。
func TestHandleGitStatus_MethodGuardWinsOverRepoGuard(t *testing.T) {
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	for _, repo := range []bool{false, true} {
		withGitRepo(t, repo)
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := gitCall(t, handleGitStatus, method, "")
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("repo=%v %s: 状态码 = %d, want 405 (%s)", repo, method, rec.Code, rec.Body.String())
			}
			if got := errOf(t, rec); got != "GET only" {
				t.Fatalf("repo=%v %s: 文案 = %q, want GET only", repo, method, got)
			}
		}
	}
}

func TestHandleGitStatus_NotRepo(t *testing.T) {
	// 分支：isGitRepo=false → 200 {"isRepo":false}。
	// 现在这里允许**一次**轻量重探（rev-parse --is-inside-work-tree，用来在用户外面补了
	// git init / 克隆之后自动恢复），但除它之外一次 git 都不许调；重探自身的分支在
	// main_test.go 的 TestReprobeGitRepo_* 里逐条钉。
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Stub(exec.LookPath).Returns("git", nil).Once()
	m.Mock(runGit).Expects("rev-parse", "--is-inside-work-tree").
		Returns("", "", errors.New("not a git repository")).Once()

	rec := gitCall(t, handleGitStatus, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	if v["isRepo"] != false || len(v) != 1 {
		t.Fatalf("非仓库响应应只有 isRepo=false: %#v", v)
	}
	if isGitRepo {
		t.Error("重探失败后不该翻成「是仓库」")
	}
}

func TestHandleGitStatus_RepoParsesChanges(t *testing.T) {
	// 分支：仓库模式下按行解析 porcelain —— 前导空格状态（" M a.md"）不能被削列、CRLF 行、
	// 短行跳过、XY 或路径为空跳过；分支名去空白。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("rev-parse", "--abbrev-ref", "HEAD").Returns("feature/x\n", "", nil).Once()
	// 首行就是 " M a.md"：早先生产代码把整段输出先 TrimSpace，这一行的 X 列会被削掉、
	// 后面全错位；现在按行切再逐行处理，必须原样解析成 status=M file=a.md。
	m.Mock(runGit).Expects("status", "--porcelain").
		Returns(" M a.md\n?? b.md\nxy\nRD c.md -> d.md\n M e.md\r\n      \nXY   \n", "", nil).Once()
	m.Mock(runGit).Expects("log", "-5", "--pretty=format:%h %s (%an, %ar)").
		Returns("abc123 init (me, 1 hour ago)", "", nil).Once()

	rec := gitCall(t, handleGitStatus, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	if v["isRepo"] != true || v["branch"] != "feature/x" {
		t.Fatalf("isRepo/branch 不对: %#v", v)
	}
	if v["recent"] != "abc123 init (me, 1 hour ago)" {
		t.Fatalf("recent 不对: %#v", v["recent"])
	}
	changes, _ := v["changes"].([]any)
	if len(changes) != 4 {
		t.Fatalf("changes 应 4 条（短行 / 空状态 / 空路径被跳过）: %#v", v["changes"])
	}
	want := []map[string]string{
		{"status": "M", "file": "a.md"},
		{"status": "??", "file": "b.md"},
		{"status": "RD", "file": "c.md -> d.md"},
		{"status": "M", "file": "e.md"}, // 带 \r 的行也要清干净
	}
	for i, w := range want {
		c, _ := changes[i].(map[string]any)
		if c["status"] != w["status"] || c["file"] != w["file"] {
			t.Fatalf("第 %d 条不对: got %#v, want %v", i+1, c, w)
		}
	}
}

func TestHandleGitStatus_EmptyStatusAndIgnoredErrors(t *testing.T) {
	// 分支：status 输出为空 → changes=[]；rev-parse/log 报错被忽略（错误分支同样要执行到）。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("rev-parse", "--abbrev-ref", "HEAD").
		Returns("", "fatal: ambiguous argument", errors.New("exit status 128")).Once()
	m.Mock(runGit).Expects("status", "--porcelain").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("log", "-5", "--pretty=format:%h %s (%an, %ar)").
		Returns("", "fatal: no commits", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitStatus, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	if v["isRepo"] != true || v["branch"] != "" || v["recent"] != "" {
		t.Fatalf("响应不对: %#v", v)
	}
	if changes, ok := v["changes"].([]any); !ok || len(changes) != 0 {
		t.Fatalf("空 status 应为空数组: %#v", v["changes"])
	}
}

// ---------------- handleGitBranches ----------------

func TestHandleGitBranches_NotRepo(t *testing.T) {
	// 分支：isGitRepo=false → 400。
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	rec := gitCall(t, handleGitBranches, http.MethodGet, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(errOf(t, rec), "不是 Git 仓库") {
		t.Fatalf("非仓库应 400: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandleGitBranches_FormatSuccessNoFallback(t *testing.T) {
	// 分支：--format 版 branch 成功 → 不走回退；空行被过滤。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "--format=%(refname:short)").
		Returns("main\ndev\n\n", "", nil).Once()
	rec := gitCall(t, handleGitBranches, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	if got, want := fmt.Sprint(v["branches"]), "[main dev]"; got != want {
		t.Fatalf("branches = %v, want %v", v["branches"], want)
	}
}

func TestHandleGitBranches_FallbackClassicParsing(t *testing.T) {
	// 分支：--format 版报错 → 回退旧式 branch；"* "/"＋ "前缀与缩进被清理。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "--format=%(refname:short)").
		Returns("", "error: unknown option `format=%(refname:short)'", errors.New("exit status 129")).Once()
	m.Mock(runGit).Expects("branch").Returns("  main\n* dev\n+ feat\n\n", "", nil).Once()

	rec := gitCall(t, handleGitBranches, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	if got, want := fmt.Sprint(v["branches"]), "[main dev feat]"; got != want {
		t.Fatalf("branches = %v, want %v", v["branches"], want)
	}
}

func TestHandleGitBranches_EmptyListBecomesEmptyArray(t *testing.T) {
	// 分支：没有任何分支行 → list==nil 被替换成 []。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "--format=%(refname:short)").Returns("", "", nil).Once()

	rec := gitCall(t, handleGitBranches, http.MethodGet, "")
	v := decodeJSONMap(t, rec)
	list, ok := v["branches"].([]any)
	if !ok || len(list) != 0 {
		t.Fatalf("应输出空数组: %#v", v["branches"])
	}
}

// ---------------- handleGitNewBranch ----------------

func TestHandleGitNewBranch_GuardBranches(t *testing.T) {
	// 分支：非 POST 405（方法守卫在最前，非仓库态也一样）/ 非仓库 400 / JSON 非法 400 /
	// 分支名非法 400 / 基点名非法 400；均不调 git。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{"name":"dev"}`, http.StatusMethodNotAllowed, "POST only"},
		{"非仓库但方法正确", false, http.MethodPost, `{"name":"dev"}`, http.StatusBadRequest, "不是 Git 仓库"},
		{"方法不符", true, http.MethodGet, `{"name":"dev"}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `{`, http.StatusBadRequest, ""},
		{"分支名不合法", true, http.MethodPost, `{"name":"bad name"}`, http.StatusBadRequest, "分支名不合法"},
		{"基点名不合法", true, http.MethodPost, `{"name":"dev","from":"a b"}`, http.StatusBadRequest, "基点分支名不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGit).NotCalled()
			rec := gitCall(t, handleGitNewBranch, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
		})
	}
}

func TestHandleGitNewBranch_BranchCmdError(t *testing.T) {
	// 分支：git branch 的基点不存在 → 按分类表 404 + category=ref-missing，
	// 正文为脱敏 + 截断后的 stderr（旧实现是一律 500）。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "dev", "main").
		Returns("", "  fatal: Not a valid object name: 'main'.  ", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitNewBranch, http.MethodPost, `{"name":"dev","from":"main"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404", rec.Code)
	}
	got, cat := gitErrOf(t, rec)
	if cat != "ref-missing" {
		t.Fatalf("category = %q, want ref-missing", cat)
	}
	if got != "fatal: Not a valid object name: 'main'." {
		t.Fatalf("错误正文 = %q", got)
	}
}

func TestHandleGitNewBranch_BranchExistsIsConflict(t *testing.T) {
	// 分支：同名分支已存在 → 409 + category=conflict。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "dev").
		Returns("", "fatal: A branch named 'dev' already exists.", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitNewBranch, http.MethodPost, `{"name":"dev"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	if _, cat := gitErrOf(t, rec); cat != "conflict" {
		t.Fatalf("category = %q, want conflict", cat)
	}
}

func TestHandleGitNewBranch_CheckoutError(t *testing.T) {
	// 分支：branch 成功但 checkout 失败（会被本地改动覆盖）→ 409 + conflict，
	// 正文保留 "分支已创建，但切换失败: " 前缀。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "dev").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "dev").
		Returns("", "error: Your local changes to the following files would be overwritten by checkout:\n\tch01.md", errors.New("exit status 1")).Once()

	rec := gitCall(t, handleGitNewBranch, http.MethodPost, `{"name":"dev","checkout":true}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "conflict" {
		t.Fatalf("category = %q, want conflict", cat)
	}
	if !strings.HasPrefix(got, "分支已创建，但切换失败: error: Your local changes") {
		t.Fatalf("错误正文不对: %q", got)
	}
}

func TestHandleGitNewBranch_SuccessFromNoCheckout(t *testing.T) {
	// 分支：带合法 from、不 checkout → 只执行一次 git branch（名字与基点都被 TrimSpace）。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "dev", "main").Returns("", "", nil).Once()

	rec := gitCall(t, handleGitNewBranch, http.MethodPost, `{"name":"  dev  ","from":" main ","checkout":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["ok"] != true || v["branch"] != "dev" {
		t.Fatalf("响应不对: %#v", v)
	}
}

func TestHandleGitNewBranch_SuccessCheckoutNoFrom(t *testing.T) {
	// 分支：无 from、checkout=true → git branch 后再接 git checkout。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "dev").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "dev").Returns("Switched to branch 'dev'", "", nil).Once()

	rec := gitCall(t, handleGitNewBranch, http.MethodPost, `{"name":"dev","checkout":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["ok"] != true || v["branch"] != "dev" {
		t.Fatalf("响应不对: %#v", v)
	}
}

// ---------------- handleGitCheckout ----------------

func TestHandleGitCheckout_GuardBranches(t *testing.T) {
	// 分支：非 POST（含非仓库态）405 / 非仓库 400 / JSON 非法 400 / 分支名非法。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{"name":"dev"}`, http.StatusMethodNotAllowed, "POST only"},
		{"非仓库但方法正确", false, http.MethodPost, `{"name":"dev"}`, http.StatusBadRequest, "不是 Git 仓库"},
		{"方法不符", true, http.MethodGet, `{"name":"dev"}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `[`, http.StatusBadRequest, ""},
		{"分支名不合法", true, http.MethodPost, `{"name":"-dev"}`, http.StatusBadRequest, "分支名不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGit).NotCalled()
			rec := gitCall(t, handleGitCheckout, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
		})
	}
}

// 分支：git checkout 失败按分类表给状态码（旧的「一律 500」已废除）。
func TestHandleGitCheckout_RunError(t *testing.T) {
	cases := []struct {
		name     string
		eerr     string
		wantCode int
		wantCat  string
	}{
		{"分支不存在（真 git 的 pathspec 文案）",
			"error: pathspec 'dev' did not match any file(s) known to git", http.StatusNotFound, "ref-missing"},
		{"会被本地改动覆盖",
			"error: Your local changes to the following files would be overwritten by checkout:\n\tch01.md\nPlease commit your changes or stash them before you switch branches.",
			http.StatusConflict, "conflict"},
		{"认不出的输出保留 500",
			"fatal: this kind of failure is not in the table", http.StatusInternalServerError, "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, true)
			m := gomocker.NewMocker(t)
			m.Mock(runGit).Expects("checkout", "dev").Returns("", c.eerr, errors.New("exit status 1")).Once()

			rec := gitCall(t, handleGitCheckout, http.MethodPost, `{"name":"dev"}`)
			if rec.Code != c.wantCode {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.wantCode, rec.Body.String())
			}
			got, cat := gitErrOf(t, rec)
			if cat != c.wantCat {
				t.Fatalf("category = %q, want %q", cat, c.wantCat)
			}
			if got != strings.TrimSpace(c.eerr) {
				t.Fatalf("错误正文 = %q", got)
			}
		})
	}
}

// 真 git 回归（不联网）：在 %TEMP% 里 git init 一个本地仓库、做一次本地 commit，
// 然后用真实的 runGit 切一个不存在的分支，确认「真 git 的 stderr」确实被分类成
// 404 + ref-missing（分类表不是照着想象写的）。收尾删临时目录。
func TestHandleGitCheckout_RealGitMissingBranchIs404(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("环境里没有 git，无法验证真实文案: %v", err)
	}
	dir := t.TempDir() // 位于 %TEMP%，t.Cleanup 自动删除
	withRootDir(t, dir)
	withGitRepo(t, true)

	if out, eerr, err := runGit("init", "-q", "."); err != nil {
		t.Fatalf("git init 失败: %v (stdout=%q stderr=%q)", err, out, eerr)
	}
	// 初始分支名：刚 init 的仓库还没有 commit，rev-parse HEAD 会失败，symbolic-ref 才拿得到。
	head, hErr, err := runGit("symbolic-ref", "--short", "HEAD")
	if err != nil {
		t.Fatalf("git symbolic-ref 失败: %v (stderr=%q)", err, hErr)
	}
	headBranch := strings.TrimSpace(head)
	if headBranch == "" {
		t.Fatal("拿不到初始分支名")
	}
	// 本地 commit：不联网，只用一次性身份配置。
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("# 第一章\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	for _, args := range [][]string{
		{"-c", "user.email=test@example.com", "-c", "user.name=test", "add", "--", "ch01.md"},
		{"-c", "user.email=test@example.com", "-c", "user.name=test", "commit", "-q", "-m", "初始提交"},
	} {
		if out, eerr, err := runGit(args...); err != nil {
			t.Fatalf("git %v 失败: %v (stdout=%q stderr=%q)", args, err, out, eerr)
		}
	}

	rec := gitCall(t, handleGitCheckout, http.MethodPost, `{"name":"nope"}`)
	got, cat := gitErrOf(t, rec)
	if rec.Code != http.StatusNotFound || cat != "ref-missing" {
		t.Fatalf("真 git 切不存在分支应 404 + ref-missing, got %d %q / %q", rec.Code, cat, got)
	}
	if !strings.Contains(got, "did not match any file(s) known to git") {
		t.Fatalf("正文应保留真 git 的 pathspec 文案: %q", got)
	}
	// 顺带确认真实仓库里「切到已有分支」仍走成功形状。
	recOK := gitCall(t, handleGitCheckout, http.MethodPost, `{"name":"`+headBranch+`"}`)
	if recOK.Code != http.StatusOK {
		t.Fatalf("切到已有分支应 200, got %d %s", recOK.Code, recOK.Body.String())
	}
	if v := decodeJSONMap(t, recOK); v["ok"] != true {
		t.Fatalf("成功形状不对: %#v", v)
	}
}

func TestHandleGitCheckout_Success(t *testing.T) {
	// 分支：成功 → 200，output = trim(out+eerr)。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("checkout", "dev").
		Returns("", "Switched to branch 'dev'\n", nil).Once()

	rec := gitCall(t, handleGitCheckout, http.MethodPost, `{"name":"dev"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	if v["ok"] != true || v["output"] != "Switched to branch 'dev'" {
		t.Fatalf("响应不对: %#v", v)
	}
}

// ---------------- handleGitCommit ----------------

func TestHandleGitCommit_GuardBranches(t *testing.T) {
	// 分支：非 POST（含非仓库态）405 / 非仓库 400 / JSON 非法 400 / 提交信息为空。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{"message":"m"}`, http.StatusMethodNotAllowed, "POST only"},
		{"非仓库但方法正确", false, http.MethodPost, `{"message":"m"}`, http.StatusBadRequest, "不是 Git 仓库"},
		{"方法不符", true, http.MethodGet, `{"message":"m"}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `{"message":`, http.StatusBadRequest, ""},
		{"提交信息为空", true, http.MethodPost, `{"message":"   "}`, http.StatusBadRequest, "提交信息不能为空"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGit).NotCalled()
			rec := gitCall(t, handleGitCommit, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
		})
	}
}

func TestHandleGitCommit_AddAllError(t *testing.T) {
	// 分支：all=true → git add -A 失败；文案不在分类表里 → 保留 500 + category=unknown。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "fatal: unable to write index", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"m","all":true}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	got, cat := gitErrOf(t, rec)
	if cat != "unknown" {
		t.Fatalf("category = %q, want unknown", cat)
	}
	if got != "fatal: unable to write index" {
		t.Fatalf("错误正文 = %q", got)
	}
}

func TestHandleGitCommit_AddFilesError(t *testing.T) {
	// 分支：指定文件 → git add -- files 失败；分类表不认「被 .gitignore 忽略」→ 500 unknown。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "--", "a.md", "b.md").
		Returns("", "The following paths are ignored by one of your .gitignore files", errors.New("exit status 1")).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"m","files":["a.md","b.md"]}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if _, cat := gitErrOf(t, rec); cat != "unknown" {
		t.Fatalf("category = %q, want unknown", cat)
	}
	if !strings.Contains(errOf(t, rec), ".gitignore") {
		t.Fatalf("错误正文不对: %q", errOf(t, rec))
	}
}

func TestHandleGitCommit_AddPathspecMissing(t *testing.T) {
	// 分支：add 的文件不存在。真 git 说的是 "did not match any files"（不带 "known to git"），
	// 分类表已经把这句一起收进 ref-missing，所以是 404 而不是 500。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "--", "ghost.md").
		Returns("", "fatal: pathspec 'ghost.md' did not match any files", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"m","files":["ghost.md"]}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "ref-missing" {
		t.Fatalf("category = %q, want ref-missing", cat)
	}
	if got != "fatal: pathspec 'ghost.md' did not match any files" {
		t.Fatalf("错误正文 = %q", got)
	}
}

func TestHandleGitCommit_CommitError(t *testing.T) {
	// 分支：add 成功但 git commit 失败（干净工作区）→ 400 + category=usage（旧实现是 500）。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "msg").
		Returns("", "On branch main\nnothing to commit, working tree clean", errors.New("exit status 1")).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":" msg ","all":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "usage" {
		t.Fatalf("category = %q, want usage", cat)
	}
	if got != "On branch main\nnothing to commit, working tree clean" {
		t.Fatalf("错误正文不对: %q", got)
	}
}

// 分支：干净工作区提交时 git 把结论写在 **stdout**（stderr 是空的，真服务实测就是这样）
// → 400 + usage，正文退回 stdout 那一句，不再给用户一个空文案。
func TestHandleGitCommit_CleanTreeMessageOnStdout(t *testing.T) {
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "m").
		Returns("On branch main\nnothing to commit, working tree clean", "", errors.New("exit status 1")).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"m","all":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "usage" {
		t.Fatalf("category = %q, want usage", cat)
	}
	if got != "On branch main\nnothing to commit, working tree clean" {
		t.Fatalf("error = %q, want 退回 stdout 的文案", got)
	}
}

func TestHandleGitCommit_CommitErrorRedactsURLToken(t *testing.T) {
	// 回归：commit 这条路的 stderr 现在也过 capGitOut，藏在 URL 里的令牌不外泄。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "msg").
		Returns("", "fatal: cannot lock ref 'refs/heads/main': https://u:ghp_LEAKEDTOKEN@github.com/x", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"msg","all":true}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ghp_LEAKEDTOKEN") {
		t.Fatalf("响应体泄漏令牌: %s", truncate(rec.Body.String(), 300))
	}
	if _, cat := gitErrOf(t, rec); cat != "conflict" {
		t.Fatalf("category = %q, want conflict", cat)
	}
}

func TestHandleGitCommit_SuccessAll(t *testing.T) {
	// 分支：all=true 全程成功 → 200，output = trim(stdout)。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "首次提交").
		Returns("[main 1234abc] 首次提交\n 1 file changed", "", nil).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"首次提交","all":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["ok"] != true || v["output"] != "[main 1234abc] 首次提交\n 1 file changed" {
		t.Fatalf("响应不对: %#v", v)
	}
}

// 测：设过提交身份 → commit 那条命令带上 `-c user.name=… -c user.email=…`。
// 刻意只作用于这一条命令：`git config --global` 会把身份写进容器里的全局配置（换镜像就没、
// 还影响同一容器里的其它仓库），写仓库 local 配置则是往用户的 .git/config 里动手脚。
func TestHandleGitCommit_AppliesSessionIdentity(t *testing.T) {
	withGitRepo(t, true)
	withIdent(t, &gitIdentity{Name: "张三", Email: "z@x.com"})
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("-c", "user.name=张三", "-c", "user.email=z@x.com", "commit", "-m", "改稿").
		Returns("[main abc1234] 改稿", "", nil).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"改稿","all":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	if v := decodeJSONMap(t, rec); v["ok"] != true || v["output"] != "[main abc1234] 改稿" {
		t.Fatalf("响应不对: %#v", v)
	}
}

// 测：git 报「Author identity unknown」（容器里没配身份的典型现场）→ 400 + category=identity，
// 而且响应里先给一份能照着做的中文指引，再附 git 的原话 —— 不能把
// "unable to auto-detect email address (got 'root@079ffc90967f.(none)')" 当天书丢给用户。
func TestHandleGitCommit_IdentityFailureGivesGuidance(t *testing.T) {
	withGitRepo(t, true)
	withIdent(t, nil)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "msg").
		Returns("", "fatal: Author identity unknown\n***\n*** Please tell me who you are.\n\nRun\n\n  git config --global user.email \"you@example.com\"\n\nfatal: unable to auto-detect email address (got 'root@079ffc90967f.(none)')",
			errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"msg","all":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "identity" {
		t.Fatalf("category = %q, want identity", cat)
	}
	for _, want := range []string{"缺少提交身份", "提交身份…", "git config user.name", envGitName, envGitEmail, "git 的原话", "Author identity unknown"} {
		if !strings.Contains(got, want) {
			t.Errorf("指引里缺 %q：%q", want, got)
		}
	}
}

// ---------------- POST /api/git/ident ----------------

func TestHandleGitIdent_Branches(t *testing.T) {
	withIdent(t, nil)

	// 方法守卫：一律 POST only（与其余凭据接口同口径，且不看 isGitRepo）
	rec := gitCall(t, handleGitIdent, http.MethodGet, "")
	if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Body.String(), "POST only") {
		t.Fatalf("GET → %d %s, want 405 POST only", rec.Code, rec.Body.String())
	}
	// 请求体不是 JSON
	if rec = gitCall(t, handleGitIdent, http.MethodPost, "{"); rec.Code != http.StatusBadRequest {
		t.Fatalf("坏 JSON → %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	// 只有 name 不够：提交归谁是由 email 决定的（name 可以留空，到用时补）
	rec = gitCall(t, handleGitIdent, http.MethodPost, `{"name":"只此"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "只有 name 不够") {
		t.Errorf("只有 name → %d %s, want 400 且说明「只有 name 不够」", rec.Code, rec.Body.String())
	}
	// name / email 各自非法
	for _, body := range []string{`{"name":"a<b","email":"x@y.com"}`, `{"name":"","email":"nope"}`} {
		rec = gitCall(t, handleGitIdent, http.MethodPost, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s → %d, want 400 (%s)", body, rec.Code, rec.Body.String())
		}
		want := "name 不合法"
		if strings.Contains(body, "nope") {
			want = "email 不合法"
		}
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s 的文案应含 %q：%s", body, want, rec.Body.String())
		}
	}
	if gitIdentStore != nil {
		t.Fatalf("一路非法请求之后不该留下身份: %#v", gitIdentStore)
	}
	// 正常设置：响应就是 credPublic 那份视图
	rec = gitCall(t, handleGitIdent, http.MethodPost, `{"name":"张三","email":"z@x.com"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("设置身份 → %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["identitySet"] != true || v["name"] != "张三" || v["email"] != "z@x.com" {
		t.Errorf("设置后的视图不对: %#v", v)
	}
	if gitIdentStore == nil || gitIdentStore.FromEnv {
		t.Errorf("经接口设的身份不该标 FromEnv: %#v", gitIdentStore)
	}
	// 只给 email 也接受：name 到用时按「账户名 → email 前缀」补，视图里给的是补好的那一份
	rec = gitCall(t, handleGitIdent, http.MethodPost, `{"name":"","email":"only-prefix@example.com"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("只给 email 应能设身份 → %d (%s)", rec.Code, rec.Body.String())
	}
	if v := decodeJSONMap(t, rec); v["name"] != "only-prefix" || v["nameSource"] != nameSourceEmail {
		t.Errorf("视图里该给补好的 name 与其来源: %#v", v)
	}
	if gitIdentStore == nil || gitIdentStore.Name != "" {
		t.Errorf("内存里存的不该是补出来的名字（账户换了要跟着换）: %#v", gitIdentStore)
	}
	// 两个都空 = 清除
	rec = gitCall(t, handleGitIdent, http.MethodPost, `{"name":"","email":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("清除身份 → %d (%s)", rec.Code, rec.Body.String())
	}
	if v := decodeJSONMap(t, rec); v["identitySet"] != false || v["name"] != "" {
		t.Errorf("清除后的视图不对: %#v", v)
	}
	if gitIdentStore != nil {
		t.Errorf("清除后内存里不该留身份: %#v", gitIdentStore)
	}
}

func TestHandleGitCommit_SuccessFiles(t *testing.T) {
	// 分支：files 非空且 all=false → git add -- 后成功提交。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "--", "ch01.md").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "改第一章").Returns("ok", "", nil).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"改第一章","files":["ch01.md"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	if v := decodeJSONMap(t, rec); v["ok"] != true || v["output"] != "ok" {
		t.Fatalf("响应不对: %#v", v)
	}
}

// ---------------- handleGitDiff（GET /api/git/diff：只读，单文件 unified diff） ----------------

// gitDiffCall 带查询串调用 handleGitDiff。不能用 gitCall：它的 URL 不带 query，
// 而这个接口的一切（path / staged）都来自 query。
func gitDiffCall(t *testing.T, method, query string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handleGitDiff(rec, httptest.NewRequest(method, "/api/git/diff"+query, nil))
	return rec
}

// needGitDiffOK 断言 200 与成功形状（八个字段一个不多一个不少，漂移就直接报错），返回解析后的对象。
func needGitDiffOK(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200：%s", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	needKeys(t, v, "ok", "file", "target", "staged", "untracked", "binary", "truncated", "bytes", "truncatedBytes", "diff")
	if v["ok"] != true {
		t.Fatalf("ok 应为 true: %#v", v)
	}
	return v
}

// needGitDiffShape 一次性核对 target、四个布尔、bytes 与 diff 文本。
// file 与 target 分开钉：file 必须始终是纯稿件相对路径（不许混进 ":HEAD" 这种后缀）。
func needGitDiffShape(t *testing.T, v map[string]any, file, target string, staged, untracked, binary, truncated bool, size int, diff string) {
	t.Helper()
	for _, c := range []struct {
		key  string
		want bool
	}{
		{"staged", staged}, {"untracked", untracked}, {"binary", binary}, {"truncated", truncated},
	} {
		got, ok := v[c.key].(bool)
		if !ok || got != c.want {
			t.Errorf("%s = %#v, want %v", c.key, v[c.key], c.want)
		}
	}
	if f, _ := v["file"].(string); f != file {
		t.Errorf("file = %q, want 纯相对路径 %q", f, file)
	}
	if tg, _ := v["target"].(string); tg != target {
		t.Errorf("target = %q, want %q（HEAD = 与上一次提交比对，INDEX = 与暂存区比对）", tg, target)
	}
	if n, ok := v["bytes"].(float64); !ok || int(n) != size {
		t.Errorf("bytes = %#v, want %d", v["bytes"], size)
	}
	if got, _ := v["diff"].(string); got != diff {
		t.Errorf("diff = %q, want %q", got, diff)
	}
	// truncatedBytes 是给界面直接用的「另有 N 字节没显示」：没截断时必须恒为 0。
	wantSkipped := 0
	if truncated {
		wantSkipped = size - len(diff)
	}
	if n, ok := v["truncatedBytes"].(float64); !ok || int(n) != wantSkipped {
		t.Errorf("truncatedBytes = %#v, want %d（bytes 是截断前全量，差额要能直接算出来）", v["truncatedBytes"], wantSkipped)
	}
}

func TestHandleGitDiff_GuardBranches(t *testing.T) {
	// 分支：方法 → 是否仓库 → 参数，顺序一定（非仓库 + 错方法仍是 405）；
	// 以及 path 的三道具面守卫（缺 path / 穿越 / 保留目录）+ git pathspec magic 那一道。
	cases := []struct {
		name   string
		repo   bool
		method string
		query  string
		code   int
		msg    string
	}{
		{"非仓库但方法不符：方法守卫先赢", false, http.MethodPost, "?path=ch01.md", http.StatusMethodNotAllowed, "GET only"},
		{"非仓库", false, http.MethodGet, "?path=ch01.md", http.StatusBadRequest, "当前稿件目录不是 Git 仓库"},
		{"方法不符（仓库态）", true, http.MethodDelete, "?path=ch01.md", http.StatusMethodNotAllowed, "GET only"},
		{"缺 path 参数", true, http.MethodGet, "", http.StatusBadRequest, "missing ?path="},
		{"path 只有空白", true, http.MethodGet, "?path=%20%20", http.StatusBadRequest, "missing ?path="},
		{"穿越出根", true, http.MethodGet, "?path=../outside.md", http.StatusBadRequest, "path escapes root"},
		{"穿越出根（绕路写法）", true, http.MethodGet, "?path=sub/../../outside.md", http.StatusBadRequest, "path escapes root"},
		{"保留目录 .just-edit", true, http.MethodGet, "?path=.just-edit/ch01.annotations.json", http.StatusBadRequest, "reserved path"},
		{"保留目录 .git", true, http.MethodGet, "?path=.git/config", http.StatusBadRequest, "reserved path"},
		{"pathspec magic：exclude", true, http.MethodGet, "?path=:(exclude)*.md", http.StatusBadRequest, "文件路径不合法"},
		{"pathspec magic：取反", true, http.MethodGet, "?path=!:ch01.md", http.StatusBadRequest, "文件路径不合法"},
		{"pathspec 以 - 开头", true, http.MethodGet, "?path=-R", http.StatusBadRequest, "文件路径不合法"},
		{"pathspec 以 / 开头（仓库绝对）", true, http.MethodGet, "?path=/abs.md", http.StatusBadRequest, "文件路径不合法"},
		{"pathspec 含换行", true, http.MethodGet, "?path=a%0Ab.md", http.StatusBadRequest, "文件路径不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withRootDir(t, t.TempDir())
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGit).NotCalled() // 守卫没过就一次 git 都不许调
			rec := gitDiffCall(t, c.method, c.query)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d: %s", rec.Code, c.code, rec.Body.String())
			}
			if msg := errOf(t, rec); !strings.Contains(msg, c.msg) {
				t.Fatalf("错误文案应含 %q，实际 %q", c.msg, msg)
			}
		})
	}
}

func TestHandleGitDiff_SymlinkEscapeIs400(t *testing.T) {
	// 分支：字符串上在根内、物理上经符号链接指到根外 → 400 "path escapes root"（与 /api/file 同口径）。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "link.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	m.Stub(symlinkEscape).Returns(filepath.Join(dir, "..", "outside-secret.md"), true).Once()

	rec := gitDiffCall(t, http.MethodGet, "?path=link.md")
	if rec.Code != http.StatusBadRequest || errOf(t, rec) != "path escapes root" {
		t.Fatalf("状态码 = %d error = %q, want 400 + path escapes root", rec.Code, errOf(t, rec))
	}
}

func TestHandleGitDiff_MissingManuscriptIs404(t *testing.T) {
	// 分支：守卫全过、盘上没有这个文件 → 404 "manuscript not found"（与标注接口同一句文案），不调 git。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()

	rec := gitDiffCall(t, http.MethodGet, "?path=ch01.md")
	if rec.Code != http.StatusNotFound || errOf(t, rec) != "manuscript not found" {
		t.Fatalf("状态码 = %d error = %q, want 404 + manuscript not found", rec.Code, errOf(t, rec))
	}
}

func TestHandleGitDiff_TrackedChangedUsesGitDiff(t *testing.T) {
	// 分支：已跟踪（porcelain 不是 ??）→ git diff -- <pathspec>；回显 staged=false / untracked=false。
	// 顺带钉住交给 git 的 pathspec：带 :(literal) 前缀，`*.md` 这样的写法不会把别的文件也捞进来。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("新\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	const diffText = "diff --git a/ch01.md b/ch01.md\n--- a/ch01.md\n+++ b/ch01.md\n@@ -1 +1 @@\n-旧\n+新\n"
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").Returns(" M ch01.md\n", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--", ":(literal)ch01.md").Returns(diffText, "", nil).Once()

	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=ch01.md"))
	needGitDiffShape(t, v, "ch01.md", "HEAD", false, false, false, false, len(diffText), diffText)
}

func TestHandleGitDiff_TrackedNoChangeIs200WithEmptyDiff(t *testing.T) {
	// 分支：已跟踪、没有改动 → 200 且 diff:""（列表里点一个没改动的文件不算错），bytes=0。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--", ":(literal)ch01.md").Returns("", "", nil).Once()

	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=ch01.md"))
	needGitDiffShape(t, v, "ch01.md", "HEAD", false, false, false, false, 0, "")
}

func TestHandleGitDiff_StagedUsesCached(t *testing.T) {
	// 分支：staged=1 → git diff --cached -- <pathspec>，并把 staged 原样回显。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").Returns("M  ch01.md\n", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--cached", "--", ":(literal)ch01.md").Returns("STAGED-DIFF\n", "", nil).Once()

	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=ch01.md&staged=1"))
	needGitDiffShape(t, v, "ch01.md", "INDEX", true, false, false, false, len("STAGED-DIFF\n"), "STAGED-DIFF\n")
}

func TestHandleGitDiff_StagedOnlyRecognisesOne(t *testing.T) {
	// 分支：staged 只认 "1"；缺省 / 0 / yes 这些都按 0 走工作树 diff（不额外报错，也不解释）。
	for _, q := range []string{"?path=ch01.md", "?path=ch01.md&staged=0", "?path=ch01.md&staged=yes", "?path=ch01.md&staged="} {
		t.Run(q, func(t *testing.T) {
			dir := t.TempDir()
			withRootDir(t, dir)
			withGitRepo(t, true)
			if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("x\n"), 0o644); err != nil {
				t.Fatalf("写稿件失败: %v", err)
			}
			m := gomocker.NewMocker(t)
			m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").Returns(" M ch01.md\n", "", nil).Once()
			m.Mock(runGit).Expects("diff", "--", ":(literal)ch01.md").Returns("WORKTREE\n", "", nil).Once()

			v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, q))
			needGitDiffShape(t, v, "ch01.md", "HEAD", false, false, false, false, len("WORKTREE\n"), "WORKTREE\n")
		})
	}
}

func TestHandleGitDiff_PathSeparatorIsNormalised(t *testing.T) {
	// 分支：Windows 反斜杠写法与两侧空白都被定成 git 认的样子：
	// 「回给前端的 file」「交给 git 的 pathspec」「diff 头里的 b/<path>」是同一个字符串。
	dir := t.TempDir()
	sub := filepath.Join(dir, "第一卷")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("建子目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "ch01.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	withRootDir(t, dir)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)第一卷/ch01.md").Returns(" M 第一卷/ch01.md\n", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--", ":(literal)第一卷/ch01.md").Returns("D\n", "", nil).Once()

	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=%20%E7%AC%AC%E4%B8%80%E5%8D%B7%5Cch01.md%20"))
	needGitDiffShape(t, v, "第一卷/ch01.md", "HEAD", false, false, false, false, 2, "D\n")
}

func TestHandleGitDiff_UntrackedBuildsAdditiveDiff(t *testing.T) {
	// 分支：porcelain 里是 ?? → git 不出 diff，服务端自己拼「全是新增」（含中文、末尾有换行）。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	body := "# 新书\n第一章 正文\n"
	if err := os.WriteFile(filepath.Join(dir, "new.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)new.md").Returns("?? new.md\n", "", nil).Once()
	// 只声明这一条期望：未跟踪这条路若真去调了 git diff，gomocker 会按「调用次数超预期」报红
	// （期望一次、实际两次），不必再额外打桩去盯它。

	want := "--- /dev/null\n+++ b/new.md\n@@ -0,0 +1,2 @@\n+# 新书\n+第一章 正文\n"
	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=new.md"))
	needGitDiffShape(t, v, "new.md", "HEAD", false, true, false, false, len(want), want)
}

func TestHandleGitDiff_UntrackedWithoutTrailingNewline(t *testing.T) {
	// 分支：未跟踪 + 末尾没有换行 → 照 git 的写法补 `\ No newline at end of file`，
	// 那半行也算进 N（不去替用户补换行，也不省掉这一行）。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	body := "第一行\n最后一行没有换行"
	if err := os.WriteFile(filepath.Join(dir, "tail.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)tail.md").Returns("?? tail.md\n", "", nil).Once()

	want := "--- /dev/null\n+++ b/tail.md\n@@ -0,0 +1,2 @@\n+第一行\n+最后一行没有换行\n\\ No newline at end of file\n"
	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=tail.md"))
	needGitDiffShape(t, v, "tail.md", "HEAD", false, true, false, false, len(want), want)
}

func TestHandleGitDiff_UntrackedEmptyFileHasNoHunk(t *testing.T) {
	// 分支：空文件没有任何行可加 → 只给两个文件头、不给 @@ 段（与 git 对「新增的空文件」一致）。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "empty.md"), nil, 0o644); err != nil {
		t.Fatalf("写空稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)empty.md").Returns("?? empty.md\n", "", nil).Once()

	want := "--- /dev/null\n+++ b/empty.md\n"
	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=empty.md"))
	needGitDiffShape(t, v, "empty.md", "HEAD", false, true, false, false, len(want), want)
}

func TestHandleGitDiff_UntrackedBinaryGivesNoDiff(t *testing.T) {
	// 分支：未跟踪文件内容里有 NUL → binary:true、diff:""、bytes 是**文件的真实字节数**。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	data := []byte("前\x00后\x00")
	if err := os.WriteFile(filepath.Join(dir, "raw.md"), data, 0o644); err != nil {
		t.Fatalf("写二进制稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)raw.md").Returns("?? raw.md\n", "", nil).Once()

	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=raw.md"))
	needGitDiffShape(t, v, "raw.md", "HEAD", false, true, true, false, len(data), "")
}

func TestHandleGitDiff_UntrackedReadFailureIs404(t *testing.T) {
	// 分支：stat 之后才读不动（被删 / 没权限）→ 按 /api/file GET 的口径给 404，不另造状态码。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "gone.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)gone.md").Returns("?? gone.md\n", "", nil).Once()
	m.Stub(os.ReadFile).Returns(nil, errors.New("read boom: 拒绝访问")).Once()

	rec := gitDiffCall(t, http.MethodGet, "?path=gone.md")
	if rec.Code != http.StatusNotFound || errOf(t, rec) != "manuscript not found" {
		t.Fatalf("状态码 = %d error = %q, want 404 + manuscript not found", rec.Code, errOf(t, rec))
	}
}

func TestHandleGitDiff_TrackedBinaryDiffIsFlagged(t *testing.T) {
	// 分支：已跟踪这条路的 diff 文本里出现 NUL（同样按二进制处理），bytes 是这份内容的真实字节数。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "bin.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	raw := "diff --git a/bin.md b/bin.md\nBinary \x00 files\n"
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)bin.md").Returns(" M bin.md\n", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--", ":(literal)bin.md").Returns(raw, "", nil).Once()

	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=bin.md"))
	needGitDiffShape(t, v, "bin.md", "HEAD", false, false, true, false, len(raw), "")
}

func TestHandleGitDiff_TruncatesAtUTF8Boundary(t *testing.T) {
	// 分支：diff 超过 maxGitDiffBytes → 按字节截断并置 truncated:true；
	// 边界落在汉字中间就整字符退掉（bytes 仍是**截断前**的真实字节数）。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "big.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	raw := strings.Repeat("x", maxGitDiffBytes-1) + "长" + "尾\n" // 第 maxGitDiffBytes 个字节正好切开三字节汉字
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)big.md").Returns(" M big.md\n", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--", ":(literal)big.md").Returns(raw, "", nil).Once()

	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=big.md"))
	got, _ := v["diff"].(string)
	if len(got) != maxGitDiffBytes-1 {
		t.Fatalf("截断点 = %d 字节, want %d（要退到汉字边界）", len(got), maxGitDiffBytes-1)
	}
	if !utf8.ValidString(got) {
		t.Error("截断后的 diff 不是合法 UTF-8")
	}
	if n, _ := v["bytes"].(float64); int(n) != len(raw) {
		t.Errorf("bytes = %d, want 截断前的 %d", int(n), len(raw))
	}
	if v["truncated"] != true {
		t.Errorf("truncated 应为 true: %#v", v["truncated"])
	}
}

func TestHandleGitDiff_DiffIsRedacted(t *testing.T) {
	// 分支：diff 正文里出现 https://user:token@ 一定被改写成 https://***@
	// （与 capGitOut 那条链同一口径：脱敏先于截断与写出）。bytes 是脱敏后的真实字节数。
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	const token = "ghp_SUPERSECRETVALUE"
	raw := "+git push https://alice:" + token + "@github.com/team/book.git\n"
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").Returns(" M ch01.md\n", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--", ":(literal)ch01.md").Returns(raw, "", nil).Once()

	rec := gitDiffCall(t, http.MethodGet, "?path=ch01.md")
	if strings.Contains(rec.Body.String(), token) {
		t.Fatalf("响应里泄漏了令牌: %s", truncate(rec.Body.String(), 400))
	}
	v := needGitDiffOK(t, rec)
	want := "+git push https://***@github.com/team/book.git\n"
	needGitDiffShape(t, v, "ch01.md", "HEAD", false, false, false, false, len(want), want)
}

func TestHandleGitDiff_GitFailuresUseClassTable(t *testing.T) {
	// 分支：两条 git 命令各自失败都走既有分类（不自己造状态码），响应是 {error, category}。
	cases := []struct {
		name     string
		fails    string // status / diff
		stderr   string
		wantCode int
		wantCat  string
	}{
		{"status 失败：不是仓库 → usage（并把 isGitRepo 翻回 false）", "status",
			"fatal: not a git repository (or any of the parent directories): .git", http.StatusBadRequest, "usage"},
		{"diff 失败：认不出就是 unknown / 500", "diff",
			"fatal: bad object 1234567890abcdef", http.StatusInternalServerError, "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			withRootDir(t, dir)
			withGitRepo(t, true)
			if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("x\n"), 0o644); err != nil {
				t.Fatalf("写稿件失败: %v", err)
			}
			m := gomocker.NewMocker(t)
			if c.fails == "status" {
				// 只声明这一条：status 一失败就直接返回，若还去调 diff 就是「调用次数超预期」红。
				m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").
					Returns("", c.stderr, errors.New("exit status 128")).Once()
			} else {
				m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").Returns(" M ch01.md\n", "", nil).Once()
				m.Mock(runGit).Expects("diff", "--", ":(literal)ch01.md").
					Returns("部分输出", c.stderr, errors.New("exit status 128")).Once()
			}

			rec := gitDiffCall(t, http.MethodGet, "?path=ch01.md")
			if rec.Code != c.wantCode {
				t.Fatalf("状态码 = %d, want %d: %s", rec.Code, c.wantCode, rec.Body.String())
			}
			if _, cat := gitErrOf(t, rec); cat != c.wantCat {
				t.Fatalf("category = %q, want %q", cat, c.wantCat)
			}
			if c.fails == "status" && isGitRepo {
				t.Error("git 自己说「不是仓库」时守卫应跟着失效（外面删了 .git 的常见情形）")
			}
		})
	}
}

// 真 git 回归（不联网）：git init + commit + 改文件，然后用**真的** runGit 跑通 /api/git/diff 的
// 每一条口径 —— porcelain 的 ?? 判定、真 diff 文本、staged 与工作树的区别、未跟踪自己拼的 diff、
// 二进制、超长截断、以及 diff 里那个 user:token@ 真的被脱敏。收尾由 t.TempDir 删掉临时目录。
func TestHandleGitDiff_RealGitEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("环境里没有 git，无法验证真实 diff: %v", err)
	}
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)

	commit := func(args ...string) {
		t.Helper()
		full := append([]string{"-c", "user.email=test@example.com", "-c", "user.name=test"}, args...)
		if out, eerr, err := runGit(full...); err != nil {
			t.Fatalf("git %v 失败: %v (stdout=%q stderr=%q)", full, err, out, eerr)
		}
	}
	for _, args := range [][]string{
		{"init", "-q", "."},
		// 关掉行尾自动转换：Windows 上默认 core.autocrlf=true，会把按 LF 写的稿件在 diff 里
		// 显示成整文件改写，这个用例钉的就不是内容了。
		{"config", "core.autocrlf", "false"},
		{"config", "core.safecrlf", "false"},
	} {
		if out, eerr, err := runGit(args...); err != nil {
			t.Fatalf("git %v 失败: %v (stdout=%q stderr=%q)", args, err, out, eerr)
		}
	}
	const token = "ghp_SUPERSECRETVALUE"
	base := "# 第一章\n原文一行\n"
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte(base), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	commit("add", "--", "ch01.md")
	commit("commit", "-q", "-m", "初始提交")

	// 1) 已跟踪、没有改动 → 200 + diff:""
	v := needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=ch01.md"))
	needGitDiffShape(t, v, "ch01.md", "HEAD", false, false, false, false, 0, "")

	// 2) 改一行 + 追加一行（新行里藏着带令牌的远端地址）→ 真 diff 文本，且令牌被改写
	wt := "# 第一章（改）\n原文一行\n加一行 https://alice:" + token + "@github.com/team/book.git\n"
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte(wt), 0o644); err != nil {
		t.Fatalf("改稿件失败: %v", err)
	}
	rec := gitDiffCall(t, http.MethodGet, "?path=ch01.md")
	if strings.Contains(rec.Body.String(), token) {
		t.Fatalf("真 git 的 diff 泄漏了令牌: %s", truncate(rec.Body.String(), 600))
	}
	v = needGitDiffOK(t, rec)
	diff, _ := v["diff"].(string)
	for _, want := range []string{
		"+++ b/ch01.md", "@@ -1,2 +1,3 @@",
		"-# 第一章", "+# 第一章（改）", " 原文一行", // 删 / 加 / 上下文三种行都在
		"+加一行 https://***@github.com/team/book.git",
	} {
		if !strings.Contains(diff, want) {
			t.Errorf("真 diff 应含 %q，实际:\n%s", want, diff)
		}
	}
	if v["untracked"] != false || v["staged"] != false || v["binary"] != false || v["target"] != "HEAD" {
		t.Errorf("已跟踪有改动的 target / 三个标志不对: %#v", v)
	}
	if n, _ := v["bytes"].(float64); int(n) != len(diff) {
		t.Errorf("bytes = %d, want 未截断时的 %d", int(n), len(diff))
	}

	// 3) staged=1：改动还没进索引 → 索引与工作树一致，diff 空
	v = needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=ch01.md&staged=1"))
	needGitDiffShape(t, v, "ch01.md", "INDEX", true, false, false, false, 0, "")

	// 4) git add 之后 staged=1 就给出暂存区的 diff（与 --cached 的口径一致）
	commit("add", "--", "ch01.md")
	v = needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=ch01.md&staged=1"))
	stagedDiff, _ := v["diff"].(string)
	if v["staged"] != true || v["target"] != "INDEX" || !strings.Contains(stagedDiff, "@@ -1,2 +1,3 @@") {
		t.Errorf("staged=1 要给暂存区 diff（target=INDEX），实际 staged=%#v target=%#v diff:\n%s", v["staged"], v["target"], stagedDiff)
	}
	commit("commit", "-q", "-m", "加一行")

	// 5) 未跟踪（中文、末尾没有换行）→ 服务端自己拼「全是新增」
	body := "# 新书\n第一章 正文\n最后一行没有换行"
	if err := os.WriteFile(filepath.Join(dir, "new.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("写未跟踪稿件失败: %v", err)
	}
	v = needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=new.md"))
	wantUntracked := "--- /dev/null\n+++ b/new.md\n@@ -0,0 +1,3 @@\n+# 新书\n+第一章 正文\n+最后一行没有换行\n\\ No newline at end of file\n"
	needGitDiffShape(t, v, "new.md", "HEAD", false, true, false, false, len(wantUntracked), wantUntracked)

	// 6) 未跟踪的二进制（含 NUL）→ binary:true、diff:""、bytes 是文件真实字节数
	if err := os.WriteFile(filepath.Join(dir, "raw.bin"), []byte("A\x00B"), 0o644); err != nil {
		t.Fatalf("写二进制失败: %v", err)
	}
	v = needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=raw.bin"))
	needGitDiffShape(t, v, "raw.bin", "HEAD", false, true, true, false, 3, "")

	// 7) 未跟踪的超长稿件 → 按字节截断（边界不切汉字），bytes 给截断前的真实字节数
	if err := os.WriteFile(filepath.Join(dir, "big.md"), []byte(strings.Repeat("第一章 正文内容一行\n", 30000)), 0o644); err != nil {
		t.Fatalf("写超长稿件失败: %v", err)
	}
	v = needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=big.md"))
	huge, _ := v["diff"].(string)
	if v["truncated"] != true {
		t.Fatalf("超长 diff 应标 truncated:true: %v", v["truncated"])
	}
	if len(huge) > maxGitDiffBytes {
		t.Errorf("截断后仍 %d 字节，上限是 %d", len(huge), maxGitDiffBytes)
	}
	if !utf8.ValidString(huge) {
		t.Error("截断把 UTF-8 字符切坏了")
	}
	n, _ := v["bytes"].(float64)
	if int(n) <= maxGitDiffBytes {
		t.Errorf("bytes = %d, 应是截断前的全量字节数（> %d）", int(n), maxGitDiffBytes)
	}

	// 8) 没在盘上的文件 → 404；保留目录 → 400 reserved path（守卫在真仓库里同样生效）
	if rec := gitDiffCall(t, http.MethodGet, "?path=nope.md"); rec.Code != http.StatusNotFound {
		t.Errorf("不存在的稿件应 404, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := gitDiffCall(t, http.MethodGet, "?path=.git/config"); rec.Code != http.StatusBadRequest ||
		errOf(t, rec) != "reserved path" {
		t.Errorf(".git/config 应 400 + reserved path, got %d %s", rec.Code, rec.Body.String())
	}
	// 9)  glob 写法不会把别的文件的 diff 捞进来（pathspec 带 :(literal)）
	if err := os.WriteFile(filepath.Join(dir, "glob.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写 glob 命名的稿件失败: %v", err)
	}
	commit("add", "--", "glob.md")
	commit("commit", "-q", "-m", "带星号的稿件")
	if err := os.WriteFile(filepath.Join(dir, "glob.md"), []byte("x y\n"), 0o644); err != nil {
		t.Fatalf("改 glob 命名的稿件失败: %v", err)
	}
	v = needGitDiffOK(t, gitDiffCall(t, http.MethodGet, "?path=glob.md"))
	if g, _ := v["diff"].(string); !strings.Contains(g, "b/glob.md") || strings.Contains(g, "b/ch01.md") {
		t.Errorf("只该给 glob.md 自己的 diff:\n%s", g)
	}
}

// ---------------- handleGitCredStatus ----------------

func TestHandleGitCredStatus_MethodGuard(t *testing.T) {
	// 分支：非 GET → 405。
	rec := gitCall(t, handleGitCredStatus, http.MethodPost, "")
	if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(errOf(t, rec), "GET only") {
		t.Fatalf("非 GET 应 405: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandleGitCredStatus_GetNoCred(t *testing.T) {
	// 分支：GET、内存无凭据 → configured=false。
	withCredStore(t, nil)
	rec := gitCall(t, handleGitCredStatus, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if v := decodeJSONMap(t, rec); v["configured"] != false {
		t.Fatalf("响应不对: %#v", v)
	}
}

func TestHandleGitCredStatus_GetWithCred(t *testing.T) {
	// 分支：GET、有凭据 → configured=true，且不回显密码。
	withCredStore(t, &gitCred{Username: "alice", Password: "s3cr3t", Host: "github.com", SetAt: time.Unix(0, 0).UTC()})
	rec := gitCall(t, handleGitCredStatus, http.MethodGet, "")
	v := decodeJSONMap(t, rec)
	if v["configured"] != true || v["username"] != "alice" {
		t.Fatalf("响应不对: %#v", v)
	}
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Fatalf("响应体泄漏密码: %s", rec.Body.String())
	}
}

// ---------------- handleGitCredSet ----------------

func TestHandleGitCredSet_GuardBranches(t *testing.T) {
	// 分支：非 POST（含非仓库态）405 / JSON 非法 400 / 用户名空 / 密码空；均不得写入凭据。
	// 批次 3：非仓库不再是被拒的理由，只剩方法守卫排在最前。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{"username":"u","password":"p"}`, http.StatusMethodNotAllowed, "POST only"},
		{"方法不符", true, http.MethodGet, `{"username":"u","password":"p"}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `{"username":`, http.StatusBadRequest, ""},
		{"用户名为空", true, http.MethodPost, `{"username":"  ","password":"p"}`, http.StatusBadRequest, "用户名与密码"},
		{"密码为空", true, http.MethodPost, `{"username":"u","password":""}`, http.StatusBadRequest, "用户名与密码"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			withCredStore(t, nil)
			rec := gitCall(t, handleGitCredSet, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
			credMu.Lock()
			store := gitCredStore
			credMu.Unlock()
			if store != nil {
				t.Fatalf("校验失败时不该写入凭据: %#v", store)
			}
		})
	}
}

func TestHandleGitCredSet_PasswordTooLong(t *testing.T) {
	// 分支：密码超过 8192 字节 → 400，且不写入。
	withGitRepo(t, true)
	withCredStore(t, nil)
	body := fmt.Sprintf(`{"username":"u","password":"%s"}`, strings.Repeat("x", 8193))
	rec := gitCall(t, handleGitCredSet, http.MethodPost, body)
	if rec.Code != http.StatusBadRequest || !strings.Contains(errOf(t, rec), "过长") {
		t.Fatalf("超长密码应 400: %d %s", rec.Code, rec.Body.String())
	}
	credMu.Lock()
	store := gitCredStore
	credMu.Unlock()
	if store != nil {
		t.Fatal("超长密码不该入库")
	}
}

func TestHandleGitCredSet_SuccessStoresInMemoryOnly(t *testing.T) {
	// 分支：全部校验通过 → 写入内存（用户名/host 被 trim、SetAt 取打桩的 now），响应含脱敏视图。
	withGitRepo(t, true)
	withCredStore(t, nil)
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixed).Once()

	rec := gitCall(t, handleGitCredSet, http.MethodPost, `{"username":"  alice  ","password":"s3cr3t","host":" github.com "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["configured"] != true || v["username"] != "alice" || v["host"] != "github.com" ||
		v["source"] != "memory" || v["set_at"] != "2026-01-02T03:04:05Z" || v["isRepo"] != true {
		t.Fatalf("响应不对: %#v", v)
	}
	credMu.Lock()
	store := gitCredStore
	credMu.Unlock()
	if store == nil || store.Password != "s3cr3t" || store.FromEnv {
		t.Fatalf("内存凭据不对: %#v", store)
	}
}

// ---------------- 凭据三接口口径一致（批次 3 C） ----------------

// 批次 3：凭据是本进程内存态，与「稿件目录是不是 Git 仓库」无关。
// 三个接口（cred / cred-status / cred-clear）在非仓库目录下同样按成功语义走：
// 设 → 看 → 清 → 再看，回显仍是脱敏视图（username/host/source/set_at），密码绝不出现。
func TestHandleGitCredEndpoints_WorkInNonRepoAndShareShape(t *testing.T) {
	withGitRepo(t, false)
	withCredStore(t, nil)
	fixed := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixed).Once()

	set := gitCall(t, handleGitCredSet, http.MethodPost, `{"username":"alice","password":"s3cr3t","host":"github.com"}`)
	if set.Code != http.StatusOK {
		t.Fatalf("非仓库设凭据应 200, got %d (%s)", set.Code, set.Body.String())
	}
	setV := decodeJSONMap(t, set)
	if setV["configured"] != true || setV["isRepo"] != false || setV["username"] != "alice" ||
		setV["host"] != "github.com" || setV["source"] != "memory" || setV["set_at"] != "2026-03-04T05:06:07Z" {
		t.Fatalf("非仓库设凭据的响应不对: %#v", setV)
	}
	if strings.Contains(set.Body.String(), "s3cr3t") {
		t.Fatalf("响应体泄漏密码: %s", set.Body.String())
	}

	status := gitCall(t, handleGitCredStatus, http.MethodGet, "")
	if status.Code != http.StatusOK {
		t.Fatalf("非仓库查凭据应 200, got %d (%s)", status.Code, status.Body.String())
	}
	stV := decodeJSONMap(t, status)
	if stV["configured"] != true || stV["isRepo"] != false || stV["username"] != "alice" {
		t.Fatalf("非仓库 cred-status 不对: %#v", stV)
	}
	if strings.Contains(status.Body.String(), "s3cr3t") {
		t.Fatalf("cred-status 泄漏密码: %s", status.Body.String())
	}

	cleared := gitCall(t, handleGitCredClear, http.MethodPost, "")
	if cleared.Code != http.StatusOK {
		t.Fatalf("非仓库清凭据应 200, got %d (%s)", cleared.Code, cleared.Body.String())
	}
	if v := decodeJSONMap(t, cleared); v["ok"] != true || v["note"] != "已清除（凭据本就只在内存中，不涉磁盘）" {
		t.Fatalf("clear 响应不对: %#v", v)
	}
	credMu.Lock()
	store := gitCredStore
	credMu.Unlock()
	if store != nil {
		t.Fatalf("清除后内存里不该有凭据: %#v", store)
	}
	after := decodeJSONMap(t, gitCall(t, handleGitCredStatus, http.MethodGet, ""))
	if after["configured"] != false || after["isRepo"] != false {
		t.Fatalf("清除后 cred-status 不对: %#v", after)
	}
}

// 方法守卫同样是三接口一致的口径：cred / cred-clear 只认 POST，cred-status 只认 GET，
// 非仓库态也一样（405 在最前）。
func TestHandleGitCredEndpoints_MethodGuardsInNonRepo(t *testing.T) {
	withGitRepo(t, false)
	cases := []struct {
		h      http.HandlerFunc
		method string
		want   string
	}{
		{handleGitCredSet, http.MethodGet, "POST only"},
		{handleGitCredStatus, http.MethodPost, "GET only"},
		{handleGitCredClear, http.MethodGet, "POST only"},
	}
	for _, c := range cases {
		rec := gitCall(t, c.h, c.method, "")
		if rec.Code != http.StatusMethodNotAllowed || errOf(t, rec) != c.want {
			t.Fatalf("状态码 = %d 文案 = %q, want 405 %q", rec.Code, errOf(t, rec), c.want)
		}
	}
}

// ---------------- handleGitCredClear ----------------

func TestHandleGitCredClear_MethodGuard(t *testing.T) {
	// 分支：非 POST → 405。
	rec := gitCall(t, handleGitCredClear, http.MethodGet, "")
	if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(errOf(t, rec), "POST only") {
		t.Fatalf("非 POST 应 405: %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandleGitCredClear_NilAndMemoryNotes(t *testing.T) {
	// 分支：无凭据（store==nil 短路）与内存手填凭据（FromEnv=false）→ 普通清除提示。
	cases := []struct {
		name  string
		store *gitCred
	}{
		{"本就无凭据", nil},
		{"内存手填凭据", &gitCred{Username: "alice", Password: "p"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withCredStore(t, c.store)
			rec := gitCall(t, handleGitCredClear, http.MethodPost, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d", rec.Code)
			}
			v := decodeJSONMap(t, rec)
			if v["ok"] != true || v["note"] != "已清除（凭据本就只在内存中，不涉磁盘）" {
				t.Fatalf("note 不对: %#v", v)
			}
			credMu.Lock()
			store := gitCredStore
			credMu.Unlock()
			if store != nil {
				t.Fatalf("清除后应无凭据: %#v", store)
			}
		})
	}
}

func TestHandleGitCredClear_FromEnvNote(t *testing.T) {
	// 分支：来自环境变量的凭据被清 → 提示需取消环境变量才能彻底移除。
	withCredStore(t, &gitCred{Username: "bot", Password: "p", FromEnv: true})
	rec := gitCall(t, handleGitCredClear, http.MethodPost, "")
	v := decodeJSONMap(t, rec)
	note, _ := v["note"].(string)
	if !strings.Contains(note, helperEnvUser) || !strings.Contains(note, helperEnvPass) {
		t.Fatalf("note 应提到环境变量: %q", note)
	}
	credMu.Lock()
	store := gitCredStore
	credMu.Unlock()
	if store != nil {
		t.Fatal("清除后应无凭据")
	}
}

// ---------------- handleGitRemotes ----------------

func TestHandleGitRemotes_NotRepo(t *testing.T) {
	// 分支：非仓库 → 200 空数组，不调 git。
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	rec := gitCall(t, handleGitRemotes, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if list, ok := decodeJSONMap(t, rec)["remotes"].([]any); !ok || len(list) != 0 {
		t.Fatalf("非仓库应返回空 remotes: %s", rec.Body.String())
	}
}

func TestHandleGitRemotes_ParseDedupAndRedact(t *testing.T) {
	// 分支：跳过 (push) 行 / 字段不足行 / 重名行；fetch 行的 URL 脱敏后返回。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	out := "origin\thttps://u:tok@github.com/a.git (fetch)\n" +
		"origin\thttps://u:tok@github.com/a.git (push)\n" +
		"origin\thttps://second@other/x (fetch)\n" +
		"lonelyline\n" +
		"up\tgit@ssh.example.com:b/repo.git (fetch)\n" +
		"up\tgit@ssh.example.com:b/repo.git (push)"
	m.Mock(runGit).Expects("remote", "-v").Returns(out, "", nil).Once()

	rec := gitCall(t, handleGitRemotes, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	list, _ := decodeJSONMap(t, rec)["remotes"].([]any)
	if len(list) != 2 {
		t.Fatalf("应只剩 2 条去重后的 fetch: %#v", list)
	}
	o, _ := list[0].(map[string]any)
	u, _ := list[1].(map[string]any)
	if o["name"] != "origin" || o["url"] != "https://***@github.com/a.git" {
		t.Fatalf("origin 条目不对（须脱敏且保留首个 fetch 行）: %#v", o)
	}
	if u["name"] != "up" || u["url"] != "git@ssh.example.com:b/repo.git" {
		t.Fatalf("无 :// 的 ssh 形式 URL 不该被改写: %#v", u)
	}
}

func TestHandleGitRemotes_EmptyOutput(t *testing.T) {
	// 分支：git remote -v 无输出 → remotes=[]。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("remote", "-v").Returns("", "", nil).Once()
	rec := gitCall(t, handleGitRemotes, http.MethodGet, "")
	if list, ok := decodeJSONMap(t, rec)["remotes"].([]any); !ok || len(list) != 0 {
		t.Fatalf("空输出应得空数组: %s", rec.Body.String())
	}
}

// ---------------- handleGitFetch ----------------

func TestHandleGitFetch_GuardBranches(t *testing.T) {
	// 分支：非 POST（含非仓库态）405 / 非仓库 400 / JSON 非法 400 / 远端名非法；均不调 runGitAuth。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{}`, http.StatusMethodNotAllowed, "POST only"},
		{"非仓库但方法正确", false, http.MethodPost, `{}`, http.StatusBadRequest, "不是 Git 仓库"},
		{"方法不符", true, http.MethodGet, `{}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `{"prune":`, http.StatusBadRequest, ""},
		{"远端名非法", true, http.MethodPost, `{"remote":"../evil"}`, http.StatusBadRequest, "远端名不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGitAuth).NotCalled()
			rec := gitCall(t, handleGitFetch, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
		})
	}
}

func TestHandleGitFetch_PruneAndRemoteSuccess(t *testing.T) {
	// 分支：prune=true + 合法远端 → fetch --prune origin（useAuth=true）。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").
		Returns(" * [new branch] main -> origin/main", "来自 github.com", nil).Once()

	rec := gitCall(t, handleGitFetch, http.MethodPost, `{"remote":"origin","prune":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["ok"] != true || v["output"] != "* [new branch] main -> origin/main\n来自 github.com" {
		t.Fatalf("响应不对: %#v", v)
	}
}

func TestHandleGitFetch_BlankRemoteRunError(t *testing.T) {
	// 分支：remote 为空白（跳过追加）+ prune 关 → 参数只有 fetch；
	// 网络类失败 → 502 + category=network，正文仍脱敏（旧实现一律 500）。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "fetch").
		Returns("", "fatal: unable to access https://u:tok@github.com/: Failed to connect to github.com port 443", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitFetch, http.MethodPost, `{"remote":"  "}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d, want 502 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "network" {
		t.Fatalf("category = %q, want network", cat)
	}
	if !strings.Contains(got, "https://***@github.com/") || strings.Contains(got, "tok@") {
		t.Fatalf("错误正文应脱敏: %q", got)
	}
}

// ---------------- handleGitPull ----------------

func TestHandleGitPull_GuardBranches(t *testing.T) {
	// 分支：非 POST（含非仓库态）405 / 非仓库 400 / JSON 非法 / 远端名非法（空串也算非法）/ 分支名非法。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{"remote":"origin"}`, http.StatusMethodNotAllowed, "POST only"},
		{"非仓库但方法正确", false, http.MethodPost, `{"remote":"origin"}`, http.StatusBadRequest, "不是 Git 仓库"},
		{"方法不符", true, http.MethodGet, `{"remote":"origin"}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `{"remote"`, http.StatusBadRequest, ""},
		{"远端名为空即非法", true, http.MethodPost, `{}`, http.StatusBadRequest, "远端名不合法"},
		{"分支名非法", true, http.MethodPost, `{"remote":"origin","branch":"a b"}`, http.StatusBadRequest, "分支名不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGitAuth).NotCalled()
			rec := gitCall(t, handleGitPull, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
		})
	}
}

func TestHandleGitPull_SuccessRebaseAndBranch(t *testing.T) {
	// 分支：rebase=true + 指定分支 → pull --rebase origin dev。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "pull", "--rebase", "origin", "dev").
		Returns("Already up to date.", "", nil).Once()

	rec := gitCall(t, handleGitPull, http.MethodPost, `{"remote":"origin","branch":"dev","rebase":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	if v := decodeJSONMap(t, rec); v["ok"] != true || v["output"] != "Already up to date." {
		t.Fatalf("响应不对: %#v", v)
	}
}

func TestHandleGitPull_RunErrorNoBranch(t *testing.T) {
	// 分支：不指定分支（跳过追加）；合并冲突文案已收进分类表的 conflict，
	// 所以是 409 而不是 500，正文照旧带 CONFLICT 摘要。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "pull", "origin").
		Returns("", "CONFLICT (content): Merge conflict in ch01.md", errors.New("exit status 1")).Once()

	rec := gitCall(t, handleGitPull, http.MethodPost, `{"remote":"origin"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "conflict" {
		t.Fatalf("category = %q, want conflict", cat)
	}
	if !strings.Contains(got, "CONFLICT") {
		t.Fatalf("错误正文不对: %q", got)
	}
}

// 分支：pull 的失败按分类表给状态码（非快进 → 409、认证 → 401）。
func TestHandleGitPull_RunErrorClassified(t *testing.T) {
	cases := []struct {
		name     string
		eerr     string
		wantCode int
		wantCat  string
	}{
		{"非快进", " ! [rejected]        main -> main (non-fast-forward)\nerror: failed to pull some refs from the remote", http.StatusConflict, "conflict"},
		{"认证失败", "fatal: Authentication failed for 'https://github.com/zhongjie/edit.git/'", http.StatusUnauthorized, "auth"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, true)
			m := gomocker.NewMocker(t)
			m.Mock(runGitAuth).Expects(true, "pull", "origin").Returns("", c.eerr, errors.New("exit status 1")).Once()

			rec := gitCall(t, handleGitPull, http.MethodPost, `{"remote":"origin"}`)
			if rec.Code != c.wantCode {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.wantCode, rec.Body.String())
			}
			if _, cat := gitErrOf(t, rec); cat != c.wantCat {
				t.Fatalf("category = %q, want %q", cat, c.wantCat)
			}
		})
	}
}

// ---------------- handleGitPush ----------------

func TestHandleGitPush_GuardBranches(t *testing.T) {
	// 分支：非 POST（含非仓库态）405 / 非仓库 400 / JSON 非法 / 远端名非法 / 分支名非法。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{"remote":"origin"}`, http.StatusMethodNotAllowed, "POST only"},
		{"非仓库但方法正确", false, http.MethodPost, `{"remote":"origin"}`, http.StatusBadRequest, "不是 Git 仓库"},
		{"方法不符", true, http.MethodGet, `{"remote":"origin"}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `{"remote":}`, http.StatusBadRequest, ""},
		{"远端名为空即非法", true, http.MethodPost, `{"remote":"  "}`, http.StatusBadRequest, "远端名不合法"},
		{"分支名非法", true, http.MethodPost, `{"remote":"origin","branch":".."}`, http.StatusBadRequest, "分支名不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGitAuth).NotCalled()
			rec := gitCall(t, handleGitPush, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
		})
	}
}

func TestHandleGitPush_SuccessSetUpstreamNoBranch(t *testing.T) {
	// 分支：setUpstream=true、无分支 → push --set-upstream origin。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "push", "--set-upstream", "origin").
		Returns("", "branch 'main' set up to track 'origin/main'.", nil).Once()

	rec := gitCall(t, handleGitPush, http.MethodPost, `{"remote":"origin","setUpstream":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	if v["ok"] != true || !strings.Contains(v["output"].(string), "set up to track") {
		t.Fatalf("响应不对: %#v", v)
	}
}

func TestHandleGitPush_SuccessWithBranch(t *testing.T) {
	// 分支：不 setUpstream、指定分支 → push origin dev。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "push", "origin", "dev").Returns("Everything up-to-date", "", nil).Once()

	rec := gitCall(t, handleGitPush, http.MethodPost, `{"remote":"origin","branch":" dev "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	if v := decodeJSONMap(t, rec); v["output"] != "Everything up-to-date" {
		t.Fatalf("响应不对: %#v", v)
	}
}

// 分支：push 失败按分类表给状态码（respondGitResult 错误分支）。
func TestHandleGitPush_RunError(t *testing.T) {
	cases := []struct {
		name     string
		eerr     string
		wantCode int
		wantCat  string
	}{
		{"服务端笼统拒绝（认不出）→ 500", "remote: error: denied", http.StatusInternalServerError, "unknown"},
		{"非快进 → 409", "To github.com:zhongjie/edit.git\n ! [rejected]        dev -> dev (non-fast-forward)", http.StatusConflict, "conflict"},
		{"写权限不足（认证类）→ 401", "remote: Invalid credentials\nfatal: Authentication failed for 'https://github.com/zhongjie/edit.git/'", http.StatusUnauthorized, "auth"},
		{"远端连不上 → 502", "fatal: could not resolve host: github.com", http.StatusBadGateway, "network"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, true)
			m := gomocker.NewMocker(t)
			m.Mock(runGitAuth).Expects(true, "push", "origin").Returns("", c.eerr, errors.New("exit status 1")).Once()

			rec := gitCall(t, handleGitPush, http.MethodPost, `{"remote":"origin"}`)
			if rec.Code != c.wantCode {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.wantCode, rec.Body.String())
			}
			got, cat := gitErrOf(t, rec)
			if cat != c.wantCat {
				t.Fatalf("category = %q, want %q", cat, got)
			}
		})
	}
}

// ---------------- handleGitLsRemote ----------------

func TestHandleGitLsRemote_GuardBranches(t *testing.T) {
	// 分支：非 POST（含非仓库态）405 / 非仓库 400 / JSON 非法 / 远端名非法。
	cases := []struct {
		name   string
		repo   bool
		method string
		body   string
		code   int
		msg    string
	}{
		{"非仓库且方法不符：方法守卫先赢", false, http.MethodGet, `{"remote":"origin"}`, http.StatusMethodNotAllowed, "POST only"},
		{"非仓库但方法正确", false, http.MethodPost, `{"remote":"origin"}`, http.StatusBadRequest, "不是 Git 仓库"},
		{"方法不符", true, http.MethodGet, `{"remote":"origin"}`, http.StatusMethodNotAllowed, "POST only"},
		{"JSON 非法", true, http.MethodPost, `{"remote":"o`, http.StatusBadRequest, ""},
		{"远端名非法", true, http.MethodPost, `{"remote":"-x"}`, http.StatusBadRequest, "远端名不合法"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withGitRepo(t, c.repo)
			m := gomocker.NewMocker(t)
			m.Mock(runGitAuth).NotCalled()
			rec := gitCall(t, handleGitLsRemote, c.method, c.body)
			if rec.Code != c.code {
				t.Fatalf("状态码 = %d, want %d (%s)", rec.Code, c.code, rec.Body.String())
			}
			if c.msg != "" && !strings.Contains(errOf(t, rec), c.msg) {
				t.Fatalf("错误信息应包含 %q: %q", c.msg, errOf(t, rec))
			}
		})
	}
}

func TestHandleGitLsRemote_RunErrorStderrOnly(t *testing.T) {
	// 分支：ls-remote 失败 → 401 + category=auth（认证类），正文只取脱敏后的 stderr，
	// stdout 噪声不外泄；令牌原文绝不出现。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "ls-remote", "--heads", "origin").
		Returns("部分输出不该出现", "fatal: Authentication failed for https://u:tok@github.com/", errors.New("exit status 128")).Once()

	rec := gitCall(t, handleGitLsRemote, http.MethodPost, `{"remote":"origin"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}
	got, cat := gitErrOf(t, rec)
	if cat != "auth" {
		t.Fatalf("category = %q, want auth", cat)
	}
	if !strings.Contains(got, "Authentication failed") || !strings.Contains(got, "https://***@") {
		t.Fatalf("正文应含脱敏后的 stderr: %q", got)
	}
	if strings.Contains(got, "不该出现") || strings.Contains(got, "tok@") {
		t.Fatalf("正文不该混入 stdout 或不脱敏: %q", got)
	}
}

func TestHandleGitLsRemote_SuccessParseRefs(t *testing.T) {
	// 分支：输出含 2 字段行（refs/heads/ 前缀剥离、其它 ref 原样）、空行与单字段行（跳过）。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	out := "abc refs/heads/main\n\nxyz refs/tags/v1\nlonely\nqwe refs/heads/feat/x"
	m.Mock(runGitAuth).Expects(true, "ls-remote", "--heads", "origin").Returns(out, "", nil).Once()

	rec := gitCall(t, handleGitLsRemote, http.MethodPost, `{"remote":"origin"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d (%s)", rec.Code, rec.Body.String())
	}
	v := decodeJSONMap(t, rec)
	list, _ := v["branches"].([]any)
	want := []string{"main", "refs/tags/v1", "feat/x"}
	if len(list) != len(want) {
		t.Fatalf("branches = %v, want %v", list, want)
	}
	for i, s := range want {
		if list[i] != s {
			t.Fatalf("branches[%d] = %v, want %s", i, list[i], s)
		}
	}
}

func TestHandleGitLsRemote_CapsAt200Branches(t *testing.T) {
	// 分支：分支数达到 200 时 break，多余行不再进入结果。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	var sb strings.Builder
	sb.WriteString("junkline\n\n") // 顺带覆盖 len(parts)!=2 的跳过
	for i := 0; i < 201; i++ {
		fmt.Fprintf(&sb, "sha%03d refs/heads/b%03d\n", i, i)
	}
	m.Mock(runGitAuth).Expects(true, "ls-remote", "--heads", "origin").Returns(sb.String(), "", nil).Once()

	rec := gitCall(t, handleGitLsRemote, http.MethodPost, `{"remote":"origin"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	list, _ := v["branches"].([]any)
	if len(list) != 200 {
		t.Fatalf("branches 应截到 200, got %d", len(list))
	}
	if list[0] != "b000" || list[199] != "b199" {
		t.Fatalf("首尾不对: %v / %v", list[0], list[199])
	}
}

// ---------------- safe.directory：容器里「可疑所有权」的补救 ----------------

func TestSafeDirArgs(t *testing.T) {
	withRootDir(t, "/opt/data")
	if got := safeDirArgs(""); !reflect.DeepEqual(got, []string{"-c", "safe.directory=/opt/data"}) {
		t.Errorf("默认只该带稿件根自己: %v", got)
	}
	if got := safeDirArgs("/opt/data"); !reflect.DeepEqual(got, []string{"-c", "safe.directory=/opt/data"}) {
		t.Errorf("extra 与 rootDir 相同时不该重复一条: %v", got)
	}
	if got := safeDirArgs("/opt/data/books"); !reflect.DeepEqual(got, []string{
		"-c", "safe.directory=/opt/data", "-c", "safe.directory=/opt/data/books",
	}) {
		t.Errorf("extra 应当追加一条: %v", got)
	}
}

func TestDubiousOwnershipPath(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"NAS 上的实际文案", "fatal: detected dubious ownership in repository at '/opt/data'\n" +
			"To add an exception for this directory, call:\n\n\tgit config --global --add safe.directory /opt/data", "/opt/data"},
		{"大小写混着写", "fatal: Detected Dubious Ownership in repository at '/srv/books'", "/srv/books"},
		{"别的错误不算", "fatal: not a git repository (or any of the parent directories): .git", ""},
		{"缺右引号", "fatal: detected dubious ownership in repository at '/opt/data", ""},
		{"引号里是空的", "fatal: detected dubious ownership in repository at ''", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := dubiousOwnershipPath(c.in); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// 测：git 抱怨「可疑所有权」时，按它自己给出的路径补一条白名单再试一次。
// 场景就是 -root 位于某个仓库的子目录：git 报的是上层那个工作树根，只白名单 rootDir 不够。
// 这里打桩 runGitCmd（真正拼参数与执行那一层），断的是「重试时多带了哪条白名单」。
func TestRunGitAuth_RetriesOnceWithThePathGitNamed(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)
	const gitNamed = "/opt/data/books"

	m := gomocker.NewMocker(t)
	m.Mock(runGitCmd).
		Expects(false, "", "rev-parse", "--is-inside-work-tree").
		Returns("", "fatal: detected dubious ownership in repository at '"+gitNamed+"'", errors.New("exit status 128")).
		Once()
	m.Mock(runGitCmd).
		Expects(false, gitNamed, "rev-parse", "--is-inside-work-tree").
		Returns("true\n", "", nil).
		Once()

	out, eerr, err := runGit("rev-parse", "--is-inside-work-tree")
	if err != nil {
		t.Fatalf("重试（多一条白名单）之后应当成功: err=%v eerr=%q", err, eerr)
	}
	if out != "true\n" || eerr != "" {
		t.Errorf("应返回重试那次的结果: out=%q eerr=%q", out, eerr)
	}
}

// 测：别的失败不重试；「可疑所有权」但 git 点的就是 rootDir 自己时也不重试
// （第一次已经带过这条白名单，再试一遍只会原地打转）。
func TestRunGitAuth_OtherFailuresAreNotRetried(t *testing.T) {
	cases := []struct {
		name string
		text func(root string) string
	}{
		{"普通失败", func(string) string { return "fatal: not a git repository (or any of the parent directories): .git" }},
		{"可疑所有权但说的就是自己", func(root string) string {
			return "fatal: detected dubious ownership in repository at '" + root + "'"
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			withRootDir(t, root)
			calls := 0
			m := gomocker.NewMocker(t)
			m.Mock(runGitCmd).
				Expects(false, "", "status", "--porcelain").
				Returns("", c.text(root), errors.New("exit status 128")).
				SideEffects(gomocker.GeneralSideEffect(0, func() { calls++ })).
				Once()

			_, eerr, err := runGit("status", "--porcelain")
			if err == nil {
				t.Fatal("失败应原样返回")
			}
			if calls != 1 {
				t.Fatalf("不该重试，实际调用 %d 次", calls)
			}
			if !strings.Contains(eerr, "fatal:") {
				t.Errorf("stderr 应原样带回: %q", eerr)
			}
		})
	}
}
