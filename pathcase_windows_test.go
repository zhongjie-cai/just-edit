//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 测：Windows 侧的包含判定按大小写无关 —— 用户写 `-root c:\books`，EvalSymlinks 吐 `C:\books`，
// 按敏感比会把每一次正常保存都判成越界（假阳性比漏拦更糟，因为它直接功能不可用）。
func TestRealWithin_windowsIsCaseInsensitive(t *testing.T) {
	inside := [][2]string{
		{`C:\books`, `C:\books`},
		{`C:\books`, `C:\books\a.md`},
		{`c:\books`, `C:\BOOKS\sub\a.md`}, // 用户给的小写盘符 vs 解析出来的大写
		{`C:\BOOKS`, `c:\books\a.md`},     // 反向也一样
		{filepath.VolumeName(t.TempDir()), t.TempDir()},
	}
	for _, c := range inside {
		if !realWithin(c[0], c[1]) {
			t.Errorf("realWithin(%q, %q) = false, want true（Windows 上大小写不该拦自己人）", c[0], c[1])
		}
	}

	outside := [][2]string{
		{`C:\books`, `C:\booksX\a.md`}, // 补分隔符才不会被同前缀的兄弟目录混进来
		{`C:\books`, `C:\other\a.md`},
		{`C:\books\a.md`, `C:\books`}, // 方向不能反
		{"", `C:\books\a.md`},
		{`C:\books`, ""},
	}
	for _, c := range outside {
		if realWithin(c[0], c[1]) {
			t.Errorf("realWithin(%q, %q) = true, want false", c[0], c[1])
		}
	}

	if !realWithin(`C:\`, `C:\`) {
		t.Errorf("根目录自身应当算在自己之内（分隔符 %q）", string(os.PathSeparator))
	}
}
