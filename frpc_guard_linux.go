//go:build linux

package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"syscall"
)

// Linux 上收 frpc 有两条路：
//   1) 正常退出（Ctrl+C / docker stop 的 SIGTERM / 终端断开的 SIGHUP）→ main 里的信号分支主动 Kill；
//   2) 被 kill -9、OOM、崩溃这类不会送信号的死法 → 靠内核的 prctl(PR_SET_PDEATHSIG)：
//      父进程（准确说是「创建子进程的那个线程」）一消失，内核立刻给 frpc 发 SIGTERM。
//
// 第 2 条的坑：PDEATHSIG 盯的是**线程**，而 Go 运行时会回收空闲 OS 线程。
// 如果 fork 用的是一个随后就被回收的普通线程，frpc 会在我们还活得好好的时候被误杀。
// 所以这里专门起一个「锁死自己的线程、且永不退出」的 goroutine 来 fork，
// 代价是常驻一个 parked 线程，换来的是 PDEATHSIG 只会真的在进程退出时触发。
//
// frpc 自己处理 SIGTERM（会干净地断开隧道），所以用 SIGTERM 而不是 SIGKILL。

// startFrpcProcess 按 Linux 的方式启动 frpc 子进程；返回的 note 只用于打日志。
func startFrpcProcess(cmd *exec.Cmd) (string, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}

	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // fork 用的线程从此不还给运行时
		started <- cmd.Start()
		select {} // 永不退出：goroutine 一退出，锁着的线程会被终止，PDEATHSIG 就会提前生效
	}()
	if err := <-started; err != nil {
		return "", err
	}
	return fmt.Sprintf("已设 PDEATHSIG=SIGTERM：本进程一消失（含 kill -9 / OOM / 崩溃），内核就把 frpc (pid %d) 收掉", cmd.Process.Pid), nil
}
