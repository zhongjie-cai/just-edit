//go:build !windows

// 子进程的进程组与目录属主（Linux / macOS）。
//
// 为什么要有这一份：git 干活时会另起 git-remote-http、git-lfs 这些孙进程。
// 只杀 git 本身，它们会留在容器里继续占着 TCP 连接 —— 实测「对端不说话」的那次 push
// 在浏览器放弃之后，`ps aux` 里 git、git remote-http、git-remote-http 三个进程还活着。
// 所以让每个 git 子进程自成一个进程组，超时时一次把整组收掉。

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// childSysAttr 让子进程自成一个进程组（Setpgid）。
func childSysAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// killChildTree 杀掉整组；杀不动就退回只杀直接子进程。返回值是一句给日志的说明。
func killChildTree(p *os.Process) string {
	if p == nil {
		return "（进程已退出）"
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err == nil {
		return fmt.Sprintf("已按进程组 SIGKILL（pid/pgid %d，含 git-remote-http 等孙进程）", p.Pid)
	}
	_ = p.Kill()
	return fmt.Sprintf("进程组 SIGKILL 失败，退回单进程 Kill（pid %d）", p.Pid)
}

// taskChildren 读 /proc/<pid>/task/<tid>/children（一个线程的直接子进程列表）。
func taskChildren(pid, tid string) []int {
	b, err := os.ReadFile(filepath.Join("/proc", pid, "task", tid, "children"))
	if err != nil {
		return nil
	}
	out := []int{}
	for _, f := range strings.Fields(string(b)) {
		if n, err := strconv.Atoi(f); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

// directChildPIDs 列出某个进程的直接子进程。
func directChildPIDs(pid int) []int {
	base := filepath.Join("/proc", strconv.Itoa(pid), "task")
	dirs, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	out := []int{}
	for _, d := range dirs {
		out = append(out, taskChildren(strconv.Itoa(pid), d.Name())...)
	}
	return out
}

// descendantPIDs  breadth-first 列出一个进程的**全部后代**（限深 5 层、最多 64 个）。
// 只记直接子进程不够：实测一次 push 的进程树是 git → `git remote-http` → `git-remote-http`，
// 杀完整组之后两头都会被过继给 PID 1（也就是本进程），漏掉哪个就在 ps 里僵尸一个。
func descendantPIDs(pid int) []int {
	seen := map[int]bool{}
	level := []int{pid}
	for depth := 0; depth < 5 && len(level) > 0; depth++ {
		next := []int{}
		for _, p := range level {
			for _, c := range directChildPIDs(p) {
				if seen[c] || len(seen) >= 64 {
					continue
				}
				seen[c] = true
				next = append(next, c)
			}
		}
		level = next
	}
	out := make([]int, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	return out
}

// procIsZombie 读 /proc/<pid>/stat 的状态字段（comm 里可能有空格与括号，所以从最后一个 ) 之后数）。
// 返回 1 = 僵尸，0 = 活着，-1 = 读不到。
func procIsZombie(pid int) int {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return -1
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return -1
	}
	if s[i+2] == 'Z' {
		return 1
	}
	return 0
}

// reapAdoptedZombies 收掉挂在我们名下、已经死了但没人 wait 的进程。
//
// 只在「本进程就是容器里的 PID 1」时才需要：那时 git 的孙进程（git remote-http 之类）
// 一死就被过继给本进程，没人 wait 就永远僵尸在 ps 里 —— 实测一次普通 push 就会留一个 [git]。
// 两条护栏：别的 git 命令在飞时不做（会抢走 exec 正在等的退出状态），以及 skip 掉 frpc 的 pid。
func reapAdoptedZombies(skip int) int {
	if os.Getpid() != 1 || activeGitCmds.Load() > 0 {
		return 0
	}
	n := 0
	for _, pid := range directChildPIDs(1) {
		if pid == skip || procIsZombie(pid) != 1 {
			continue
		}
		var ws syscall.WaitStatus
		if done, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil); done == pid && err == nil {
			n++
		}
	}
	return n
}

// reapPIDs 把已经被过继给我们的进程收掉（SIGKILL 之后它们通常已经死了，只是没人 wait）。
// 只 wait 这些**点名**的 pid，不用 Wait4(-1)：那会跟 exec 自己的 wait 抢退出状态。
// 要分几轮：孙进程要等它的父亲先被收掉才轮到我们去 wait，那时 Wait4 会先回 ECHILD。
func reapPIDs(pids []int) int {
	pending := pids
	reaped := 0
	for round := 0; round < 8 && len(pending) > 0; round++ {
		still := []int{}
		for _, pid := range pending {
			var ws syscall.WaitStatus
			done, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
			switch {
			case done == pid:
				reaped++
			case err == syscall.ESRCH:
				// 已经不存在（不是我们的孩子，也不会再是）
			default:
				// ECHILD（还没过继过来）等临时情况：下一轮再试
				still = append(still, pid)
			}
		}
		pending = still
		if len(pending) > 0 {
			time.Sleep(40 * time.Millisecond)
		}
	}
	return reaped
}

// dirOwner 报一个目录的属主 uid/gid。容器里 git 拒绝干活（dubious ownership）的根因
// 就是它与运行用户不一致，所以启动时先把它记下来，省得每次都靠报错文案反推。
// 取不到时 uid/gid 返回 -1。
func dirOwner(path string) (string, int, int) {
	st, err := os.Stat(path)
	if err != nil {
		return "（取不到：" + err.Error() + "）", -1, -1
	}
	if d, ok := st.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("uid=%d gid=%d", d.Uid, d.Gid), int(d.Uid), int(d.Gid)
	}
	return "（无 uid 信息）", -1, -1
}
