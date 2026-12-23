//go:build windows

// 大小写不敏感平台上的「物理路径包含」判定。见 pathcase_unix.go 的对照实现，
// 以及 util.go 里 symlinkEscapeWith 的用法说明。

package main

import (
	"os"
	"strings"
)

// realWithin 判断 child 是否就是 parent，或位于 parent 之内。
//
// Windows 上不能原样比字符串：用户 `-root c:\books` 写的是小写盘符，
// 而 EvalSymlinks 吐出来的是 `C:\books`（还可能带 8.3 短名的差异）。
// 按大小写敏感比的结果是「每一次保存都被判成越界」—— 那是会把人逼疯的假阳性，
// 所以这一侧按大小写无关比较（NTFS 本身就是这样）。
// 补分隔符那一条与 unix 侧同理：`C:\booksX\a.md` 不算在 `C:\books` 里面。
func realWithin(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	sep := strings.ToLower(string(os.PathSeparator))
	return strings.HasPrefix(strings.ToLower(child+sep), strings.ToLower(parent+sep))
}
