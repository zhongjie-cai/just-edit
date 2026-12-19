package main

// gitExec 的「到点杀」路径的单元测试：
//   - cmd.Cancel 回调整段（记孙进程名单 + 一句怎么杀的说明）；
//   - childSysAttr 注入 cmd.SysProcAttr 那一行（Windows 上 childSysAttr 恒 nil，物理走不到，打桩）；
//   - 「顺带收掉了 N 个 git 孙进程」那行（Windows 上 reapPIDs 恒 0，物理走不到，打桩）。
// 真起真杀的收尸本体在 childproc_unix_test.go 里钉，这里只钉 gitExec 自己的编排。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// TestGitExec_CancelFiresAndKillsWithNote：一次到点的远端命令必须走到 Cancel 回调
// （记下孙进程名单 + 留一句杀法说明），返回的错误里必须包着 context.DeadlineExceeded
// —— 上层分不清「是我们到点杀的」与「被 OOM / 外部杀的」。
//
// 这里把 (*exec.Cmd).Run 打桩，而不是真起 git 再赌 20ms：同一个断言在 Linux 上会真的输掉
// （file:// 的 ls-remote 能在 20ms 内跑完，于是 err == nil），在 Windows 上又一定跑不完。
// 打桩之后两侧都是确定的：先让截止过去，再手动触发挂在 cmd 上的 Cancel（真实情况由 exec 的 watcher 调）。
func TestGitExec_CancelFiresAndKillsWithNote(t *testing.T) {
	withRootDir(t, t.TempDir())
	withGitRepo(t, true)
	buf := captureLogOutput(t)

	m := gomocker.NewMocker(t)
	m.Stub((*exec.Cmd).Run).
		Returns(errors.New("signal: killed")).
		SideEffects(gomocker.ParamSideEffect[*exec.Cmd](0, 1, func(c *exec.Cmd) {
			time.Sleep(30 * time.Millisecond) // 让下面那个 20ms 的截止先过
			if c.Cancel != nil {
				_ = c.Cancel() // exec 自己的 watcher 也可能已经调过一次，两次都得不出事
			}
		})).
		Once()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, _, err := gitExec(ctx, false, "", nil, "", "ls-remote", "--heads", "file:///tmp/nowhere")
	if err == nil {
		t.Fatal("到点被杀的 git 不该返回无错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("错误里必须能认出 DeadlineExceeded，实际: %v", err)
	}
	s := buf.String()
	if !strings.Contains(s, "到达时限，终止进程") {
		t.Errorf("Cancel 回调必须留一句杀法说明:\n%s", s)
	}
	// 这一路没真的 Start 进程，所以 killChildTree 拿到的是 nil —— 必须说「进程已退出」而不是 panic。
	if !strings.Contains(s, "（进程已退出）") {
		t.Errorf("没 Start 过的命令，杀法说明要写成进程已退出:\n%s", s)
	}
	if !strings.Contains(s, "到达时限被中止") {
		t.Errorf("失败行里要写「到达时限被中止」（把包装后的错误打出来）:\n%s", s)
	}
	if !strings.Contains(s, "signal: killed") {
		t.Errorf("包装时不能把 exec 原本那句丢掉:\n%s", s)
	}
}

// TestGitExec_InjectedAttrAndReapedCountLine：childSysAttr 非 nil 时要挂到 SysProcAttr，
// reapPIDs 报回数字时要留一行「顺带收掉了 N 个」——两行在 Windows 上物理走不到
// （attr 恒 nil、reapPIDs 恒 0），Linux 上的真实行为由 childproc_unix_test.go 钉，
// 这里用桩在同一份 gitExec 编排上把两行点亮，顺带钉桩语义本身（非 nil attr 不该弄坏 git 执行）。
func TestGitExec_InjectedAttrAndReapedCountLine(t *testing.T) {
	if _, e := exec.LookPath("git"); e != nil {
		t.Skip("本机没有 git")
	}
	withRootDir(t, t.TempDir())
	m := gomocker.NewMocker(t)
	m.Stub(childSysAttr).Returns(&syscall.SysProcAttr{}).Once()
	m.Stub(reapPIDs).Returns(2).Once()
	buf := captureLogOutput(t)

	out, _, err := runGitCmd(false, "", "--version")
	if err != nil || !strings.Contains(out, "git version") {
		t.Fatalf("挂着注入的 SysProcAttr 也要能正常跑 git --version: out=%q err=%v", out, err)
	}
	if s := buf.String(); !strings.Contains(s, "顺带收掉了 2 个被过继给本进程的 git 孙进程") {
		t.Errorf("reapPIDs 报回的个数要写进日志:\n%s", s)
	}
}

// TestGitExec_RealHangGetsKilledByDeadline：把用户在 NAS 上遇到的那一幕搬进测试 ——
// 一个「TCP 连上但永远不回字节」的远端（本机监听端口，不碰外网），git 会一直等；
// 到点必须由 gitExec 杀掉，并把「是我们杀的」这件事在错误与日志里都写清楚。
//
// 这一条同时钉住两个平台的真实杀法文案（Unix 按进程组、Windows 只 Kill 直接子进程）
// 与 Cancel 里 `cmd.Process != nil` 那一支 —— 打桩的那条用例走不到这一支。
func TestGitExec_RealHangGetsKillsWithPlatformNote(t *testing.T) {
	if _, e := exec.LookPath("git"); e != nil {
		t.Skip("本机没有 git")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("本机连不上 127.0.0.1：%v", err)
	}
	defer ln.Close()
	held := make(chan net.Conn, 8)
	go func() { // 只接受连接，一个字节都不回：这就是「对端不说话」
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case held <- c:
			default:
			}
		}
	}()
	t.Cleanup(func() {
		for {
			select {
			case c := <-held:
				_ = c.Close()
			default:
				return
			}
		}
	})

	t.Setenv(envGitLowSpeed, "0") // 关掉看门狗：这一条要的就是「只能靠截止时间收场」
	// 不用 t.TempDir：Windows 上我们只 Kill 直接子进程，git 的孙进程可能还攥着这个目录的句柄，
	// t.TempDir 的自动清理就会以「文件被占用」挂掉用例（那是平台差异，不是这段逻辑错了）。
	// 这里自己建、尽力清，清不掉也不让用例失败。
	root, err2 := os.MkdirTemp("", "je-hang-")
	if err2 != nil {
		t.Fatal(err2)
	}
	defer os.RemoveAll(root) // 尽力而为
	withRootDir(t, root)
	withGitRepo(t, true)
	buf := captureLogOutput(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err = gitExec(ctx, false, "", nil, "", "ls-remote", "--heads",
		fmt.Sprintf("http://%s/x.git", ln.Addr().String()))
	if err == nil {
		t.Fatal("对端不说话时 git 不该成功")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("到点中止必须能在错误里认出来，实际: %v", err)
	}
	s := buf.String()
	if !strings.Contains(s, "到达时限，终止进程") {
		t.Errorf("要有杀法说明:\n%s", s)
	}
	if runtime.GOOS == "windows" {
		if !strings.Contains(s, "已 Kill 直接子进程") {
			t.Errorf("Windows 上要说清只杀了直接子进程:\n%s", s)
		}
	} else {
		if !strings.Contains(s, "已按进程组 SIGKILL") {
			t.Errorf("Unix 上要按进程组杀并写明:\n%s", s)
		}
	}
	if !strings.Contains(s, "到达时限被中止") {
		t.Errorf("失败行里要写「到达时限被中止」:\n%s", s)
	}
}
