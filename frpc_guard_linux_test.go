//go:build linux

package main

// frpc_guard_linux.go（//go:build linux）的单元测试：这份文件只在 Linux 上参与编译，
// Pdeathsig 也是 Linux 特有的 syscall.SysProcAttr 字段，别的平台连编译都过不去，
// 所以必须在真正的 Linux 环境里跑（Windows 上跑 docker/golang 容器即可）。
//
// 两个分支都覆盖：
//   - cmd.Start() 成功 → cmd.SysProcAttr.Pdeathsig == SIGTERM、note 里带子进程 pid、err 为 nil；
//   - cmd.Start() 失败 → 错误原样透传（同一个 error 对象）、note 为空串。
//
// 成功分支用无害真进程 /bin/true（忽略参数、立刻以 0 退出，绝不是 frpc），
// 用例结束前显式 cmd.Wait() 收尸，不留僵尸、也不留孤儿。
//
// 设计如此、不必也不应处理的副作用：startFrpcProcess 内部那个 goroutine 会
// runtime.LockOSThread() 之后 select {} 永久挂住 —— goroutine 一退出，被锁死的 OS 线程就
// 会被终止，PDEATHSIG 会在我们还活得好好的时候提前生效，所以它**必须**永不退出。
// 因此用例不去 join 它、也无法 join 它；测试进程退出时这个 parked 线程自然消失。
//
// 跑法（必须带 -gcflags=all=-l，否则打桩不生效）：
//
//	go test -count=1 -gcflags=all=-l -coverprofile=/tmp/cov.out ./...
//	go tool cover -func=/tmp/cov.out | grep frpc_guard_linux.go

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/zhongjie-cai/gomocker/v2"
)

// 分支：真起一个无害子进程 → Pdeathsig=SIGTERM 已挂上、note 含 pid、err 为 nil；收尾 Wait 收尸。
func TestStartFrpcProcess_linuxSuccessSetsPdeathsigAndNotesPid(t *testing.T) {
	bin, err := exec.LookPath("/bin/true")
	if err != nil {
		t.Fatalf("本用例需要 Linux 自带的 /bin/true 当哑子进程: %v", err)
	}
	cmd := exec.Command(bin, "-c", "not-frpc.toml") // /bin/true 忽略参数，立刻退出

	note, err := startFrpcProcess(cmd)
	if err != nil {
		t.Fatalf("Start 成功时应无错误, got %v", err)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr 应已被设置（Pdeathsig 靠它传给内核）")
	}
	if cmd.SysProcAttr.Pdeathsig != syscall.SIGTERM {
		t.Fatalf("Pdeathsig = %v, want SIGTERM", cmd.SysProcAttr.Pdeathsig)
	}
	if cmd.Process == nil {
		t.Fatal("Start 成功后应有真实进程句柄")
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		t.Fatalf("子进程 pid 不合理: %d", pid)
	}
	if !strings.Contains(note, "PDEATHSIG=SIGTERM") {
		t.Fatalf("note 应说明已设 PDEATHSIG=SIGTERM, got %q", note)
	}
	if !strings.Contains(note, strconv.Itoa(pid)) {
		t.Fatalf("note 应含子进程 pid %d, got %q", pid, note)
	}

	// 收尸：真 Wait（本用例没打桩），/bin/true 早就退了，这里不会卡。
	// 注意别去 join 那个 LockOSThread + select{} 的 goroutine——它按设计永不退出。
	if waitErr := cmd.Wait(); waitErr != nil {
		t.Fatalf("/bin/true 应干净退出, got %v", waitErr)
	}
	if st := cmd.ProcessState; st == nil || !st.Exited() || st.ExitCode() != 0 {
		t.Fatalf("/bin/true 退出状态不对: %v", st)
	}
}

// 分支：可执行文件不存在 → cmd.Start() 的错误原样透传、note 为空串，且没有进程句柄。
func TestStartFrpcProcess_linuxStartFailsPropagatesError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-frpc")
	cmd := exec.Command(missing, "-c", "frpc.toml")

	note, err := startFrpcProcess(cmd)
	if err == nil {
		t.Fatal("不存在的可执行文件应报错")
	}
	if note != "" {
		t.Fatalf("失败时 note 应为空串, got %q", note)
	}
	if !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("错误应是 fork/exec 找不到文件（ENOENT）, got %v", err)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Fatalf("错误里应带上那个不存在的路径 %q, got %v", missing, err)
	}
	if cmd.Process != nil {
		t.Fatal("启动失败不该留下进程句柄")
	}
	// SysProcAttr 在 Start 之前就设好，失败路径也一样（调用方可以直接复用 cmd）。
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig != syscall.SIGTERM {
		t.Fatalf("失败路径也应已设 Pdeathsig=SIGTERM, got %+v", cmd.SysProcAttr)
	}
}

// 分支：打桩 (*exec.Cmd).Start 造一个自定义错误 → 拿到的是同一个 error 对象（严格：只被调一次）。
// 用 Mock 时 Expects 的第一个参数是接收者实例，这里就是传进去的那个 cmd。
func TestStartFrpcProcess_linuxStartErrorIsSameObject(t *testing.T) {
	m := gomocker.NewMocker(t)
	cmd := exec.Command("/bin/true", "-c", "frpc.toml") // 绝不真启动：Start 已打桩
	startErr := errors.New("fork/exec /usr/bin/frpc: permission denied（模拟）")
	m.Mock((*exec.Cmd).Start).Expects(cmd).Returns(startErr).Once()

	note, err := startFrpcProcess(cmd)
	if err != startErr {
		t.Fatalf("错误应原样透传同一个 error 对象, got %v (%T)", err, err)
	}
	if note != "" {
		t.Fatalf("失败时 note 应为空串, got %q", note)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig != syscall.SIGTERM {
		t.Fatalf("应已设 Pdeathsig=SIGTERM, got %+v", cmd.SysProcAttr)
	}
}
