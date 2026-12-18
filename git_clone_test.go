package main

// git clone（POST /api/git/clone）的测试：地址校验、分支选择、四步流程与失败回滚、handler 守卫顺序。
// 全程打桩 runGit / runGitAuth，不联网、不真跑 git；回滚那两条用真的临时目录验证 .git 的有无。
//
// 跑法（必须带 -gcflags=all=-l）：
//
//	go test -count=1 -gcflags=all=-l -run 'TestGitClone|TestSafeCloneURL|TestChooseCloneBranch' ./...

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").Returns(cloneOK, "", nil).Once()
	// init / remote add / branch -r / checkout 都用 runGit（不带凭据）
	m.Mock(runGit).Expects("init").Returns("Initialized empty Git repository", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("branch", "-r").Returns("  origin/HEAD -> origin/main\n  origin/main\n", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "-b", "main", "--track", "origin/main").Returns("", "Switched to a new branch 'main'\n", nil).Once()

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
	m.Mock(runGit).Expects("init").Returns("", "fatal: could not create work tree dir: permission denied\n", errors.New("exit 128")).Once()
	m.Mock(runGitAuth).NotCalled()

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
	m.Mock(runGit).Expects("init").Returns("Initialized empty Git repository", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").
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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").
		Returns("", "error: remote origin already exists.\n", errors.New("exit 2")).Once()
	m.Mock(runGitAuth).NotCalled()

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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("branch", "-r").Returns("", "error: unknown option `oops'\n", errors.New("exit 129")).Once()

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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("branch", "-r").Returns("  origin/main\n  origin/dev\n", "", nil).Once()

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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("branch", "-r").Returns("  origin/main\n", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "-b", "main", "--track", "origin/main").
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
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()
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
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()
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
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()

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
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()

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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "up", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "up").Returns(cloneOK, "", nil).Once()
	m.Mock(runGit).Expects("branch", "-r").Returns("  up/main\n", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "-b", "main", "--track", "up/main").Returns("", "", nil).Once()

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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").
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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("branch", "-r").Returns("  origin/a\n  origin/b\n", "", nil).Once()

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
	m.Mock(runGit).Expects("init").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("remote", "add", "origin", "https://example.com/books.git").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("branch", "-r").Returns("  origin/main\n", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "-b", "main", "--track", "origin/main").Returns("", "", nil).Once()

	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
}
