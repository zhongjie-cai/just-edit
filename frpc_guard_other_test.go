//go:build !linux

package main

// frpc_guard_other.go（//go:build !linux，当前 Windows 平台编译的那份）的单元测试。
// startFrpcProcess 只有一行：return "", cmd.Start()。
// 打桩 (*exec.Cmd).Start，绝不允许真的拉起 frpc。
//
// 注意：frpc_guard_linux.go 带 //go:build linux 标签，当前平台根本不参与编译，
// 无法（也不应）在本机覆盖；它的覆盖需要真正的 Linux 测试环境。这里不改 build tag。
//
// 跑法（必须带 -gcflags=all=-l，否则打桩不生效）：
//
//	go test -gcflags=all=-l -coverprofile=coverage_frp.out github.com/zhongjie-cai/just-edit

import (
	"errors"
	"os/exec"
	"testing"

	"github.com/zhongjie-cai/gomocker/v2"
)

// 分支：cmd.Start() 成功 → note 为空串，error 为 nil（非 Linux 没有 PDEATHSIG 兜底可报）。
func TestStartFrpcProcess_otherStartSucceeds(t *testing.T) {
	m := gomocker.NewMocker(t)
	cmd := exec.Command("frpc", "-c", "frpc.toml") // 只是构造，绝不会被真启动（Start 已打桩）
	m.Stub((*exec.Cmd).Start).Returns(nil).Once()

	note, err := startFrpcProcess(cmd)
	if err != nil {
		t.Fatalf("Start 成功时应无错误, got %v", err)
	}
	if note != "" {
		t.Fatalf("非 Linux 平台 note 应为空串, got %q", note)
	}
}

// 分支：cmd.Start() 失败 → 错误原样透传，note 仍为空串。
func TestStartFrpcProcess_otherStartFails(t *testing.T) {
	m := gomocker.NewMocker(t)
	cmd := exec.Command("frpc", "-c", "frpc.toml")
	startErr := errors.New("fork/exec frpc.exe: 系统找不到指定的文件。（模拟）")
	m.Stub((*exec.Cmd).Start).Returns(startErr).Once()

	note, err := startFrpcProcess(cmd)
	if err != startErr {
		t.Fatalf("错误应原样透传, got %v", err)
	}
	if note != "" {
		t.Fatalf("失败时 note 也应为空串, got %q", note)
	}
}
