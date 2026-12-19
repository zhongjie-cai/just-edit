//go:build !windows

package main

// childproc_unix.go 的单元测试（Linux / macOS 侧，//go:build !windows）。
// 与 frpc_guard_linux_test.go 的「平台分界」同一口径；Windows 那份是 childproc_windows_test.go。
//
// 这半边必须真起进程：它的价值就在「经 /proc 真的枚举进程树、真的按进程组杀、真的收僵尸」，
// 打桩只能把要钉的行为本身钉没。约定（DEVELOP.md「平台分界」）：哑进程按平台选（Linux 用
// sh / sleep / /bin/true），全部经 childSysAttr() 自成进程组，收尾 kill(-pgid) + 没被打桩的
// Wait 收尸，不给后面的用例留僵尸或悬句柄。
//
// reapAdoptedZombies 的收尸主体只在「本进程就是容器里的 PID 1」时才走到 —— 普通 go test 进程
// 物理到不了那几行（CI 的 ubuntu runner 上测试进程也不是 PID 1）。做法：把 os.Getpid 打桩成 1、
// 把 directChildPIDs 打桩成一份点名的过继名单，名单里的僵尸却是**真起真死的真进程**，
// Wait4 真把它收掉 —— 这正是容器里 PID 1 的那段代码在干的事，只是把「谁是 1」借了出来。

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// startGroupShell 以独立进程组起一个 sh 并执行 script，返回 cmd。
// t.Cleanup 里先对整个进程组 SIGKILL（sh 带起来的子子孙孙都在同一组里），再 Wait 收掉 sh 本身。
func startGroupShell(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = childSysAttr()
	if err := cmd.Start(); err != nil {
		t.Fatalf("起 sh 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return cmd
}

// waitForChildren 轮询直到 pid 的直接子进程数不少于 n（3 秒内起不来就失败）。
func waitForChildren(t *testing.T, pid, n int) []int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		kids := directChildPIDs(pid)
		if len(kids) >= n {
			return kids
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 %d 的 %d 个直接子进程超时，实际 %v", pid, n, kids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ---------------- childSysAttr ----------------

func TestChildSysAttr_UnixSetsPgid(t *testing.T) {
	a := childSysAttr()
	if a == nil || !a.Setpgid {
		t.Fatalf("Unix 侧必须给 Setpgid（到点才能按进程组整组杀），实际 %v", a)
	}
}

// ---------------- killChildTree ----------------

func TestKillChildTree_UnixNilProcess(t *testing.T) {
	if got := killChildTree(nil); got != "（进程已退出）" {
		t.Errorf("killChildTree(nil) = %q, want \"（进程已退出）\"", got)
	}
}

func TestKillChildTree_UnixKillsWholeGroup(t *testing.T) {
	cmd := startGroupShell(t, "sleep 41 & sleep 42 & wait")
	kids := waitForChildren(t, cmd.Process.Pid, 2)
	note := killChildTree(cmd.Process)
	if !strings.Contains(note, "已按进程组 SIGKILL") || !strings.Contains(note, strconv.Itoa(cmd.Process.Pid)) {
		t.Fatalf("整组杀成要给带 pid 的说明，实际 %q", note)
	}
	// 真的整组都不在了：sh 与它带起来的 sleep 全部死透（要么被 init 收走读不到，要么已成僵尸）。
	for _, k := range kids {
		deadline := time.Now().Add(3 * time.Second)
		for {
			if z := procIsZombie(k); z != 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("进程组里的孙进程 %d 没被整组杀掉", k)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if err := cmd.Wait(); err == nil {
		t.Errorf("sh 应当是被杀掉的（Wait 应报错）")
	}
}

func TestKillChildTree_UnixFallbackToPlainKill(t *testing.T) {
	// 进程已经被完整回收：pid 不再属于任何进程组，组杀失败必须退回单进程 Kill 那一支。
	cmd := exec.Command("/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("/bin/true 失败: %v", err) // Run 已经把 pid 收掉
	}
	note := killChildTree(cmd.Process)
	if !strings.Contains(note, "进程组 SIGKILL 失败，退回单进程 Kill") {
		t.Errorf("退路分支要说清「组杀失败、退回单杀」，实际 %q", note)
	}
}

// ---------------- taskChildren / directChildPIDs / descendantPIDs ----------------

func TestTaskChildrenAndDirectChildPIDs(t *testing.T) {
	cmd := startGroupShell(t, "sleep 51 & sleep 52 & sleep 53 & wait")
	kids := waitForChildren(t, cmd.Process.Pid, 3)
	pidStr := strconv.Itoa(cmd.Process.Pid)
	tids, err := os.ReadDir(filepath.Join("/proc", pidStr, "task"))
	if err != nil {
		t.Fatalf("读 /proc/%s/task 失败: %v", pidStr, err)
	}
	var viaTask []int
	for _, d := range tids {
		viaTask = append(viaTask, taskChildren(pidStr, d.Name())...)
	}
	if len(viaTask) != 3 {
		t.Errorf("taskChildren 要枚举出 3 个直接子进程，实际 %v", viaTask)
	}
	if len(kids) != 3 {
		t.Errorf("directChildPIDs 要枚举出 3 个直接子进程，实际 %v", kids)
	}

	// 读不到的两处：taskChildren 回 nil，directChildPIDs 回 nil。
	if got := taskChildren("999999999", "999999999"); got != nil {
		t.Errorf("不存在的 task 目录应回 nil，实际 %v", got)
	}
	if got := directChildPIDs(999999999); got != nil {
		t.Errorf("不存在的进程应回 nil，实际 %v", got)
	}
}

func TestDescendantPIDs_FindsGrandchildren(t *testing.T) {
	// 外层 sh 的直接子：sleep61 / shA / sleep64；shA 再带一个 sleep63 —— 只枚举直接子会漏掉 sleep63。
	cmd := startGroupShell(t, "sleep 61 & sh -c 'sleep 63' & sleep 64 & wait")
	kids := waitForChildren(t, cmd.Process.Pid, 3)
	grandKids := waitForChildren(t, kidsOfShA(t, kids), 1)

	all := descendantPIDs(cmd.Process.Pid)
	inSet := map[int]bool{}
	for _, p := range all {
		inSet[p] = true
	}
	for _, p := range append(kids, grandKids...) {
		if !inSet[p] {
			t.Errorf("后代枚举漏了 %d（全部后代 %v）", p, all)
		}
	}
	if len(all) < 4 {
		t.Errorf("至少要有 3 子 + 1 孙，实际 %v", all)
	}
}

// kidsOfShA 从 kids 里找出那个「自己还带着子进程」的 sh（也就是孙进程的父亲）。
func kidsOfShA(t *testing.T, kids []int) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		for _, k := range kids {
			if len(directChildPIDs(k)) > 0 {
				return k
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("没找到带孙进程的那个 sh（kids=%v）", kids)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDescendantPIDs_CapsAt64(t *testing.T) {
	// 69 个直接子 + 收尾的 sleep 99：超过限深内的 64 个封顶，多出来的必须被 seen 上限拦下。
	cmd := startGroupShell(t, "i=0; while [ $i -lt 69 ]; do sleep 30$i & i=$((i+1)); done; sleep 99 & wait")
	waitForChildren(t, cmd.Process.Pid, 70)
	all := descendantPIDs(cmd.Process.Pid)
	if len(all) != 64 {
		t.Errorf("后代封顶应是 64，实际 %d", len(all))
	}
}

// ---------------- procIsZombie ----------------

func TestProcIsZombie_LiveGoneAndMalformed(t *testing.T) {
	live := startGroupShell(t, "sleep 71")
	if got := procIsZombie(live.Process.Pid); got != 0 {
		t.Errorf("活着的进程应回 0，实际 %d", got)
	}
	if got := procIsZombie(999999999); got != -1 {
		t.Errorf("读不到的进程应回 -1，实际 %d", got)
	}

	// 真僵尸：孩子退出而没人 Wait，/proc 里状态就是 Z。
	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = childSysAttr()
	if err := cmd.Start(); err != nil {
		t.Fatalf("起 /bin/true 失败: %v", err)
	}
	pid := cmd.Process.Pid
	deadline := time.Now().Add(3 * time.Second)
	for procIsZombie(pid) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("等 %d 变僵尸超时", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := procIsZombie(pid); got != 1 {
		t.Fatalf("退出未回收的孩子应读到僵尸态 1，实际 %d", got)
	}
	// 收掉它：之后连 /proc 都读不到（-1）。收尾故意不碰 cmd.Wait（已被 Wait4 收回）。
	var ws syscall.WaitStatus
	if done, err := syscall.Wait4(pid, &ws, 0, nil); done != pid || err != nil {
		t.Fatalf("Wait4(%d) = (%d, %v)", pid, done, err)
	}
	if got := procIsZombie(pid); got != -1 {
		t.Errorf("收回之后应读不到（-1），实际 %d", got)
	}

	// stat 内容畸形（最后一个括号后面没东西）：真 /proc 不会这样，只能把 ReadFile 打桩造。
	m := gomocker.NewMocker(t)
	m.Stub(os.ReadFile).Returns([]byte("1234 (broken"), nil).Once()
	if got := procIsZombie(4242); got != -1 {
		t.Errorf("畸形 stat 要回 -1，实际 %d", got)
	}
}

// ---------------- reapPIDs ----------------

func TestReapPIDs_RealsAndUnreachable(t *testing.T) {
	// 真僵尸收尸：Wait 过一遍才能确认「只有 reapPIDs 把它收掉」。
	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = childSysAttr()
	if err := cmd.Start(); err != nil {
		t.Fatalf("起 /bin/true 失败: %v", err)
	}
	pid := cmd.Process.Pid
	deadline := time.Now().Add(3 * time.Second)
	for procIsZombie(pid) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("等 %d 变僵尸超时", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := reapPIDs([]int{pid}); got != 1 {
		t.Errorf("真僵尸应被收掉 1 个，实际 %d", got)
	}
	if got := procIsZombie(pid); got != -1 {
		t.Errorf("收掉之后 procIsZombie 应读不到，实际 %d", got)
	}

	// 还活着的自家孩子：Wait4 立刻回 (0,nil)，走「下一轮再试」，8 轮之后放弃且一个没收到。
	live := startGroupShell(t, "sleep 81")
	if got := reapPIDs([]int{live.Process.Pid}); got != 0 {
		t.Errorf("活着的孩子不该被算成收掉，实际 %d", got)
	}

	// ESRCH（pid 压根不存在）：真 wait4 对非自家进程只回 ECHILD，这一支只能打桩 Wait4 造。
	m := gomocker.NewMocker(t)
	m.Stub(syscall.Wait4).Returns(0, syscall.ESRCH).Once()
	if got := reapPIDs([]int{424242}); got != 0 {
		t.Errorf("ESRCH 那一支不该计数，实际 %d", got)
	}
}

// ---------------- reapAdoptedZombies ----------------

func TestReapAdoptedZombies_Guards(t *testing.T) {
	if os.Getpid() == 1 {
		t.Skip("本进程就是 PID 1（容器 init 位置），「不是 PID 1 就不收」这条护栏不适用")
	}
	if got := reapAdoptedZombies(0); got != 0 {
		t.Errorf("普通测试进程不是 PID 1，应直接回 0，实际 %d", got)
	}
	activeGitCmds.Add(1)
	defer activeGitCmds.Add(-1)
	if got := reapAdoptedZombies(0); got != 0 {
		t.Errorf("有别的 git 在飞时不能抢它的退出状态，应回 0，实际 %d", got)
	}
}

func TestReapAdoptedZombies_ReapsAdoptedZombie(t *testing.T) {
	// 先排干之前真跑过 git 的用例留下的延迟收尸（400ms / 2s 的 AfterFunc），
	// 它们会调 os.Getpid，会把下面的桩提前消耗掉。
	time.Sleep(2200 * time.Millisecond)

	// 真起两个进程：一个活着的（点名 skip，绝不该被碰），一个退出的真僵尸。
	live := exec.Command("sh", "-c", "sleep 91")
	live.SysProcAttr = childSysAttr()
	if err := live.Start(); err != nil {
		t.Fatalf("起 live 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = live.Process.Kill()
		_ = live.Wait()
	})
	zom := exec.Command("/bin/true")
	zom.SysProcAttr = childSysAttr()
	if err := zom.Start(); err != nil {
		t.Fatalf("起 /bin/true 失败: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for procIsZombie(zom.Process.Pid) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("等 %d 变僵尸超时", zom.Process.Pid)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 「本进程是 PID 1」与「过继名单」借打桩摆出来；僵尸与 Wait4 是真的。
	// 名单里再塞一个不存在的 pid，钉「procIsZombie 读不到 → 不算僵尸 → 跳过」。
	m := gomocker.NewMocker(t)
	m.Stub(os.Getpid).Returns(1).Once()
	m.Stub(directChildPIDs).Returns([]int{live.Process.Pid, zom.Process.Pid, 999999999}).Once()
	if got := reapAdoptedZombies(live.Process.Pid); got != 1 {
		t.Errorf("该收掉的只有那一个真僵尸（live 被 skip，幽灵读不到），实际 %d", got)
	}
	if got := procIsZombie(zom.Process.Pid); got != -1 {
		t.Errorf("僵尸应已被 Wait4 收回，实际还能读到 %d", got)
	}
	if procIsZombie(live.Process.Pid) != 0 {
		t.Error("被 skip 点名的进程绝不该被动到")
	}
}

// ---------------- dirOwner ----------------

// fakeFileInfoNoStatT 的 Sys() 不给 *syscall.Stat_t：模拟「拿不到 uid 信息」的文件系统。
type fakeFileInfoNoStatT struct{ os.FileInfo }

func (fakeFileInfoNoStatT) Sys() any { return "not-a-stat-t" }

func TestDirOwner_Unix(t *testing.T) {
	dir := t.TempDir()
	desc, uid, gid := dirOwner(dir)
	if uid != os.Getuid() {
		t.Errorf("临时目录的属主 uid 应是当前用户：%d vs %d", uid, os.Getuid())
	}
	if gid < 0 || !strings.Contains(desc, "uid=") || !strings.Contains(desc, "gid=") {
		t.Errorf("说明里要带 uid= 与 gid=，实际 %q", desc)
	}

	bad := filepath.Join(dir, "definitely-missing")
	desc2, u2, g2 := dirOwner(bad)
	if u2 != -1 || g2 != -1 || !strings.Contains(desc2, "取不到") {
		t.Errorf("坏路径要回「取不到」+ -1/-1，实际 %q %d %d", desc2, u2, g2)
	}

	// Sys() 不是 *syscall.Stat_t 的兜底支：真本地文件系统给不出这种 FileInfo，打桩 os.Stat 造。
	m := gomocker.NewMocker(t)
	m.Stub(os.Stat).Returns(fakeFileInfoNoStatT{}, nil).Once()
	desc3, u3, g3 := dirOwner(dir)
	if u3 != -1 || g3 != -1 || !strings.Contains(desc3, "无 uid 信息") {
		t.Errorf("非 Stat_t 要回「无 uid 信息」+ -1/-1，实际 %q %d %d", desc3, u3, g3)
	}
}
