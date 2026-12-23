//go:build !windows

// 大小写敏感平台上的「物理路径包含」判定。见 pathcase_windows.go 的对照实现，
// 以及 util.go 里 symlinkEscapeWith 的用法说明。

package main

import (
	"os"
	"strings"
)

// realWithin 判断 child 是否就是 parent，或位于 parent 之内。
// 两侧都应当是 EvalSymlinks 解析过的真实路径，所以这里只比字符串。
//
// 两侧都补一个分隔符再比前缀：不补的话 `/srv/booksX/a.md` 会被算成 `/srv/books` 里面。
// 这里**不**折叠大小写 —— Linux / macOS 上 `/srv/Books` 与 `/srv/books` 是两个目录，
// 折叠会把根外的路径判成根内，方向错不得（宁可误拒，不可误放行）。
func realWithin(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(child+sep, parent+sep)
}
