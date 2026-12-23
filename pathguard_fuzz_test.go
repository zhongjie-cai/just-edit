package main

// 安全守卫的模糊测试（REVIEW_CODING.md 里建议补的那一块）。
//
// 为什么值得 fuzz：resolve / inReservedDir / realWithin 都是「输入任意字符串、必须有确定结论」
// 的纯函数，没有磁盘、没有网络，随机字符串撞一次的成本几乎为零，而它们挡的正是目录穿越这类
// 一旦漏了就是一发不可收拾的问题。
//
// 常规 `go test` 只跑下面的种子语料（f.Fuzz 在短模式下退化成普通用例，所以覆盖率也计入）。
// 真跑一轮随机输入：
//
//	go test -gcflags=all=-l -run FuzzResolve -fuzz FuzzResolveKeepsPathsInsideRoot -fuzztime=60s
//	go test -gcflags=all=-l -run FuzzInReserved -fuzz FuzzInReservedDirNeverMissesReservedPrefix -fuzztime=60s
//	go test -gcflags=all=-l -run FuzzRealWithin -fuzz FuzzRealWithinContainment -fuzztime=60s
//
// 撞出来的输入会自动落到 testdata/fuzz/FuzzXxx/，从此变成永久回归用例（提交进来）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fuzzGuardRoot 每个 fuzz 进程算一次稿件根（每条输入都建 TempDir 会让一轮跑不完）。
// withRootDir 改的是全局 rootDir：fuzz 的 worker 是各自独立的进程，进程内串行，不冲突。
func fuzzGuardRoot(f *testing.F) string {
	f.Helper()
	root, err := filepath.Abs(filepath.Join(f.TempDir(), "books"))
	if err != nil {
		f.Fatalf("取绝对路径失败: %v", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		f.Fatalf("建稿件根失败: %v", err)
	}
	return root
}

// 不变量：resolve 只要返回成功，结果就必须仍在根内、且不残留 ".." 段；
// 返回失败时只可能是那两句已知文案（别把 panic 或奇怪的错误文案带上线）。
func FuzzResolveKeepsPathsInsideRoot(f *testing.F) {
	seeds := []string{
		"a.md", "sub/a.md", "  /a.md  ", `sub\a.md`,
		"..", ".", "/", "//", "\\", "..\\",
		"../a.md", "../../a.md", "a/../../b/../../c.md", "./a/../../..",
		"..%2fa.md", "%2e%2e/a.md", "....//a.md", "a/./b", "a//b",
		"C:/Windows/win.ini", `C:\Windows\win.ini`, `\\server\share\a.md`, "/etc/hosts",
		"./.just-edit/x.md.annotations.json", ".git/config", ".GIT/config",
		"中文/稿件.md", "a\x00b", "\u0000/../x.md", "\u202e../x.md", // 双向覆盖 / NUL / RTL
		strings.Repeat("../", 60) + "x.md",
		"overlong/" + strings.Repeat("x", 500) + ".md",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	root := fuzzGuardRoot(f)
	sep := string(os.PathSeparator)
	f.Fuzz(func(t *testing.T, rel string) {
		withRootDir(t, root)

		abs, err := resolve(rel)
		if err != nil {
			switch err.Error() {
			case "empty path", "path escapes root":
				return
			default:
				t.Fatalf("resolve(%q) 返回了意外的错误文案 %q", rel, err.Error())
			}
		}
		if abs != root && !strings.HasPrefix(abs, root+sep) {
			t.Fatalf("resolve(%q) = %q，落在稿件根 %q 之外却没报错", rel, abs, root)
		}
		for _, seg := range strings.Split(strings.TrimPrefix(abs, root), sep) {
			if seg == ".." {
				t.Fatalf("resolve(%q) = %q 里残留 \"..\" 段：Clean 没做到位", rel, abs)
			}
		}
		// 同一份字符串，两套守卫不能打架：resolve 认出来的「保留目录内」路径必须被 inReservedDir 拦住。
		for _, name := range reservedDirNames {
			prefix := filepath.Join(root, name)
			if abs == prefix || strings.HasPrefix(abs, prefix+sep) {
				if !inReservedDir(abs) {
					t.Fatalf("resolve(%q) = %q 在保留目录 %s 内，inReservedDir 却放行", rel, abs, name)
				}
			}
		}
	})
}

// 不变量：路径按字符串算确实落在 .just-edit / .git 之内时，inReservedDir 一定拦得住
// （大小写变体只可能让它拦得更多，所以这个方向与平台大小写规则无关）。
func FuzzInReservedDirNeverMissesReservedPrefix(f *testing.F) {
	seeds := []string{
		".just-edit", ".just-edit/x", ".just-edit/deep/deeper/x.md",
		".git", ".git/config", ".git/objects/ab/cd", ".git/../a.md", "a/.git/x",
		".GIT/CONFIG", ".Just-Edit/x", ".just-editX/x", "just-edit/x", ".gitignore",
		"./.git/config", ".git//config", ".git/./config", ".git/", ".just-edit/",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	root := fuzzGuardRoot(f)
	sep := string(os.PathSeparator)
	f.Fuzz(func(t *testing.T, rel string) {
		withRootDir(t, root)

		abs := filepath.Join(root, rel) // Join 会 Clean，越界的 .. 自己就被消掉了
		for _, name := range reservedDirNames {
			prefix := filepath.Join(root, name)
			if abs == prefix || strings.HasPrefix(abs, prefix+sep) {
				if !inReservedDir(abs) {
					t.Fatalf("inReservedDir(%q) 放行了保留目录 %s 内的路径（rel = %q）", abs, name, rel)
				}
			}
		}
	})
}

// 不变量：包含判定既不能漏（自己 / 自己下面要算），也不能宽（同前缀的兄弟目录不算）。
// 这一条在两侧平台上都成立，所以能共用一份 fuzz 语料。
func FuzzRealWithinContainment(f *testing.F) {
	seeds := [][2]string{
		{"/srv/books", "/srv/books"},
		{"/srv/books", "/srv/books/a.md"},
		{"/srv/books", "/srv/booksX/a.md"},
		{"/srv/books", "/srv/books2/a.md"},
		{"/srv/books", "/srv"},
		{"", "/x"},
		{"/x", ""},
		{`C:\books`, `C:\books\x.md`},
		{"/srv/books/", "/srv/books"},
		{"/", "/etc"},
		{"/srv/中文", "/srv/中文/稿.md"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1])
	}
	sep := string(os.PathSeparator)
	f.Fuzz(func(t *testing.T, parent, child string) {
		if parent == "" || child == "" {
			if realWithin(parent, child) {
				t.Fatalf("realWithin(%q, %q) = true，空路径一侧必须算不包含", parent, child)
			}
			return
		}
		if !realWithin(parent, parent) {
			t.Fatalf("realWithin(p, p) 应当为 true：%q", parent)
		}
		if !realWithin(parent, parent+sep+"a.md") {
			t.Fatalf("realWithin(%q, %q) 应当为 true（下面的文件当然在里面）", parent, parent+sep+"a.md")
		}
		if realWithin(parent, parent+"X") {
			t.Fatalf("realWithin(%q, %q) 应当为 false：同前缀的兄弟目录不是里面", parent, parent+"X")
		}
	})
}
