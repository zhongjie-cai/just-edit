//go:build windows

package main

// childproc_windows.go 的单元测试（Windows 侧，//go:build windows）。
//
// 平台分界与 frpc_guard_linux_test.go / frpc_guard_other_test.go 同一口径：
// 这份只在 Windows 编译，Linux 侧那份是 childproc_unix_test.go（//go:build !windows）。
//
// Windows 是「空实现」的那半边：没有 POSIX 进程组、没有 /proc 枚举、没有 PID 1 过继收尸模型。
// 这些用例钉的是：空实现确实回空值（别哪天悄悄变成非空），以及 killChildTree 在
// 「进程已退出」与「进程还在」两种情况下各给出什么说明。真起子进程按 DEVELOP.md 的约定
// 用哑进程（Windows 用 ping），收尾用没被打桩的 (*exec.Cmd).Wait 收尸，不留悬句柄。

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestChildSysAttr_WindowsReturnsNil(t *testing.T) {
	if got := childSysAttr(); got != nil {
		t.Fatalf("Windows 没有进程组概念，childSysAttr 应返回 nil，实际 %v", got)
	}
}

func TestKillChildTree_WindowsNilProcess(t *testing.T) {
	if got := killChildTree(nil); got != "（进程已退出）" {
		t.Errorf("killChildTree(nil) = %q, want \"（进程已退出）\"", got)
	}
}

func TestKillChildTree_WindowsKillsLiveChild(t *testing.T) {
	cmd := exec.Command("ping", "-n", "30", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("起哑进程失败: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait() // 收尸：不留活着的哑进程过夜
	})
	got := killChildTree(cmd.Process)
	if !strings.Contains(got, "已 Kill 直接子进程") || !strings.Contains(got, "Windows 无 POSIX 进程组") {
		t.Errorf("杀掉活着的直接子进程要给出这句说明，实际 %q", got)
	}
}

func TestDescendantPIDs_WindowsAlwaysNil(t *testing.T) {
	if got := descendantPIDs(os.Getpid()); got != nil {
		t.Errorf("Windows 不做进程树枚举，应返回 nil，实际 %v", got)
	}
}

func TestReapHelpers_WindowsAreNoops(t *testing.T) {
	if got := reapAdoptedZombies(0); got != 0 {
		t.Errorf("Windows 不是 PID 1 过继模型，reapAdoptedZombies 应恒 0，实际 %d", got)
	}
	if got := reapPIDs([]int{4242, 4243}); got != 0 {
		t.Errorf("Windows 不 wait 别人家的进程，reapPIDs 应恒 0，实际 %d", got)
	}
}

func TestDirOwner_WindowsDoesNotReportUid(t *testing.T) {
	desc, uid, gid := dirOwner(t.TempDir())
	if uid != -1 || gid != -1 {
		t.Errorf("Windows 上没有 uid/gid 所有权模型，应回 -1/-1，实际 %d/%d", uid, gid)
	}
	if !strings.Contains(desc, "不查 uid/gid") {
		t.Errorf("说明里要写明不查 uid/gid，实际 %q", desc)
	}
	// 同一个说明与路径无关（不查文件系统，所以坏路径也不会多给一条错误）。
	desc2, u2, g2 := dirOwner(t.TempDir() + `\definitely-missing`)
	if desc2 != desc || u2 != -1 || g2 != -1 {
		t.Errorf("坏路径应与好路径同形: %q %d %d", desc2, u2, g2)
	}
}
