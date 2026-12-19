package main

// git.go「启动现场」与周边日志/护栏分支的单元测试：
// logGitEnv / remoteSummary / logGitLimits / lowSpeedNote / reapTick / collectOrphans /
// credBrief / opName 剩余分支 / respondGitFailure 的空正文兜底 /
// opTracker 的 step 截断与 finish 守卫 / handleGitOpStatus 的 cloneActive /
// handleGitLsRemote 的 busy 守卫 / handleGitClone 的重复 begin 守卫。
//
// 「真跑 git」的用例按本仓库既有口径（见 git_op_test.go 的 file:// 本地 git）：在 t.TempDir
// 里真 git init、只走本地路径，绝不联网。必须打桩才走得到的分支，都在注释里写明它在
// 「真 git」下为什么物理不可达。

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// requireGit 真跑本地 git 的用例统一守卫。
func requireGit(t *testing.T) {
	t.Helper()
	if _, e := exec.LookPath("git"); e != nil {
		t.Skip("本机没有 git")
	}
}

// ---------------- logGitEnv / remoteSummary ----------------

func TestLogGitEnv_RealRepoNarratesVersionBranchAndRemote(t *testing.T) {
	requireGit(t)
	src := t.TempDir()
	initLocalRepoWithCommit(t, src)
	withRootDir(t, src)
	withGitRepo(t, true)
	buf := captureLogOutput(t)

	logGitEnv()
	s := buf.String()
	for _, want := range []string{"[boot] git：git version", "运行用户 uid=", "分支=master", "远端=[无远端]"} {
		if !strings.Contains(s, want) {
			t.Errorf("启动现场缺 %q，实际日志:\n%s", want, s)
		}
	}

	// 有了 origin 之后，远端列表要出现「origin→scheme://host」，且地址里的凭据绝不外泄。
	if _, _, err := runGit("remote", "add", "origin", "https://caizh:ghp_TOPSECRET@github.com/x/y.git"); err != nil {
		t.Fatalf("git remote add 失败: %v", err)
	}
	buf.Reset()
	logGitEnv()
	s2 := buf.String()
	if !strings.Contains(s2, "远端=[origin→https://github.com]") {
		t.Errorf("远端现场不对，实际:\n%s", s2)
	}
	if strings.Contains(s2, "ghp_TOPSECRET") || strings.Contains(s2, "caizh:") {
		t.Errorf("远端现场泄漏了地址里的凭据:\n%s", s2)
	}
}

func TestLogGitEnv_NotARepoSaysSoAndStops(t *testing.T) {
	requireGit(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, false)
	buf := captureLogOutput(t)
	logGitEnv()
	s := buf.String()
	if !strings.Contains(s, "不是 Git 仓库") {
		t.Errorf("非仓库要说明「只有克隆与凭据可用」，实际:\n%s", s)
	}
	if strings.Contains(s, "分支=") {
		t.Errorf("非仓库不该再报分支现场:\n%s", s)
	}
}

func TestLogGitEnv_OwnerMismatchHint(t *testing.T) {
	// Windows 的 dirOwner 恒回 uid=-1、os.Getuid() 恒回 -1：「属主与运行用户不一致」这一支
	// 在本机物理走不到，必须把 dirOwner 与 os.Getuid 各打桩一次才能钉住它（Linux 上真值同理：
	// 测试进程与临时目录同 uid，不一致也构造不出来）。
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("--version").Returns("git version 9.9.9\n", "", nil).Once()
	m.Mock(runGit).Expects("rev-parse", "--abbrev-ref", "HEAD").Returns("master\n", "", nil).Once()
	m.Mock(runGit).Expects("remote", "-v").Returns("", "", errors.New("not a repo")).Once()
	m.Stub(dirOwner).Returns("uid=1000 gid=1000", 1000, 1000).Once()
	// logGitEnv 里 os.Getuid() 恰好四次：启动现场一行一次、判定两次、提示行一次。
	m.Stub(os.Getuid).Returns(1001).Times(4)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	buf := captureLogOutput(t)

	logGitEnv()
	s := buf.String()
	if !strings.Contains(s, "稿件目录属主 uid=1000") || !strings.Contains(s, "uid=1001") {
		t.Errorf("不一致的提示要点名两个 uid，实际:\n%s", s)
	}
	if !strings.Contains(s, "detected dubious ownership") || !strings.Contains(s, "safe.directory") {
		t.Errorf("提示要指向 dubious ownership 与 safe.directory 补救，实际:\n%s", s)
	}
}

func TestRemoteSummary_ErrorBranchAndParserBranches(t *testing.T) {
	requireGit(t)
	// 非仓库目录：真 git remote -v 就是失败，钉「（读不到）」。
	withRootDir(t, t.TempDir())
	if got := remoteSummary(); got != "（读不到）" {
		t.Errorf("读不到远端时要回「（读不到）」，实际 %q", got)
	}

	// 解析器的「重复 fetch」与「短行」两支真 git 给不出：真 git 每个远端名只有一条 (fetch)
	// 与一条 (push)，(push) 先被过滤，seen/短行的 continue 物理到不了 —— 只能打桩 runGit
	// 造一份畸形输出来钉住解析器的健壮性。
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("remote", "-v").Returns(
		"origin\thttps://github.com/x/y.git (fetch)\n"+
			"origin\thttps://github.com/x/y.git (push)\n"+
			"origin\tgit@github.com:z/w.git (fetch)\n"+ // 同名重复 fetch：seen 拦下
			"short\n"+ // 不足两列：跳过
			"up\tgit://git.kernel.org/pub/scm/git/git.git (fetch)\n", "", nil).Once()
	if got := remoteSummary(); got != "origin→https://github.com, up→git://git.kernel.org" {
		t.Errorf("远端汇总不对，实际 %q", got)
	}

	// 有列但一条 (fetch) 都不剩：回「无远端」（真仓库无远端的情形已在 logGitEnv 用例钉过）。
	m.Mock(runGit).Expects("remote", "-v").Returns("origin\thttps://github.com/x/y.git (push)\n", "", nil).Once()
	if got := remoteSummary(); got != "无远端" {
		t.Errorf("只剩 (push) 行时应回「无远端」，实际 %q", got)
	}
}

// ---------------- logGitLimits / lowSpeedNote ----------------

func TestLogGitLimits_NotesAllThreeBudgets(t *testing.T) {
	t.Setenv(envGitLowSpeed, "")
	t.Setenv(envGitCloneTimeout, "")
	t.Setenv(envGitRemoteTimeout, "")
	buf := captureLogOutput(t)
	logGitLimits()
	s := buf.String()
	if !strings.HasPrefix(s, "[boot] git 时限：") {
		t.Fatalf("缺少时限行，实际:\n%s", s)
	}
	for _, want := range []string{envGitCloneTimeout, envGitRemoteTimeout, envGitLowSpeed, "克隆 10 分 0 秒", "远端操作 5 分 0 秒", "低于 1024 B/s 且 30 s 就断"} {
		if !strings.Contains(s, want) {
			t.Errorf("时限行缺 %q，实际:\n%s", want, s)
		}
	}

	// 看门狗关掉 / 两个上限都放开：三种「不限」的写法都要出现。
	t.Setenv(envGitLowSpeed, "0")
	t.Setenv(envGitCloneTimeout, "0")
	t.Setenv(envGitRemoteTimeout, "0")
	buf.Reset()
	logGitLimits()
	s2 := buf.String()
	if !strings.Contains(s2, "克隆 不限（"+envGitCloneTimeout+"）") || !strings.Contains(s2, "远端操作 不限（"+envGitRemoteTimeout+"）") {
		t.Errorf("0 应写成「不限」并带上环境变量名，实际:\n%s", s2)
	}
	if !strings.Contains(s2, "关闭（只靠远端操作超时兜底）") {
		t.Errorf("看门狗关闭要写清退路，实际:\n%s", s2)
	}
}

func TestLowSpeedNote_OffAndOn(t *testing.T) {
	t.Setenv(envGitLowSpeed, "0")
	if got := lowSpeedNote(); got != "关闭" {
		t.Errorf("看门狗关掉时应回「关闭」，实际 %q", got)
	}
	t.Setenv(envGitLowSpeed, "45")
	if got := lowSpeedNote(); !strings.Contains(got, "低于 1024 B/s 且 45 s 就断") {
		t.Errorf("看门狗开着要说清阈值，实际 %q", got)
	}
}

// ---------------- reapTick / collectOrphans ----------------

func TestReapTick_LogsOnlyWhenSomethingWasReaped(t *testing.T) {
	// Windows 的 reapAdoptedZombies 恒回 0，「收掉了 N 个」那一行在 Windows 物理走不到；
	// Linux 上普通 go test 进程也不是 PID 1。收尸本体在 childproc_unix_test.go 里真验过，
	// 这里钉的是 reapTick 自己的两条：有数要留痕，没数不许刷日志。
	m := gomocker.NewMocker(t)
	m.Stub(reapAdoptedZombies).Returns(3).Once()
	buf := captureLogOutput(t)
	reapTick()
	if s := buf.String(); !strings.Contains(s, "收掉了 3 个挂在本进程名下的僵尸进程") {
		t.Errorf("收到僵尸时必须留一行，实际:\n%s", s)
	}

	m.Stub(reapAdoptedZombies).Returns(0).Once()
	buf.Reset()
	reapTick()
	if s := buf.String(); s != "" {
		t.Errorf("没收到僵尸不该刷日志，实际:\n%s", s)
	}
}

func TestCollectOrphans_ValueEmptyAndClosed(t *testing.T) {
	ch := make(chan []int, 1)
	ch <- []int{7, 8, 9}
	got := collectOrphans(ch)
	if len(got) != 3 || got[0] != 7 || got[2] != 9 {
		t.Errorf("通道里有名单时必须交出来，实际 %v", got)
	}
	if got := collectOrphans(ch); got != nil {
		t.Errorf("空通道（没杀过进程）应回 nil，实际 %v", got)
	}
	closed := make(chan []int)
	close(closed)
	if got := collectOrphans(closed); got != nil {
		t.Errorf("已关闭的通道应回 nil，实际 %v", got)
	}
}

// ---------------- credBrief / opName / respondGitFailure ----------------

func TestCredBrief_Shapes(t *testing.T) {
	withCredStore(t, nil)
	if got := credBrief(); got != "无" {
		t.Errorf("没配凭据应回「无」，实际 %q", got)
	}
	withCredStore(t, &gitCred{Username: "caizh", Host: "github.com"})
	if got := credBrief(); got != "有（user=caizh host=github.com）" {
		t.Errorf("有凭据时报 user/host，实际 %q", got)
	}
	withCredStore(t, &gitCred{Username: "u"})
	if got := credBrief(); got != "有（user=u host=(当前分支)）" {
		t.Errorf("不限定 host 时要写成 (当前分支)，实际 %q", got)
	}
}

func TestOpName_RemainingKinds(t *testing.T) {
	for k, want := range map[string]string{
		"pull":      "拉取 (pull)",
		"fetch":     "抓取 (fetch)",
		"ls-remote": "远端探测 (ls-remote)",
		"status":    "Git 操作（status）",
	} {
		if got := opName(k); got != want {
			t.Errorf("opName(%q) = %q, want %q", k, got, want)
		}
	}
}

func TestRespondGitFailure_NoOutputStillGivesALead(t *testing.T) {
	// git 一个字都没说（被信号杀掉、或结论只在空 stdout）时，响应正文不能是空的。
	rec := httptest.NewRecorder()
	respondGitFailure(rec, "", "", "前缀：")
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("状态码 = %d, want 500", rec.Code)
	}
	msg, cat := gitErrOf(t, rec)
	if cat != "unknown" {
		t.Errorf("category = %q, want unknown", cat)
	}
	if !strings.HasPrefix(msg, "前缀：") || !strings.Contains(msg, "[git 没有输出任何信息]") {
		t.Errorf("空正文要补上兜底文案（带 prefix），实际 %q", msg)
	}
}

// ---------------- opTracker 的 step 截断与 finish 守卫 ----------------

func TestOpTracker_StepTrimsLogAndFinishIgnoresStaleSeq(t *testing.T) {
	tr := withFreshOps(t)
	op, ok := tr.start("push", "origin", "main", 0)
	if !ok {
		t.Fatal("start 失败")
	}
	for i := 0; i < 15; i++ {
		tr.step(op.seq, "", fmt.Sprintf("line%02d", i))
	}
	snap := tr.snapshot()
	act, _ := snap["active"].(map[string]any)
	lines, _ := act["log"].([]string)
	if len(lines) != 12 {
		t.Fatalf("现场日志要封顶 12 行，实际 %d: %v", len(lines), lines)
	}
	if lines[0] != "line03" || lines[11] != "line14" {
		t.Errorf("截断要留最近 12 行，实际 %v", lines)
	}

	// seq 对不上的 finish（迟到的上一轮收尾）必须整个不动：不许提前清空现场、不许写历史。
	tr.finish(999, true, http.StatusOK, "", "")
	if _, _, still := tr.activeBrief(); !still {
		t.Error("stale finish 不该把当前操作收尾")
	}
	if snap2 := tr.snapshot(); len(snap2["recent"].([]map[string]any)) != 0 {
		t.Error("stale finish 不该写历史")
	}
	tr.finish(op.seq, true, http.StatusOK, "", "")
	if _, _, still := tr.activeBrief(); still {
		t.Error("正确 seq 的 finish 应当收尾")
	}
	if h := tr.snapshot()["recent"].([]map[string]any); len(h) != 1 {
		t.Errorf("收尾后 recent 应有 1 条，实际 %d", len(h))
	}
}

// ---------------- handler 守卫分支 ----------------

func TestHandleGitOpStatus_CloneActiveIsSurfaced(t *testing.T) {
	withFreshOps(t)
	if !cloneProg.begin(30_000) {
		t.Fatal("先占住一次克隆")
	}
	t.Cleanup(func() { cloneProg.finish("") })

	rec := gitCall(t, handleGitOpStatus, http.MethodGet, "")
	v := decodeJSONMap(t, rec)
	if v["cloneActive"] != true {
		t.Fatalf("克隆在跑时 op-status 要标 cloneActive=true: %#v", v)
	}
	if _, has := v["cloneElapsedMs"]; !has {
		t.Errorf("cloneActive 时要同时给出已用时长: %#v", v)
	}
}

func TestHandleGitLsRemote_BusyShortCircuits(t *testing.T) {
	// 护栏先挡住：busy 的正文与 category 已由 remoteGitRun 定好，handler 直接照发，
	// 不再起第二条 git 命令。
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	if _, ok := remoteOps.start("push", "origin", "", time.Minute); !ok {
		t.Fatal("先占住一次 push")
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).NotCalled()

	rec := gitCall(t, handleGitLsRemote, http.MethodPost, `{"remote":"origin"}`)
	msg, cat := gitErrOf(t, rec)
	if rec.Code != http.StatusConflict || cat != "busy" {
		t.Fatalf("并发时 ls-remote 应 409/busy，实际 %d / %q", rec.Code, cat)
	}
	if !strings.Contains(msg, "推送 (push)") {
		t.Errorf("busy 文案要说清是谁在跑: %q", msg)
	}
}

func TestHandleGitClone_SecondBeginIs409(t *testing.T) {
	// activeGitWork 的闸门与 cloneProg.begin 之间理论上可被并发挤进一次重复 begin；
	// 重复 begin 必须 409，绝不能开始第二次克隆（进度现场会被搅混）。
	withFreshOps(t)
	withCloneRoot(t)
	withGitRepo(t, false)
	m := gomocker.NewMocker(t)
	m.Stub((*cloneProgress).begin).Returns(false).Once()
	m.Mock(cloneIntoRoot).NotCalled()

	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusConflict {
		t.Fatalf("重复克隆应 409，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "已经有一个克隆在跑") {
		t.Errorf("409 正文要指向 clone-status，实际 %s", rec.Body.String())
	}
}
