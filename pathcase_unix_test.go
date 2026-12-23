//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 测：unix 侧的包含判定按大小写敏感 —— `/srv/Books` 与 `/srv/books` 是两个目录，
// 折叠大小写会把根外的路径判成根内，那是放行方向上的错，绝不能犯。
func TestRealWithin_unixIsCaseSensitive(t *testing.T) {
	inside := [][2]string{
		{"/srv/books", "/srv/books"},
		{"/srv/books", "/srv/books/a.md"},
		{"/srv/books", "/srv/books/sub/a.md"},
		{filepath.Dir(t.TempDir()), t.TempDir()},
	}
	for _, c := range inside {
		if !realWithin(c[0], c[1]) {
			t.Errorf("realWithin(%q, %q) = false, want true", c[0], c[1])
		}
	}

	outside := [][2]string{
		{"/srv/books", "/srv/booksX/a.md"}, // 补分隔符才不会被同前缀的兄弟目录混进来
		{"/srv/books", "/srv/books2/a.md"},
		{"/srv/books", "/srv/Books/a.md"}, // 大小写不同就是另一个目录
		{"/srv/books", "/SRV/books/a.md"},
		{"/srv/books/a.md", "/srv/books"}, // 方向不能反
		{"", "/srv/books/a.md"},
		{"/srv/books", ""},
	}
	for _, c := range outside {
		if realWithin(c[0], c[1]) {
			t.Errorf("realWithin(%q, %q) = true, want false（大小写与兄弟前缀都不能放行）", c[0], c[1])
		}
	}

	if !realWithin("/", "/") {
		t.Errorf("根目录自身应当算在自己之内（分隔符 %q）", string(os.PathSeparator))
	}
}
