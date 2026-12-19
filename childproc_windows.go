//go:build windows

// 子进程的进程组与目录属主（Windows 侧）。
//
// Windows 上没有 POSIX 的进程组概念，所以超时只能杀直接子进程（git.exe）。
// 它带起来的 git-remote-http 一类会随管道关闭而自己退出，但**不是立刻**：实测一次
// 「连上但不说话」的 ls-remote 被杀之后，孙进程还会短暂攥着工作目录的句柄（足以让
// t.TempDir 的清理报「文件被占用」）。真要一次清干净得用 Job Object（或 taskkill /T），
// 这里不做：把外部对象/外部命令拉进关键路径不值当，代价只是几秒的滞留，不影响正确性。

package main

import (
	"os"
	"syscall"
)

// childSysAttr 在 Windows 上不需要额外设置。
func childSysAttr() *syscall.SysProcAttr { return nil }

// killChildTree 杀掉直接子进程。
func killChildTree(p *os.Process) string {
	if p == nil {
		return "（进程已退出）"
	}
	_ = p.Kill()
	return "已 Kill 直接子进程（Windows 无 POSIX 进程组）"
}

// childPIDs 在 Windows 上不做进程树枚举（没有 /proc，也没有 POSIX 进程组）；
// git 的孙进程会随管道关闭而自己退出，实践里不产生长期滞留的孤儿。
func descendantPIDs(pid int) []int { return nil }

// reapAdoptedZombies 在 Windows 上是空操作（不是 PID 1 那套过继模型）。
func reapAdoptedZombies(skip int) int { return 0 }

// reapPIDs 在 Windows 上是空操作：不 wait 别人家的进程。
func reapPIDs(pids []int) int { return 0 }

// dirOwner 在 Windows 上不报 uid/gid（不是同一套所有权模型），uid/gid 返回 -1。
func dirOwner(path string) (string, int, int) { return "（Windows：不查 uid/gid）", -1, -1 }
