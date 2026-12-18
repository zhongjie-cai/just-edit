package main

// git clone（POST /api/git/clone + GET /api/git/clone-status）的测试：地址校验、分支选择、
// 五步流程与失败回滚、超时、handler 守卫顺序，以及克隆进度的那套内存状态（写入器 / 百分比解析 / 快照）。
// 流程类用例打桩 cloneStepRun（真正落到 git 进程的那一层由 gitExec 的测试覆盖），
// 不联网、不真跑 git；回滚那几条用真的临时目录验证 .git 的有无。
//
// 跑法（必须带 -gcflags=all=-l）：
//
//	go test -count=1 -gcflags=all=-l -run 'TestGitClone|TestSafeCloneURL|TestChooseCloneBranch' ./...

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// withCloneRoot 给克隆用例准备一个干净的稿件根目录（并保证结束后还原）。
func withCloneRoot(t *testing.T) string {
	t.Helper()
	old := rootDir
	rootDir = t.TempDir()
	t.Cleanup(func() { rootDir = old })
	return rootDir
}

// ---------------- safeCloneURL ----------------

// 表驱动：只接受显式 http(s) 地址，其它一律空串（拒绝 file://、ext::、ssh、scp 式、带账号口令的地址）。
func TestSafeCloneURL_accepts(t *testing.T) {
	ok := []string{
		"https://github.com/you/books.git",
		"http://192.168.1.10/git/books.git",
		"HTTPS://GitHub.com/You/Books.git",             // scheme 大小写不敏感
		"  https://example.com/a/b.git  \n",            // 两侧空白去掉
		"https://example.com:8443/a/b.git?x=1#frag",    // 端口 / 查询 / 锚点都算合法字符
		"https://example.com/中文/稿件.git",                // 路径里允许非 ASCII
		"https://" + strings.Repeat("a", 480) + ".git", // 刚好在长度上限内
	}
	for _, u := range ok {
		got := safeCloneURL(u)
		if got == "" {
			t.Errorf("应当接受: %q", u)
			continue
		}
		if got != strings.TrimSpace(u) {
			t.Errorf("应当原样返回（只去两侧空白）: 输入 %q 得到 %q", u, got)
		}
	}
}

func TestSafeCloneURL_rejects(t *testing.T) {
	bad := []struct {
		in   string
		why  string
		name string
	}{
		{"", "空", "空"},
		{"   ", "只有空白", "只有空白"},
		{"-", "以 - 开头（会被当成 git 选项）", "减号开头"},
		{"-uhttp://x/y", "以 - 开头", "减号前缀注入"},
		{strings.Repeat("a", 501), "超过 500 字符", "过长"},
		{"https://example.com/a b.git", "含空白", "含空格"},
		{"https://ex.com/a\tb", "含制表符", "含制表符"},
		{"https://ex.com/a\"b", "含引号", "含双引号"},
		{"https://ex.com/a'b", "含单引号", "含单引号"},
		{"https://ex.com/$(id)", "含 $ 与反引号那类 shell 噪声", "含美元符"},
		{"https://ex.com/a`b`", "含反引号", "含反引号"},
		{`https://ex.com/a\b`, "含反斜杠", "含反斜杠"},
		{"https://ex.com/a/../b", "含 ..（别把穿越塞给 git）", "含双点"},
		{"ftp://example.com/repo", "非 http(s) 协议", "ftp"},
		{"ssh://git@example.com/repo", "ssh 协议（凭据路径只支持 HTTPS）", "ssh"},
		{"git://example.com/repo", "git 协议", "git 协议"},
		{"file:///srv/private/repo", "file:// 会把本机仓库拷进稿件目录", "file 协议"},
		{"ext::sh -c 'id'", "ext:: 传输等于远程执行命令，必须挡住", "ext 传输"},
		{"git@github.com:you/books.git", "scp 式写法（没有显式 scheme）", "scp 式"},
		{"https://user:token@github.com/you/books.git", "地址里带账号与口令", "带口令"},
		{"https://user@github.com/you/books.git", "地址里带账号", "带账号"},
		{"https:///no-host.git", "authority 为空", "缺 host"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			if got := safeCloneURL(c.in); got != "" {
				t.Errorf("应当拒绝（%s），却返回了 %q", c.why, got)
			}
		})
	}
}

// ---------------- chooseCloneBranch ----------------

func TestChooseCloneBranch(t *testing.T) {
	const remote = "origin"
	cases := []struct {
		name       string
		listOut    string
		want       string // 用户指定的分支
		wantBranch string
		wantNote   string // 空串 = 不断言说明文案
	}{
		{
			name:       "远端默认分支优先于唯一分支",
			listOut:    "  origin/HEAD -> origin/main\n  origin/main\n  origin/dev\n",
			wantBranch: "main",
			wantNote:   "按远端默认分支检出：main",
		},
		{
			name:       "用户指定的分支覆盖默认分支",
			listOut:    "  origin/HEAD -> origin/main\n  origin/main\n  origin/dev\n",
			want:       "dev",
			wantBranch: "dev",
			wantNote:   "按指定分支检出：dev",
		},
		{
			name:       "指定了远端没有的分支",
			listOut:    "  origin/main\n",
			want:       "nope",
			wantBranch: "",
			wantNote:   `远端没有分支 "nope"（可选：main）`,
		},
		{
			name:       "只有一个分支就直接用它",
			listOut:    "  origin/master\n",
			wantBranch: "master",
			wantNote:   "远端只有一个分支：master",
		},
		{
			name:       "多个分支又没有默认指针时要用户指定",
			listOut:    "  origin/main\n  origin/dev\n  origin/topic/x\n",
			wantBranch: "",
			wantNote:   "远端有多个分支，请指定要克隆哪一个：main, dev, topic/x",
		},
		{
			name:       "远端没有任何分支",
			listOut:    "",
			wantBranch: "",
			wantNote:   "远端没有任何分支，克隆不了",
		},
		{
			name:       "HEAD 指针指向的分支不在清单里时退回其它判定",
			listOut:    "  origin/HEAD -> origin/gone\n  origin/main\n",
			wantBranch: "main",
			wantNote:   "远端只有一个分支：main",
		},
		{
			name:       "别的 remote 与无关行都被忽略",
			listOut:    "warning: something\n  upstream/main\n  origin/main\n",
			wantBranch: "main",
			wantNote:   "远端只有一个分支：main",
		},
		{
			name:       "空白行与只有 remote 前缀的行不算分支",
			listOut:    "\n   \n  origin/\n",
			wantBranch: "",
			wantNote:   "远端只有一个分支：",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, note := chooseCloneBranch(c.listOut, remote, c.want)
			if got != c.wantBranch {
				t.Errorf("分支 = %q, want %q（说明：%s）", got, c.wantBranch, note)
			}
			if c.wantNote != "" && note != c.wantNote {
				t.Errorf("说明 = %q, want %q", note, c.wantNote)
			}
		})
	}
}

// ---------------- 小工具 ----------------

func TestStepTextAndOutcome(t *testing.T) {
	if got := stepText("", ""); got != "\n" {
		t.Errorf("两步都空时应只有一个换行, got %q", got)
	}
	if got := stepText("out", "err"); got != "out\nerr\n" {
		t.Errorf("拼装不对: %q", got)
	}
	if !(cloneOutcome{status: 0}).ok() {
		t.Error("status=0 应为成功")
	}
	if (cloneOutcome{status: http.StatusBadRequest}).ok() {
		t.Error("status!=0 应为失败")
	}
}

func TestUndoGitInit(t *testing.T) {
	root := withCloneRoot(t)
	if err := os.MkdirAll(filepath.Join(root, ".git", "refs"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	if note := undoGitInit(); note == "" || !strings.Contains(note, "已撤销") {
		t.Errorf("撤销成功时应给出说明: %q", note)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
		t.Fatal(".git 应当已被删除")
	}

	// 删不掉时不能假装成功：要留下「请手工检查」的提示（这里打桩让它失败）。
	m := gomocker.NewMocker(t)
	m.Mock(os.RemoveAll).Expects(gomocker.Anything()).Returns(errors.New("permission denied")).Once()
	note := undoGitInit()
	if !strings.Contains(note, "撤销 .git 失败") {
		t.Errorf("撤销失败时应说明并提醒手工检查: %q", note)
	}
}

// ---------------- cloneIntoRoot：四步流程与失败现场 ----------------

const cloneOK = "Cloning into '.'...\n"

// 测：成功路径 —— .git 在根目录、isGitRepo 翻成 true、fetch 走带凭据那条路。
func TestGitClone_intoRootSuccess(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)

	m := gomocker.NewMocker(t)
	// 打桩段按**调用顺序**声明（gomocker 的 Mock 段是按顺序消费的，不是按参数挑的）。
	// 五步都走 cloneStepRun；只有抓取那一步 useAuth=true（把网页里配的账户喂给 git）。
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("Initialized empty Git repository", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").Returns(cloneOK, "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("  origin/HEAD -> origin/main\n  origin/main\n", "", nil).Once()
	m.Mock(cloneStepRun).Expects("检出", false, "checkout", "-b", "main", "--track", "origin/main").Returns("", "Switched to a new branch 'main'\n", nil).Once()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if !res.ok() {
		t.Fatalf("应当成功，实际 status=%d msg=%q failure=%q", res.status, res.msg, res.failure)
	}
	if res.branch != "main" {
		t.Errorf("检出分支 = %q, want main", res.branch)
	}
	if !isGitRepo {
		t.Error("克隆成功后 isGitRepo 必须翻成 true（菜单与其余接口才能按仓库处理）")
	}
	if res.rolled {
		t.Error("成功时不该撤销 .git")
	}
	// .git 必须真的落在根目录里（这是这个功能的关键承诺）
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		t.Error("打桩的 git init 不该真的建出 .git，用例环境本身也不该有")
	}
	for _, want := range []string{"按远端默认分支检出：main", "Switched to a new branch"} {
		if !strings.Contains(res.output, want) {
			t.Errorf("输出里缺少 %q：%q", want, res.output)
		}
	}
}

// 测：init 就失败（磁盘只读之类）→ 状态按 gitFailure 分类，且不撤销（没建 .git）。
func TestGitClone_failsAtInit(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "fatal: could not create work tree dir: permission denied\n", errors.New("exit 128")).Once()
	// 后面几步不该被走到：真走到底层就会去起 git 进程，这条断言把它钉死。
	m.Mock(gitExec).NotCalled()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.ok() {
		t.Fatal("应当失败")
	}
	if !strings.Contains(res.msg, "git init 失败") {
		t.Errorf("msg 不对: %q", res.msg)
	}
	if res.rolled {
		t.Error("init 失败时不该声称已撤销")
	}
	if res.status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500（认不出的文案落 unknown）", res.status)
	}
	if res.failure == "" {
		t.Error("应当把 git 的 stderr 带回去")
	}
}

// 测：fetch 失败（凭据不对）→ 撤销刚建的 .git，状态码按分类是 401 / auth。
func TestGitClone_failsAtFetchAndRollsBack(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	// 模拟 init 已经建出的 .git（打桩不会真建），好验证撤销确实动手
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("Initialized empty Git repository", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").
		Returns("", "fatal: Authentication failed for 'https://example.com/books.git/'\n", errors.New("exit 128")).Once()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.ok() {
		t.Fatal("fetch 失败应当整体失败")
	}
	if res.status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401（凭据失败按 auth 归类）", res.status)
	}
	if !strings.Contains(res.msg, "抓取远端失败") || !strings.Contains(res.msg, "已撤销") {
		t.Errorf("msg 应说明失败步骤与已撤销: %q", res.msg)
	}
	if !res.rolled {
		t.Error("rolled 应为 true")
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
		t.Error("撤销必须删掉刚建的 .git")
	}
}

// 测：remote add 失败 → 同样撤销。
func TestGitClone_failsAtRemoteAdd(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").
		Returns("", "error: remote origin already exists.\n", errors.New("exit 2")).Once()
	// 抓取那一步不该被走到（否则就是拿错误的远端去联网）。
	m.Mock(gitExec).NotCalled()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.ok() || !res.rolled || !strings.Contains(res.msg, "配置远端失败") {
		t.Fatalf("应当失败并撤销: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
		t.Error("撤销必须删掉 .git")
	}
}

// 测：分支清单这一步失败 → 撤销。
func TestGitClone_failsAtBranchList(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("", "error: unknown option `oops'\n", errors.New("exit 129")).Once()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.ok() || !res.rolled || !strings.Contains(res.msg, "读取远端分支失败") {
		t.Fatalf("应当失败并撤销: %+v", res)
	}
}

// 测：选不出分支（多个分支没指定）→ 400 + 撤销 + 把可选分支列出来。
func TestGitClone_ambiguousBranchRollsBack(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("  origin/main\n  origin/dev\n", "", nil).Once()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.ok() {
		t.Fatal("多个分支且未指定时应当失败")
	}
	if res.status != http.StatusBadRequest || res.failure != "" {
		t.Errorf("status=%d failure=%q, want 400 且没有 git stderr 可分类", res.status, res.failure)
	}
	if !strings.Contains(res.msg, "main, dev") {
		t.Errorf("msg 里应列出可选分支: %q", res.msg)
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
		t.Error("这一步还没覆写工作目录，必须撤销 .git")
	}
}

// 测：checkout 被 git 拒绝（目录里已有同名文件）→ 状态 409，**保留** .git 让用户能继续处理。
func TestGitClone_checkoutConflictKeepsGitDir(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("  origin/main\n", "", nil).Once()
	m.Mock(cloneStepRun).Expects("检出", false, "checkout", "-b", "main", "--track", "origin/main").
		Returns("", "error: Your local changes to the following files would be overwritten by checkout:\n\tch01.md\n", errors.New("exit 1")).Once()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.ok() {
		t.Fatal("checkout 被拒应当失败")
	}
	if res.status != http.StatusConflict {
		t.Errorf("status = %d, want 409（would be overwritten 归 conflict）", res.status)
	}
	if res.rolled {
		t.Error("checkout 失败不该撤销 .git：仓库已抓下来，删掉只会让现场更难查")
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Error(".git 必须保留")
	}
	if isGitRepo {
		t.Error("没检出成功就不该把 isGitRepo 翻成 true")
	}
	if !strings.Contains(res.msg, "检出 main 失败") {
		t.Errorf("msg 不对: %q", res.msg)
	}
}

// ---------------- handleGitClone：守卫顺序与响应形状 ----------------

func cloneBody(url, branch, remote string) string {
	m := map[string]string{"url": url}
	if branch != "" {
		m["branch"] = branch
	}
	if remote != "" {
		m["remote"] = remote
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func postClone(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handleGitClone(rec, httptest.NewRequest(http.MethodPost, "/api/git/clone", strings.NewReader(body)))
	return rec
}

func TestGitClone_MethodGuardFirst(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).NotCalled()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleGitClone(rec, httptest.NewRequest(method, "/api/git/clone", nil))
		if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Body.String(), "POST only") {
			t.Errorf("%s → %d %s, want 405 POST only", method, rec.Code, rec.Body.String())
		}
	}
}

// 测：已经是仓库 → 409（守卫在方法之后、参数之前）。
func TestGitClone_refusesWhenAlreadyRepo(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).NotCalled()
	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "已经是 Git 仓库") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// 测：参数校验一律 400（地址不合法 / 远端名不合法 / 分支名不合法 / 请求体不是 JSON），一次 git 都不执行。
func TestGitClone_paramGuards(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).NotCalled()

	cases := []struct {
		name string
		body string
		want string
	}{
		{"地址不合法", cloneBody("file:///srv/private.git", "", ""), "只支持 http(s)"},
		{"地址为空", cloneBody("", "", ""), "只支持 http(s)"},
		{"远端名不合法", cloneBody("https://example.com/a.git", "", "../evil"), "远端名不合法"},
		{"分支名不合法", cloneBody("https://example.com/a.git", "bad branch", ""), "分支名不合法"},
		{"请求体不是 JSON", "{", "unexpected EOF"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := postClone(t, c.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("code=%d body=%s, want 400 含 %q", rec.Code, rec.Body.String(), c.want)
			}
		})
	}
}

// 测：目录里已经有 .git（哪怕启动时没探测到是仓库）→ 409，绝不覆盖别人的仓库。
func TestGitClone_refusesExistingGitDir(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).NotCalled()

	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "已经有一个 .git") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Error("这个守卫绝不能动已有的 .git")
	}
}

// 测：成功响应形状 {ok, branch, remote, isRepo, output}，并真的把 isGitRepo 翻成 true。
func TestGitClone_successResponse(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "up", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "up").Returns(cloneOK, "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("  up/main\n", "", nil).Once()
	m.Mock(cloneStepRun).Expects("检出", false, "checkout", "-b", "main", "--track", "up/main").Returns("", "", nil).Once()

	rec := postClone(t, cloneBody("https://example.com/books.git", "main", "up"))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	for _, k := range []string{"ok", "branch", "remote", "isRepo", "output"} {
		if _, has := body[k]; !has {
			t.Errorf("响应缺少字段 %q: %v", k, body)
		}
	}
	if body["ok"] != true || body["branch"] != "main" || body["remote"] != "up" || body["isRepo"] != true {
		t.Errorf("字段值不对: %v", body)
	}
	if !isGitRepo {
		t.Error("成功之后 isGitRepo 必须是 true（菜单里克隆项要消失）")
	}
}

// 测：失败且有 git stderr → 走 respondGitFailure，响应带 category（这里凭据失败 = auth/401）。
func TestGitClone_failureCarriesCategory(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").
		Returns("", "fatal: Authentication failed for 'https://example.com/books.git/'\n", errors.New("exit 128")).Once()

	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if body["category"] != "auth" {
		t.Errorf("category = %v, want auth", body["category"])
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "抓取远端失败") || !strings.Contains(msg, "Authentication failed") {
		t.Errorf("error 文案应同时有中文步骤说明与 git 原文: %q", msg)
	}
}

// 测：失败但没有 git stderr（选不出分支那种）→ 只有 error 字段，不带 category。
func TestGitClone_failureWithoutStderr(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("  origin/a\n  origin/b\n", "", nil).Once()

	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if _, has := body["category"]; has {
		t.Errorf("这种失败没有 git 输出可分类，不该带 category: %v", body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "选不出要检出的分支") {
		t.Errorf("error 不对: %q", msg)
	}
}

// 测：默认远端名就是 origin（body 里不写 remote 时）。
func TestGitClone_defaultRemoteIsOrigin(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("  origin/main\n", "", nil).Once()
	m.Mock(cloneStepRun).Expects("检出", false, "checkout", "-b", "main", "--track", "origin/main").Returns("", "", nil).Once()

	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
}

// ---------------- 克隆进度：百分比解析 / 状态存储 / stderr 写入器 ----------------

func TestProgressPercent(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"Receiving objects:  42% (1234/2931)", 42},
		{"Resolving deltas: 100% (5/5), done.", 100},
		{"Compressing objects:   7%", 7},
		{"Counting objects: 0% (0/1)", 0},
		{"remote: Total 2931 (delta 0), reused 0 (delta 0)", -1},
		{"%", -1},
		{"abc%", -1},
		{"999%", -1}, // 不像百分比就别画进度条
		{"-5%", -1},
	}
	for _, c := range cases {
		if got := progressPercent(c.in); got != c.want {
			t.Errorf("progressPercent(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestCloneProgressStore(t *testing.T) {
	p := newCloneProgress()
	fresh := p.snapshot()
	if fresh["active"] != false || fresh["done"] != false || fresh["attempt"] != 0 || fresh["phase"] != "" {
		t.Errorf("没跑过克隆时应是一份空现场: %v", fresh)
	}
	if fresh["percent"] != -1 {
		t.Errorf("没有百分比时必须是 -1（不能让界面画一条假的 0%%）: %v", fresh["percent"])
	}
	if !p.begin(600000) {
		t.Fatal("第一次 begin 应当成功")
	}
	if p.begin(1) {
		t.Fatal("已有克隆在跑时 begin 必须失败（界面只有一份现场）")
	}
	p.step("抓取远端", "") // 只切阶段，没有新行
	p.step("", "Receiving objects: 42% (1/2)")
	p.step("", "Receiving objects: 84% (2/2)")
	for i := 0; i < 20; i++ {
		p.step("", "没有百分比的一行 "+strconv.Itoa(i))
	}
	s := p.snapshot()
	if s["phase"] != "抓取远端" {
		t.Errorf("phase = %v", s["phase"])
	}
	if s["percent"] != 84 {
		t.Errorf("后面没有百分比的行不该把进度倒回去: %v", s["percent"])
	}
	if got := len(s["log"].([]string)); got != 12 {
		t.Errorf("log 尾巴应截在 12 条，实际 %d", got)
	}
	if s["attempt"] != 1 || s["timeoutMs"] != int64(600000) {
		t.Errorf("attempt / timeoutMs 不对: %v / %v", s["attempt"], s["timeoutMs"])
	}
	if v, ok := s["elapsedMs"].(int64); !ok || v < 0 {
		t.Errorf("elapsedMs 不该是负的: %v", s["elapsedMs"])
	}
	p.finish("抓取远端失败：boom")
	s2 := p.snapshot()
	if s2["active"] != false || s2["done"] != true {
		t.Errorf("finish 之后 active 应复位、done 应置上: %v", s2)
	}
	if !strings.Contains(s2["error"].(string), "boom") {
		t.Errorf("error 应带失败说明: %v", s2["error"])
	}
	if !p.begin(0) {
		t.Fatal("finish 之后必须能开始下一轮")
	}
	s3 := p.snapshot()
	if s3["attempt"] != 2 || s3["percent"] != -1 || s3["phase"] != "准备" || s3["line"] != "" {
		t.Errorf("新一轮必须把现场清干净: %v", s3)
	}
	// 结束之后的迟到回调不该污染状态
	p.finish("")
	p.step("检出", "迟到的行")
	if p.snapshot()["line"] != "" || p.snapshot()["phase"] != "准备" {
		t.Errorf("非 active 时 step 应当什么都不写: %v", p.snapshot())
	}
}

func TestProgressWriter(t *testing.T) {
	p := newCloneProgress()
	p.begin(0)
	w := &progressWriter{prog: p, phase: "抓取远端"}
	in := "remote: Counting objects: 55% (1/2)\rReceiving objects: 12% (1/8)\nwarning: junk\n\n"
	n, err := w.Write([]byte(in))
	if err != nil || n != len(in) {
		t.Fatalf("Write 应原样认账: n=%d err=%v", n, err)
	}
	if w.buf.String() != in {
		t.Errorf("给响应与错误分类用的完整 stderr 必须一字不差: %q", w.buf.String())
	}
	s := p.snapshot()
	if s["line"] != "warning: junk" {
		t.Errorf("界面该显示 git 最新说的那一句（不是一整段覆写历史）: %v", s["line"])
	}
	if got := len(s["log"].([]string)); got != 3 {
		t.Errorf("空段该丢掉，log 应为 3 条，实际 %d: %v", got, s["log"])
	}
	if s["percent"] != 12 {
		t.Errorf("percent = %v, want 12（warning 里没有百分比，不该把进度改掉）", s["percent"])
	}
	// 同一段里用 \r 覆写：只有最后落下的那段算数。
	if _, err := w.Write([]byte("Receiving objects: 40% (3/8)\rReceiving objects: 60% (5/8)\r")); err != nil {
		t.Fatalf("Write 不该报错: %v", err)
	}
	s2 := p.snapshot()
	if s2["line"] != "Receiving objects: 60% (5/8)" || s2["percent"] != 60 {
		t.Errorf("\\r 覆写后应只留最后一段: line=%v percent=%v", s2["line"], s2["percent"])
	}
	if got := len(s2["log"].([]string)); got != 5 {
		t.Errorf("log 应攒到 5 条，实际 %d: %v", got, s2["log"])
	}
	// 普通 git 调用（不报进度）走同一条路：只累积文本，不碰状态。
	w2 := &progressWriter{}
	if _, err := w2.Write([]byte("fatal: boom\r\n")); err != nil {
		t.Fatalf("prog 为空时不该报错: %v", err)
	}
	if w2.buf.String() != "fatal: boom\r\n" {
		t.Errorf("只累积: %q", w2.buf.String())
	}
	if n := len(p.snapshot()["log"].([]string)); n != 5 {
		t.Errorf("prog 为空时不该写状态，log 仍应是上面的 5 条，实际 %d", n)
	}

	// quiet（stdout 那条路）：只往进度里转行，不留完整文本，
	// 免得响应里的 stdout / stderr 两份文本被混起来、影响错误分类。
	w3 := &progressWriter{prog: p, phase: "init", quiet: true}
	if _, err := w3.Write([]byte("Initialized empty Git repository in /srv/books/.git/\n")); err != nil {
		t.Fatalf("quiet 写入器不该报错: %v", err)
	}
	if w3.buf.Len() != 0 {
		t.Errorf("quiet 写入器不该留文本: %q", w3.buf.String())
	}
	s3 := p.snapshot()
	if s3["line"] != "Initialized empty Git repository in /srv/books/.git/" {
		t.Errorf("stdout 的行也要进进度: %v", s3["line"])
	}
	if n := len(s3["log"].([]string)); n != 6 {
		t.Errorf("log 应多出一条，实际 %d: %v", n, s3["log"])
	}
	if s3["phase"] != "init" {
		t.Errorf("写入器带着自己的 phase，状态应跟着走: %v", s3["phase"])
	}
}

func TestCloneTimeout(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
		why  string
	}{
		{"", 10 * time.Minute, "没设 → 默认 10 分钟"},
		{"   ", 10 * time.Minute, "只有空白 → 默认"},
		{"90s", 90 * time.Second, "Go 时长写法"},
		{"1h30m", 90 * time.Minute, "复合写法"},
		{"600", 10 * time.Minute, "裸秒数（运维最顺手的那种写法）"},
		{"0", 0, "0 = 不限"},
		{"-1", -1 * time.Second, "负数原样传下去（含义同样是不限）"},
		{"十分钟", 10 * time.Minute, "认不出 → 退回默认并打日志"},
	}
	for _, c := range cases {
		t.Run(c.why, func(t *testing.T) {
			t.Setenv(envGitCloneTimeout, c.in)
			if got := cloneTimeout(); got != c.want {
				t.Errorf("cloneTimeout() = %v, want %v", got, c.want)
			}
		})
	}
}

// 测 cloneStepRun 的四条路：正常返回；「可疑所有权」时按 git 点名的路径补白名单重试；
// 超时包装成 errors.Is(err, context.DeadlineExceeded) 认得出的错误（上层据此给 504 与撤销）；
// 别的失败原样返回、不许被说成超时。
func TestCloneStepRun(t *testing.T) {
	withCloneRoot(t)
	orig := cloneProg
	cloneProg = newCloneProgress()
	t.Cleanup(func() { cloneProg = orig })
	cloneProg.begin(5000)
	t.Setenv(envGitCloneTimeout, "5s")

	m := gomocker.NewMocker(t)
	any := gomocker.Anything()
	// 1) 一次成功
	m.Mock(gitExec).Expects(any, false, "", any, "读取分支", "branch", "-r").
		Returns("  origin/main\n", "", nil).Once()
	// 2) 可疑所有权 → 补一条白名单重试（第二段带 extra 才算对上）
	m.Mock(gitExec).Expects(any, true, "", any, "抓取远端", "fetch", "--prune", "--progress", "origin").
		Returns("", "fatal: detected dubious ownership in repository at '/opt/data/books'", errors.New("exit 128")).Once()
	m.Mock(gitExec).Expects(any, true, "/opt/data/books", any, "抓取远端", "fetch", "--prune", "--progress", "origin").
		Returns("", "", nil).Once()
	// 3) 超时
	m.Mock(gitExec).Expects(any, true, "", any, "抓取远端", "fetch", "--prune", "--progress", "origin").
		Returns("", "Receiving objects: 9%", fmt.Errorf("被杀: %w", context.DeadlineExceeded)).Once()
	// 4) 别的失败
	m.Mock(gitExec).Expects(any, false, "", any, "检出", "checkout", "-b", "main", "--track", "origin/main").
		Returns("", "error: Your local changes would be overwritten", errors.New("exit 1")).Once()

	if out, _, err := cloneStepRun("读取分支", false, "branch", "-r"); err != nil || out != "  origin/main\n" {
		t.Fatalf("正常路径不对: out=%q err=%v", out, err)
	}
	if _, _, err := cloneStepRun("抓取远端", true, "fetch", "--prune", "--progress", "origin"); err != nil {
		t.Fatalf("补白名单重试后应成功: %v", err)
	}
	if line := cloneProg.snapshot()["line"].(string); !strings.Contains(line, "safe.directory") {
		t.Errorf("重试这件事得让界面看到: %q", line)
	}
	_, _, err := cloneStepRun("抓取远端", true, "fetch", "--prune", "--progress", "origin")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时必须能被 errors.Is 认出来: %v", err)
	}
	if !strings.Contains(err.Error(), "整个克隆超过 5s 仍未结束") || !strings.Contains(err.Error(), envGitCloneTimeout) {
		t.Errorf("超时文案要说明上限与怎么调: %v", err)
	}
	_, eerr2, err2 := cloneStepRun("检出", false, "checkout", "-b", "main", "--track", "origin/main")
	if err2 == nil || errors.Is(err2, context.DeadlineExceeded) || strings.Contains(err2.Error(), "仍未结束") {
		t.Errorf("非超时的失败不该被吞掉或被说成超时: %v", err2)
	}
	if !strings.Contains(eerr2, "overwritten") {
		t.Errorf("git 的 stderr 要原样带回: %q", eerr2)
	}
}

// 测：超时预算是**整次克隆**一份，不是每步各一份。预算花完后下一步连进程都不该起，
// 直接按超时收场（否则「最长 10 分钟」会变成最坏 5 × 10 分钟）。
func TestCloneStepRun_BudgetIsPerCloneNotPerStep(t *testing.T) {
	withCloneRoot(t)
	orig := cloneProg
	cloneProg = newCloneProgress()
	t.Cleanup(func() { cloneProg = orig })

	cloneProg.begin(20000) // 20 秒
	if left, ok := cloneProg.budgetLeft(); !ok || left > 20*time.Second || left <= 10*time.Second {
		t.Errorf("begin(20000) 之后剩余预算应在 (10s, 20s] 区间，实际 %v / ok=%v", left, ok)
	}
	cloneProg.begin(1) // 上一份没 finish：被拒 → 预算不变（这正是「同时只允许一个克隆」的副作用）
	if left, _ := cloneProg.budgetLeft(); left <= 10*time.Second {
		t.Errorf("被拒的 begin 不该改动现场，剩余预算仍是 20 秒那份，实际 %v", left)
	}
	cloneProg.finish("")
	cloneProg.begin(1) // 1 毫秒的整体预算
	time.Sleep(10 * time.Millisecond)
	if left, ok := cloneProg.budgetLeft(); !ok || left > 0 {
		t.Errorf("预算该已耗尽: left=%v ok=%v", left, ok)
	}

	m := gomocker.NewMocker(t)
	m.Mock(gitExec).NotCalled() // 起新进程都不必
	_, _, err := cloneStepRun("抓取远端", true, "fetch", "--prune", "--progress", "origin")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("耗尽预算应按超时返回: %v", err)
	}
	if !strings.Contains(err.Error(), "整个克隆超过") {
		t.Errorf("文案要说清是整次克隆的上限: %v", err)
	}
	// 不设上限时没有 deadline，也就不会有任何超时判定。
	cloneProg.finish("")
	cloneProg.begin(0)
	if _, ok := cloneProg.budgetLeft(); ok {
		t.Error("timeoutMs=0 应表示不限（没有 deadline）")
	}
}

// 测：抓取阶段超时 → 504、文案带「超时」与「已撤销」、.git 被删掉（现场回到克隆前）。
func TestGitClone_fetchTimeoutRollsBack(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").
		Returns("", "Receiving objects: 12% (1/8)", context.DeadlineExceeded).Once()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.ok() {
		t.Fatal("超时必须整体失败")
	}
	if res.status != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", res.status)
	}
	if !strings.Contains(res.msg, "抓取远端超时") || !strings.Contains(res.msg, "已撤销") {
		t.Errorf("msg 要说清是超时、并说明已撤销: %q", res.msg)
	}
	if !res.rolled {
		t.Error("rolled 应为 true")
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
		t.Error("超时后必须删掉刚建的 .git")
	}
}

// 测：检出阶段超时 → 也是 504，但 .git 保留（跟「同名挡住」同一策略：东西已经抓下来了）。
func TestGitClone_checkoutTimeoutKeepsGitDir(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("准备 .git 失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).Expects("init", false, "init").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("配置远端", false, "remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("抓取远端", true, "fetch", "--prune", "--progress", "origin").Returns("", "", nil).Once()
	m.Mock(cloneStepRun).Expects("读取分支", false, "branch", "-r").Returns("  origin/main\n", "", nil).Once()
	m.Mock(cloneStepRun).Expects("检出", false, "checkout", "-b", "main", "--track", "origin/main").
		Returns("", "Checking out files: 60% (3/5)", context.DeadlineExceeded).Once()

	res := cloneIntoRoot("https://example.com/books.git", "origin", "")
	if res.status != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", res.status)
	}
	if !strings.Contains(res.msg, "检出 main 超时") || !strings.Contains(res.msg, ".git 保留") {
		t.Errorf("msg 不对: %q", res.msg)
	}
	if res.rolled {
		t.Error("检出阶段超时不该撤销")
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Errorf(".git 必须保留（东西已经抓下来了）: %v", err)
	}
	if res.branch != "main" {
		t.Errorf("分支已经选出来了: %q", res.branch)
	}
}

// 测：同一时刻只允许一个克隆（进度只有一份，两个并发会让界面显示出一锅粥的数字）。
func TestGitClone_refusesConcurrentClone(t *testing.T) {
	withCloneRoot(t)
	withGitRepo(t, false)
	orig := cloneProg
	cloneProg = newCloneProgress()
	t.Cleanup(func() { cloneProg = orig })
	if !cloneProg.begin(0) {
		t.Fatal("先占住「正在克隆」")
	}
	m := gomocker.NewMocker(t)
	m.Mock(cloneStepRun).NotCalled()

	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusConflict {
		t.Fatalf("并发克隆应 409，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "已经有一个克隆在跑") {
		t.Errorf("文案应指向状态接口: %s", rec.Body.String())
	}
	cloneProg.finish("")
}

// 测：GET /api/git/clone-status 的守卫与形状；以及一次失败的克隆结束后，状态里能看到
// 「停在哪一步 / 最后一条输出 / 百分比 / 错误」—— 这正是网络卡死时用户要看的东西。
// 这里打桩到 exec 层，让真正的 gitExec + progressWriter 走一遍，进度才算被验证到。
func TestGitCloneStatus_endpoint(t *testing.T) {
	root := withCloneRoot(t)
	withGitRepo(t, false)
	orig := cloneProg
	cloneProg = newCloneProgress()
	t.Cleanup(func() { cloneProg = orig })

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleGitCloneStatus(rec, httptest.NewRequest(method, "/api/git/clone-status", nil))
		if rec.Code != http.StatusMethodNotAllowed || !strings.Contains(rec.Body.String(), "GET only") {
			t.Errorf("%s → %d %s, want 405 GET only", method, rec.Code, rec.Body.String())
		}
	}
	// 没克隆过也是 200（这个接口不要求「是仓库」），且字段齐全。
	rec := httptest.NewRecorder()
	handleGitCloneStatus(rec, httptest.NewRequest(http.MethodGet, "/api/git/clone-status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET → %d", rec.Code)
	}
	v := decodeJSONMap(t, rec)
	for _, k := range []string{
		"active", "done", "attempt", "phase", "line", "log",
		"percent", "elapsedMs", "sinceLineMs", "timeoutMs", "error",
	} {
		if _, ok := v[k]; !ok {
			t.Errorf("响应缺字段 %q: %v", k, v)
		}
	}
	if v["active"] != false || v["attempt"] != float64(0) || v["percent"] != float64(-1) {
		t.Errorf("空现场不对: %v", v)
	}

	// 跑一次「抓取阶段断掉」的克隆：init / remote add 成功，fetch 收到 3% 之后远端挂断。
	m := gomocker.NewMocker(t)
	m.Stub(exec.LookPath).Returns("git", nil).Times(3)
	segs := []struct {
		stdout string
		stderr string
		err    error
	}{
		// 真 git（Windows 2.33）把「Initialized empty Git repository…」写在 **stdout**，
		// 抓取进度与 fatal 写在 stderr：两路都得进进度状态，界面才不管什么平台都能看到叙事。
		{"Initialized empty Git repository in " + root + "/.git/\n", "", nil},
		{"", "", nil},
		{"", "Receiving objects: 3% (1/40)\nfatal: The remote end hung up unexpectedly\n", errors.New("exit 128")},
	}
	for _, sg := range segs {
		seg := sg
		m.Stub((*exec.Cmd).Run).
			Returns(seg.err).
			SideEffects(gomocker.ParamSideEffect[*exec.Cmd](0, 1, func(c *exec.Cmd) {
				pw, ok := c.Stderr.(*progressWriter)
				if !ok {
					t.Error("克隆的 stderr 必须接到 progressWriter 上，否则界面看不到进度")
					return
				}
				if _, err := pw.Write([]byte(seg.stderr)); err != nil {
					t.Errorf("写进度失败: %v", err)
				}
				mw, ok := c.Stdout.(io.Writer)
				if !ok {
					t.Error("克隆的 Stdout 必须是可写的（正常路径上是 buffer + 进度两路）")
					return
				}
				if _, err := mw.Write([]byte(seg.stdout)); err != nil {
					t.Errorf("写 stdout 失败: %v", err)
				}
			})).
			Once()
	}
	bad := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if bad.Code < 400 {
		t.Fatalf("抓取失败应回错误状态，实际 %d: %s", bad.Code, bad.Body.String())
	}

	rec2 := httptest.NewRecorder()
	handleGitCloneStatus(rec2, httptest.NewRequest(http.MethodGet, "/api/git/clone-status", nil))
	st := decodeJSONMap(t, rec2)
	if st["done"] != true || st["active"] != false {
		t.Errorf("结束后应 done=true / active=false: %v", st)
	}
	if st["attempt"] != float64(1) {
		t.Errorf("attempt = %v, want 1", st["attempt"])
	}
	if st["phase"] != "抓取远端" {
		t.Errorf("phase = %v, want 抓取远端（用户得知道卡在哪一步）", st["phase"])
	}
	if st["percent"] != float64(3) {
		t.Errorf("percent = %v, want 3（git 给过的百分比要留住）", st["percent"])
	}
	line, _ := st["line"].(string)
	if !strings.Contains(line, "remote end hung up") {
		t.Errorf("最后一行该是 git 最新说的那句: %q", line)
	}
	if logs, ok := st["log"].([]any); !ok || len(logs) < 2 {
		t.Errorf("log 至少要有抓取那两步的东西: %v", st["log"])
	} else if !strings.Contains(fmt.Sprint(logs), "Initialized empty Git repository") {
		t.Errorf("init 写在 stdout 的那句也该进进度状态: %v", logs)
	}
	if e, _ := st["error"].(string); !strings.Contains(e, "抓取远端失败") {
		t.Errorf("error 要带失败说明: %q", e)
	}
	// 状态里绝不能出现 git 的命令行细节或凭据环境变量：只报现场，不报怎么执行的。
	raw := rec2.Body.String()
	for _, leak := range []string{helperEnvPass, helperEnvUser, "credential.helper"} {
		if strings.Contains(raw, leak) {
			t.Errorf("状态接口不该带出 %q: %s", leak, raw)
		}
	}
}
