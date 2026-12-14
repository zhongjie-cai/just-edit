//go:build !linux

package main

import (
	"os/exec"
)

// 非 Linux 只保留「正常退出时主动收 frpc」这一条（main 里的 SIGINT / SIGTERM / SIGHUP 分支）。
// 按当前需求不做额外兜底：Windows 没有作业对象兜底，macOS 也没有 PDEATHSIG 可用，
// 所以直接强杀主进程（taskkill /F、kill -9）时仍可能留下 frpc，需要手工清理。
func startFrpcProcess(cmd *exec.Cmd) (string, error) { return "", cmd.Start() }
