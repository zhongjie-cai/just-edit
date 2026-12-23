package main

// 远端操作护栏（opTracker / remoteGitRun / gitExec 的自动截止与现场）与
// GET /api/git/op-status 的用例。除一个用真 git + file:// 远端的用例之外，
// 子进程一律打桩：这些用例钉的是「护栏」，不是 git 的行为。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// withFreshOps 换上一个干净的远端操作跟踪器（并把克隆现场复位），用例结束换回来。
func withFreshOps(t *testing.T) *opTracker {
	t.Helper()
	prevOps, prevClone := remoteOps, cloneProg
	tr := &opTracker{}
	remoteOps = tr
	cloneProg = newCloneProgress()
	t.Cleanup(func() { remoteOps, cloneProg = prevOps, prevClone })
	return tr
}

// ---------------- 命令分类与网络看门狗 ----------------

func TestIsNetworkGitCommand(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"push", "origin", "main"}, true},
		{[]string{"fetch"}, true},
		{[]string{"pull", "--rebase", "origin"}, true},
		{[]string{"ls-remote", "--heads", "origin"}, true},
		{[]string{"clone", "https://x/y.git"}, true},
		{[]string{"-c", "credential.helper=", "fetch", "origin"}, true}, // 前面有 -c 也要认出真子命令
		{[]string{"-c", "user.name=a", "-c", "user.email=b@x", "commit", "-m", "hi"}, false},
		{[]string{"status", "--porcelain"}, false},
		{[]string{"rev-parse", "--is-inside-work-tree"}, false},
		{[]string{"--version"}, false},
		{nil, false},
		{[]string{"add", "-A"}, false},
	} {
		if got := isNetworkGitCommand(c.args); got != c.want {
			t.Errorf("isNetworkGitCommand(%v) = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestLowSpeedSecsAndNetSpeedArgs(t *testing.T) {
	t.Setenv(envGitLowSpeed, "")
	if got := lowSpeedSecs(); got != 30 {
		t.Errorf("默认应是 30 秒，实际 %d", got)
	}
	if a := netSpeedArgs(); len(a) != 4 || a[1] != "http.lowSpeedLimit=1024" || a[3] != "http.lowSpeedTime=30" {
		t.Errorf("默认要给出两条 git 配置: %v", a)
	}

	t.Setenv(envGitLowSpeed, "0")
	if a := netSpeedArgs(); a != nil {
		t.Errorf("0 要能关掉看门狗，实际 %v", a)
	}
	t.Setenv(envGitLowSpeed, "-5") // 负数：认不出 → 默认 + 警告
	if got := lowSpeedSecs(); got != 30 {
		t.Errorf("负数应退回 30，实际 %d", got)
	}
	t.Setenv(envGitLowSpeed, "90")
	if got := lowSpeedSecs(); got != 90 {
		t.Errorf("裸秒数要认，实际 %d", got)
	}
}

func TestDurFromEnv_AndRemoteTimeout(t *testing.T) {
	t.Setenv(envGitRemoteTimeout, "")
	if got := remoteTimeout(); got != 5*time.Minute {
		t.Errorf("远端操作默认上限应是 5 分钟，实际 %v", got)
	}
	for _, c := range []struct {
		in   string
		want time.Duration
	}{
		{"30s", 30 * time.Second},
		{"10m", 10 * time.Minute},
		{"1h30m", 90 * time.Minute},
		{"600", 600 * time.Second}, // 裸秒数
		{"0", 0},                   // 0 / 负数 = 不限制
		{"-1", -1 * time.Second},
	} {
		t.Setenv(envGitRemoteTimeout, c.in)
		if got := remoteTimeout(); got != c.want {
			t.Errorf("%s=%q → %v, want %v", envGitRemoteTimeout, c.in, got, c.want)
		}
	}
	t.Setenv(envGitRemoteTimeout, "五分钟")
	if got := remoteTimeout(); got != 5*time.Minute {
		t.Errorf("认不出时要退回默认，实际 %v", got)
	}
}

// ---------------- opTracker ----------------

func TestOpTracker_SingleFlightAndHistory(t *testing.T) {
	tr := withFreshOps(t)
	if _, ok := tr.start("push", "origin", "main", time.Minute); !ok {
		t.Fatal("第一次 start 该成功")
	}
	if _, ok := tr.start("fetch", "origin", "", time.Minute); ok {
		t.Fatal("同一时刻只允许一个远端操作")
	}
	k, d, ok := tr.activeBrief()
	if !ok || k != "push" || d < 0 {
		t.Errorf("activeBrief 要给出在跑的那条: %q %v %v", k, d, ok)
	}

	snap := tr.snapshot()
	act, _ := snap["active"].(map[string]any)
	if act == nil || act["kind"] != "push" || act["remote"] != "origin" {
		t.Fatalf("snapshot.active 形状不对: %#v", snap["active"])
	}
	if act["timeoutMs"].(int64) != 60000 {
		t.Errorf("timeoutMs = %v, want 60000", act["timeoutMs"])
	}

	// step 只认当前 seq：迟到的上一轮输出不该写进新一轮。
	tr.step(999, "fetch", "上一轮迟到的行")
	if act["line"] != "" {
		t.Errorf("seq 对不上时不该更新现场: %v", act["line"])
	}
	tr.step(1, "push", "Receiving objects: 42%")
	tr.step(1, "push", "Resolving deltas: 100%")
	snap = tr.snapshot()
	act, _ = snap["active"].(map[string]any)
	if act["line"] != "Resolving deltas: 100%" {
		t.Errorf("line 要跟着最新一行走: %v", act["line"])
	}

	tr.finish(1, false, http.StatusGatewayTimeout, "timeout", "跑满上限")
	if _, _, still := tr.activeBrief(); still {
		t.Error("finish 之后不该还有活动操作")
	}
	snap = tr.snapshot()
	if snap["active"] != nil {
		t.Errorf("没有活动操作时 active 必须是 null: %#v", snap["active"])
	}
	hist, _ := snap["recent"].([]map[string]any)
	if len(hist) != 1 {
		t.Fatalf("recent 应有 1 条: %#v", snap["recent"])
	}
	e := hist[0]
	if e["kind"] != "push" || e["ok"] != false || e["category"] != "timeout" || e["status"] != http.StatusGatewayTimeout {
		t.Errorf("历史条目形状不对: %#v", e)
	}
	if e["phase"] != "push" {
		t.Errorf("历史条目要记下最后走到哪一步（phase），实际: %#v", e["phase"])
	}
	if _, has := e["startedAt"].(string); !has {
		t.Error("历史条目要带 startedAt")
	}

	// 历史上限：只留最近 remoteHistSize 条。
	for i := 0; i < remoteHistSize+7; i++ {
		tr.record("fetch", "origin", "", now(), "抓取远端", true, http.StatusOK, "", "")
	}
	snap = tr.snapshot()
	hist, _ = snap["recent"].([]map[string]any)
	if len(hist) != remoteHistSize {
		t.Errorf("recent 应封顶 %d 条，实际 %d", remoteHistSize, len(hist))
	}
}

func TestOpGuardDeadline(t *testing.T) {
	tr := withFreshOps(t)
	op, ok := tr.start("push", "origin", "", 30*time.Second)
	if !ok {
		t.Fatal("start 失败")
	}
	if d, ok := op.guardDeadline(); !ok || d.Before(now()) {
		t.Errorf("活动操作要有将来的截止点: %v %v", d, ok)
	}
	tr.finish(op.seq, true, http.StatusOK, "", "")
	if _, ok := op.guardDeadline(); ok {
		t.Error("操作结束后 guardDeadline 不该再给截止点（否则迟到的调用会被误杀）")
	}
	op2, _ := tr.start("push", "origin", "", 0) // 0 = 不限
	if _, ok := op2.guardDeadline(); ok {
		t.Error("不限时的操作不该有截止点")
	}
}

func TestActiveGitWork_SeesCloneToo(t *testing.T) {
	withFreshOps(t)
	if k, _, ok := activeGitWork(); ok {
		t.Fatalf("空闲时不该说有操作在跑: %q", k)
	}
	if !cloneProg.begin(1000) {
		t.Fatal("先占住克隆")
	}
	k, d, ok := activeGitWork()
	if !ok || k != "clone" || d < 0 {
		t.Errorf("克隆进行中也要被认出来: %q %v %v", k, d, ok)
	}
	if _, ok := remoteOps.start("push", "origin", "", time.Minute); ok {
		t.Error("克隆在跑时不能起远端操作（两个都会抢 index.lock）")
	}
	cloneProg.finish("")
	if _, ok := remoteOps.start("push", "origin", "", time.Minute); !ok {
		t.Error("克隆结束后远端操作应该可以起")
	}
}

// ---------------- 本地写操作也吃同一把单飞锁（commit / checkout / branch） ----------------

// 测：有一次远端操作在跑时，提交必须被挡在门外（409/busy），连 git 进程都不该起。
// 不挡的话两条会抢同一个 .git/index.lock，用户看到的是一句 `Unable to create '.git/index.lock'`。
func TestHandleGitCommit_BusyIs409(t *testing.T) {
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	if _, ok := remoteOps.start("push", "origin", "", time.Minute); !ok {
		t.Fatal("先占住一次 push")
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"改一版","files":["a.md"]}`)
	msg, cat := gitErrOf(t, rec)
	if rec.Code != http.StatusConflict || cat != "busy" {
		t.Fatalf("并发提交应 409/busy，实际 %d / %q", rec.Code, cat)
	}
	if !strings.Contains(msg, "推送 (push)") {
		t.Errorf("busy 文案要说清是谁在跑: %q", msg)
	}
}

// 测：克隆进行中时，切分支也要被挡住（同一把锁，克隆也算一次 Git 操作）。
func TestHandleGitCheckout_BusyWhileCloning(t *testing.T) {
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	if !cloneProg.begin(time.Minute.Milliseconds()) {
		t.Fatal("先占住一次克隆")
	}
	defer cloneProg.finish("")
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()

	rec := gitCall(t, handleGitCheckout, http.MethodPost, `{"name":"main"}`)
	if _, cat := gitErrOf(t, rec); rec.Code != http.StatusConflict || cat != "busy" {
		t.Fatalf("克隆在跑时切分支应 409/busy，实际 %d / %q", rec.Code, cat)
	}
}

// 测：本地操作也进 op-status 的现场与历史 —— 诊断面板要能回答「刚才那次提交成没成、用了多久」。
func TestLocalGitOp_CommitGoesIntoOpHistory(t *testing.T) {
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)

	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "一版").Returns("[main 1a2b3c4] 一版", "", nil).Once()

	rec := gitCall(t, handleGitCommit, http.MethodPost, `{"message":"一版","all":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("提交应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	snap := remoteOps.snapshot()
	hist, _ := snap["recent"].([]map[string]any)
	if len(hist) != 1 {
		t.Fatalf("recent 应有 1 条，实际 %#v", snap["recent"])
	}
	if hist[0]["kind"] != "commit" || hist[0]["ok"] != true {
		t.Errorf("recent[0] = %#v, want kind=commit ok=true", hist[0])
	}
	if remoteOps.peekActive() != nil {
		t.Error("操作收尾后不该还有 active")
	}
}

// 测：commit 的 files 直接进 `git add --`，按 git 自己的语法挡掉 magic 与越界路径（400，不起进程）。
func TestHandleGitCommit_BadPathspecIs400(t *testing.T) {
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)

	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()

	bad := []string{`{"message":"m","files":["-A"]}`,
		`{"message":"m","files":[":/etc/passwd"]}`,
		`{"message":"m","files":[":(glob)*"]}`,
		`{"message":"m","files":["!:a.md"]}`,
		`{"message":"m","files":["a/../b.md"]}`,
		`{"message":"m","files":[".."]}`,
		`{"message":"m","files":["/abs.md"]}`,
		`{"message":"m","files":[""]}`,
		`{"message":"m","files":["a\nb.md"]}`}
	for _, body := range bad {
		rec := gitCall(t, handleGitCommit, http.MethodPost, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body=%s 应 400，实际 %d: %s", body, rec.Code, rec.Body.String())
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
			t.Errorf("body=%s 响应不是 JSON: %v", body, err)
			continue
		}
		if msg, _ := obj["error"].(string); !strings.Contains(msg, "文件路径不合法") {
			t.Errorf("body=%s 文案该说明文件路径不合法: %q", body, msg)
		}
	}
}

// 测：建分支也被单飞挡住（branch + 可选 checkout 是一次操作）。
func TestHandleGitNewBranch_BusyIs409(t *testing.T) {
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	if _, ok := remoteOps.start("pull", "origin", "main", time.Minute); !ok {
		t.Fatal("先占住一次 pull")
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()

	rec := gitCall(t, handleGitNewBranch, http.MethodPost, `{"name":"review/x","checkout":true}`)
	msg, cat := gitErrOf(t, rec)
	if rec.Code != http.StatusConflict || cat != "busy" {
		t.Fatalf("并发建分支应 409/busy，实际 %d / %q", rec.Code, cat)
	}
	if !strings.Contains(msg, "拉取 (pull)") {
		t.Errorf("busy 文案要说清是谁在跑: %q", msg)
	}
}

// 测：凭据里带换行会在协议上把一条记录劈成两半，必须在设置那一步就 400。
func TestHandleGitCredSet_RejectsNewlineInCredential(t *testing.T) {
	withRootDir(t, t.TempDir())
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()

	rec := gitCall(t, handleGitCredSet, http.MethodPost, "{\"username\":\"u\",\"password\":\"x\\ny\"}")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400 (body: %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "换行") {
		t.Errorf("文案该说明为什么不许换行: %s", rec.Body.String())
	}
}

// 测：opName 把操作种类说成中文（busy 提示与 [git] 日志都靠它）。
func TestOpName_coversEveryKind(t *testing.T) {
	cases := map[string]string{
		"clone":     "克隆",
		"push":      "推送 (push)",
		"pull":      "拉取 (pull)",
		"fetch":     "抓取 (fetch)",
		"ls-remote": "远端探测 (ls-remote)",
		"commit":    "提交 (commit)",
		"checkout":  "切换分支 (checkout)",
		"branch":    "建分支 (branch)",
		"weird":     "Git 操作（weird）",
	}
	for kind, want := range cases {
		if got := opName(kind); got != want {
			t.Errorf("opName(%q) = %q, want %q", kind, got, want)
		}
	}
}

// ---------------- handler：busy / timeout / 状态接口 ----------------

func TestHandleGitPush_BusyIs409(t *testing.T) {
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	if _, ok := remoteOps.start("fetch", "origin", "", time.Minute); !ok {
		t.Fatal("先占住一次 fetch")
	}
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).NotCalled() // 被挡在门外时绝不起第二条 git 命令

	rec := gitCall(t, handleGitPush, http.MethodPost, `{"remote":"origin"}`)
	msg, cat := gitErrOf(t, rec)
	if rec.Code != http.StatusConflict || cat != "busy" {
		t.Fatalf("并发远端操作应 409/busy，实际 %d / %q", rec.Code, cat)
	}
	if !strings.Contains(msg, "抓取 (fetch)") || !strings.Contains(msg, "/api/git/op-status") {
		t.Errorf("busy 文案要说清是谁在跑、去哪看: %q", msg)
	}
}

func TestHandleGitPush_TimeoutIs504(t *testing.T) {
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	t.Setenv(envGitRemoteTimeout, "2s")

	m := gomocker.NewMocker(t)
	// gitExec 到点会杀掉进程组，返回的错误里带 context.DeadlineExceeded —— 这里照那个形状造。
	m.Mock(runGitAuth).Expects(true, "push", "origin").
		Returns("", "Receiving objects: 12%", fmt.Errorf("到达时限被中止（signal: killed）: %w", context.DeadlineExceeded)).Once()

	rec := gitCall(t, handleGitPush, http.MethodPost, `{"remote":"origin"}`)
	msg, cat := gitErrOf(t, rec)
	if rec.Code != http.StatusGatewayTimeout || cat != "timeout" {
		t.Fatalf("超时应 504/timeout，实际 %d / %q: %s", rec.Code, cat, rec.Body.String())
	}
	for _, want := range []string{envGitRemoteTimeout, "上限", "Receiving objects: 12%"} {
		if !strings.Contains(msg, want) {
			t.Errorf("超时正文要包含 %q，实际: %s", want, msg)
		}
	}
	// 现场里也要留下这一条，诊断面板才看得到。
	snap := remoteOps.snapshot()
	hist, _ := snap["recent"].([]map[string]any)
	if len(hist) != 1 || hist[0]["category"] != "timeout" {
		t.Errorf("op-status 的 recent 里要有这次超时: %#v", snap["recent"])
	}
}

func TestHandleGitPush_GitFailureStillUsesClassTable(t *testing.T) {
	// 护栏不能改变既有契约：普通 git 失败仍旧走分类表，正文组成一字不变。
	withFreshOps(t)
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "push", "origin").
		Returns("", " ! [rejected] main -> main (non-fast-forward)", fmt.Errorf("exit status 1")).Once()

	rec := gitCall(t, handleGitPush, http.MethodPost, `{"remote":"origin"}`)
	msg, cat := gitErrOf(t, rec)
	if rec.Code != http.StatusConflict || cat != "conflict" {
		t.Fatalf("非快进应 409/conflict，实际 %d / %q", rec.Code, cat)
	}
	if !strings.Contains(msg, "non-fast-forward") {
		t.Errorf("正文要带 git 原话: %q", msg)
	}
}

func TestHandleGitClone_BlockedByRunningRemoteOp(t *testing.T) {
	withFreshOps(t)
	root := withCloneRoot(t)
	withGitRepo(t, false)
	if _, ok := remoteOps.start("push", "origin", "", time.Minute); !ok {
		t.Fatal("先占住一次 push")
	}
	rec := postClone(t, cloneBody("https://example.com/books.git", "", ""))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "推送 (push)") {
		t.Fatalf("克隆要能被远端操作挡住（并说清是谁在跑）: %d %s", rec.Code, rec.Body.String())
	}
	_ = root
}

func TestHandleGitOpStatus_ShapeAndGuard(t *testing.T) {
	tr := withFreshOps(t)
	rec := gitCall(t, handleGitOpStatus, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var v map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v["active"] != nil {
		t.Errorf("空闲时 active 应是 null: %#v", v["active"])
	}
	if list, ok := v["recent"].([]any); !ok || len(list) != 0 {
		t.Errorf("空闲时 recent 应是空数组: %#v", v["recent"])
	}
	if v["cloneActive"] != false {
		t.Errorf("cloneActive 应是 false: %#v", v["cloneActive"])
	}

	if _, ok := tr.start("pull", "origin", "main", 0); !ok {
		t.Fatal("start 失败")
	}
	rec = gitCall(t, handleGitOpStatus, http.MethodGet, "")
	v = decodeJSONMap(t, rec)
	act, _ := v["active"].(map[string]any)
	if act == nil || act["kind"] != "pull" || act["branch"] != "main" {
		t.Fatalf("进行中的操作要在 active 里: %#v", v["active"])
	}
	for _, key := range []string{"elapsedMs", "sinceLineMs", "timeoutMs", "log", "phase", "startedAt"} {
		if _, has := act[key]; !has {
			t.Errorf("active 少了字段 %s", key)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if rec := gitCall(t, handleGitOpStatus, m, ""); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s 应 405，实际 %d", m, rec.Code)
		}
	}
}

// ---------------- 空正文与「到点被杀」的识别 ----------------

// TestRespondGitResult_EmptyOutputStillExplains 钉住：git 被信号杀掉时 stderr / stdout 都是空的，
// 响应不能是 {"error":"","category":"unknown"} —— 那等于没给任何线索。
func TestRespondGitResult_EmptyOutputStillExplains(t *testing.T) {
	rec := httptest.NewRecorder()
	respondGitResult(rec, "", "", errors.New("signal: killed"))
	msg, cat := gitErrOf(t, rec)
	if !strings.Contains(msg, "signal: killed") {
		t.Errorf("正文要带上进程结果: %q", msg)
	}
	if cat == "" {
		t.Error("category 不能空")
	}
}

// TestGitExec_DeadlineErrorIsWrapped：到点被杀的情况一定能在错误里认出来。
// exec 只会回 "signal: killed"，分不清是被我们杀的、还是被 OOM 杀的，
// 所以 gitExec 必须把 context.DeadlineExceeded 包进返回的错误里。
func TestGitExec_DeadlineErrorIsWrapped(t *testing.T) {
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	_, _, err := gitExec(ctx, false, "", nil, "", "status", "--porcelain")
	if err == nil {
		t.Fatal("已超时的 context 下不该成功")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("错误里必须能认出 DeadlineExceeded，实际: %v", err)
	}
}

// ---------------- 现场是真的从 git 输出来得来的（真 git + file:// 远端，不碰外网） ----------------

// initLocalRepoWithCommit 在 dir 里建一个有一次提交的仓库，给 file:// 当「远端」用。
func initLocalRepoWithCommit(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		full := append([]string{"-c", "safe.directory=" + dir, "-c", "user.name=tester", "-c", "user.email=tester@example.com"}, args...)
		cmd := exec.Command("git", full...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "master")
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("第一章\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "init")
}

func TestGitExec_GuardFillsOpStatusFromRealGitOutput(t *testing.T) {
	if _, e := exec.LookPath("git"); e != nil {
		t.Skip("本机没有 git")
	}
	withFreshOps(t)
	src := t.TempDir()
	initLocalRepoWithCommit(t, src)
	root := t.TempDir()
	withRootDir(t, root)
	withGitRepo(t, true)

	op, ok := remoteOps.start("ls-remote", "origin", "", 30*time.Second)
	if !ok {
		t.Fatal("start 失败")
	}
	// ls-remote 属于「会走网络」的命令 → gitExec 应当自动把它接进现场。
	out, _, err := runGitAuth(true, "ls-remote", "--heads", "file://"+filepath.ToSlash(src))
	if err != nil {
		t.Fatalf("本地 file:// 远端 ls-remote 失败: %v", err)
	}
	if !strings.Contains(out, "master") {
		t.Fatalf("没看到分支行: %q", out)
	}
	snap := remoteOps.snapshot()
	act, _ := snap["active"].(map[string]any)
	if act == nil {
		t.Fatal("操作应当还在活动（这次没调 finish）")
	}
	lines, _ := act["log"].([]string)
	if len(lines) == 0 || !strings.Contains(strings.Join(lines, "\n"), "master") {
		t.Errorf("git 的每一行输出应当进到 op-status 的现场里，实际: %#v", act["log"])
	}
	remoteOps.finish(op.seq, true, http.StatusOK, "", "")
}

// ---------------- 纯函数：日志用的参数折叠、脱敏、名称映射 ----------------

func TestGitArgsForLog_RedactsAndCaps(t *testing.T) {
	full := []string{"-c", "safe.directory=/opt/data", "remote", "add", "origin", "https://caizh:ghp_SECRET@github.com/x/y.git"}
	s := gitArgsForLog(full)
	if strings.Contains(s, "ghp_SECRET") || strings.Contains(s, "caizh:ghp") {
		t.Errorf("参数里的令牌必须脱敏: %q", s)
	}
	if !strings.HasPrefix(s, "git -c safe.directory=") {
		t.Errorf("参数要从第一个真参数开始拼（别把 argv[0] 之外削掉一段）: %q", s)
	}
	long := append([]string{"commit", "-m"}, strings.Repeat("很长的提交信息", 200))
	if got := gitArgsForLog(long); len(got) > 340 || !strings.Contains(got, "参数已截断") {
		t.Errorf("超长参数要截断并注明: len=%d", len(got))
	}
	if got := gitArgsForLog([]string{"commit", "-m", "第一行\n第二行"}); strings.ContainsAny(got, "\r\n") {
		t.Errorf("换行要压成一行，免得一行日志变成两行: %q", got)
	}
}

func TestTailOneLine(t *testing.T) {
	if got := tailOneLine("", 100); got != "（无输出）" {
		t.Errorf("空输出要有占位: %q", got)
	}
	s := tailOneLine("a\nb\n"+strings.Repeat("x", 500), 50)
	if strings.ContainsAny(s, "\n") || len(s) > 60 {
		t.Errorf("尾部要限长且压成一行: len=%d %q", len(s), s)
	}
	if !strings.Contains(tailOneLine("https://u:tok@host/x", 100), "***@host") {
		t.Error("输出尾部也要脱敏")
	}
}

func TestNameHelpers(t *testing.T) {
	if got := opName("clone"); got != "克隆" {
		t.Errorf("opName(clone) = %q", got)
	}
	if got := opName("push"); got != "推送 (push)" {
		t.Errorf("opName(push) = %q", got)
	}
	if got := opName("rebase"); got != "Git 操作（rebase）" {
		t.Errorf("认不出的种类要兜底: %q", got)
	}
	if got := remoteBrief(""); got != "(全部远端)" {
		t.Errorf("remoteBrief(空) = %q", got)
	}
	if got := orDash(""); got != "(当前分支)" {
		t.Errorf("orDash(空) = %q", got)
	}
	if got := timeoutNote(0); got != "不限" {
		t.Errorf("timeoutNote(0) = %q", got)
	}
	if got := timeoutNote(2 * time.Minute); got != "2 分 0 秒" {
		t.Errorf("timeoutNote(2m) = %q", got)
	}
}

func TestHostOfGitURL(t *testing.T) {
	for _, c := range []struct {
		in, want string
	}{
		{"https://github.com/you/books.git", "https://github.com"},
		{"https://caizh:ghp_SECRET@github.com/you/books.git", "https://github.com"}, // 地址里带账号也不外泄
		{"http://192.168.1.9:3000/x/y.git", "http://192.168.1.9:3000"},
		{"git@github.com:you/books.git", "非 http(s) 远端"},
		{"", "（空）"},
		{"https://", "（无 host）"},
	} {
		if got := hostOfGitURL(c.in); got != c.want {
			t.Errorf("hostOfGitURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if strings.Contains(hostOfGitURL("https://u:ghp_SECRET@host/x"), "ghp_SECRET") {
		t.Error("host 里绝不能出现令牌")
	}
}

// 测：GET /api/git/diff 是**只读**接口，不归单飞与超时那套护栏管。
// 三件事一起钉：
//   - 有一次远端操作正在进行时，看 diff 照样 200（读一个文件的 diff 不会与 push/pull 打架）；
//   - 它自己不占用单飞、也不在操作历史里留痕（否则「刚才那次 push 成没成」的现场会被搅混）；
//   - status / diff 都不是走网络的命令，所以 gitExec 那层的自动截止对它们是空转（不加超时是对的）。
func TestHandleGitDiff_NotGatedBySingleFlightAndLeavesNoTrace(t *testing.T) {
	withFreshOps(t)
	dir := t.TempDir()
	withRootDir(t, dir)
	withGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(dir, "ch01.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("写稿件失败: %v", err)
	}
	op, ok := remoteOps.start("pull", "origin", "main", time.Minute)
	if !ok {
		t.Fatal("先占住一次 pull（模拟另一个人正在同步）")
	}

	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("status", "--porcelain", "--", ":(literal)ch01.md").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("diff", "--", ":(literal)ch01.md").Returns("DIFF\n", "", nil).Once()

	rec := gitDiffCall(t, http.MethodGet, "?path=ch01.md")
	if rec.Code != http.StatusOK {
		t.Fatalf("有人在做远端操作时看 diff 应照样 200，got %d: %s", rec.Code, rec.Body.String())
	}
	if v := decodeJSONMap(t, rec); v["diff"] != "DIFF\n" {
		t.Fatalf("响应不对: %#v", v)
	}
	if got := remoteOps.peekActive(); got != op {
		t.Errorf("diff 不该换掉或顶掉进行中的操作（前 %v / 后 %v）", op, got)
	}
	if recent, _ := remoteOps.snapshot()["recent"].([]map[string]any); len(recent) != 0 {
		t.Errorf("只读的 diff 不该在操作历史里留痕: %v", recent)
	}
	for _, args := range [][]string{{"status", "--porcelain", "--", "x"}, {"diff", "--", "x"}, {"diff", "--cached", "--", "x"}} {
		if isNetworkGitCommand(args) {
			t.Errorf("%v 不该被判成走网络的命令（那才会挂上截止与现场）", args)
		}
	}
}
