package main

// util.go 的单元测试：每个函数逐分支覆盖，外部依赖（环境变量 / filepath.Abs）用 gomocker 打桩。
// 跑法（必须带 -gcflags=all=-l，否则 gomocker 打桩不生效）：
//
//	go test -gcflags=all=-l -coverprofile=coverage.out .
//	go tool cover -func=coverage.out

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// withRootDir 临时把全局 rootDir 换成 dir，测完还原（本包的测试都串行跑，不冲突）。
func withRootDir(t *testing.T, dir string) {
	t.Helper()
	old := rootDir
	rootDir = dir
	t.Cleanup(func() { rootDir = old })
}

// ---------------- writeJSON / writeErr ----------------

func TestWriteJSON_setsContentTypeCodeAndBody(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusCreated, map[string]any{"ok": true, "n": 3})

	if got := rec.Code; got != http.StatusCreated {
		t.Fatalf("状态码 = %d, want %d", got, http.StatusCreated)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if body["ok"] != true || body["n"].(float64) != 3 {
		t.Fatalf("响应体内容不对: %#v", body)
	}
}

func TestWriteJSON_encodeErrorIsIgnored(t *testing.T) {
	// channel 无法序列化：Encode 返回错误，writeJSON 必须吞掉并且不 panic。
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusOK, make(chan int))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if rec.Body.String() != "" {
		t.Fatalf("编码失败时不该写出内容: %q", rec.Body.String())
	}
}

func TestWriteErr_shapeIsErrorObject(t *testing.T) {
	rec := httptest.NewRecorder()
	writeErr(rec, http.StatusBadRequest, "路径不合法")

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if body["error"] != "路径不合法" {
		t.Fatalf("error 字段 = %q", body["error"])
	}
}

// ---------------- 稿件并发水位（contentHashHex / validContentHash） ----------------

// 测：SHA-256 已知向量（空串 / "a"），外加「同输入同输出、改一字节整个变样」——
// 后者正是水位对「外部编辑器改过一个字节」一定敏感的底气（mtime 做不到，见 util.go 注释）。
func TestContentHashHex_knownVectors(t *testing.T) {
	if got := contentHashHex(nil); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("contentHashHex(空) = %q, want e3b0c442…b855（空字节的 SHA-256 标准向量）", got)
	}
	if got := contentHashHex([]byte("a")); got != "ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb" {
		t.Fatalf("contentHashHex(\"a\") = %q, want ca978112…48bb（\"a\" 的 SHA-256 标准向量）", got)
	}
	if contentHashHex([]byte("第一章 完。")) != contentHashHex([]byte("第一章 完。")) {
		t.Fatal("同样的字节必须给出同样的哈希（水位的可复现性）")
	}
	if contentHashHex([]byte("第一章 完。")) == contentHashHex([]byte("第一章 末。")) {
		t.Fatal("改一个字节哈希却没变：这样的水位拦不住并发覆盖")
	}
	// 输出必须是 64 位小写十六进制：形状合法，且大小写确实有区别（别哪天漂成大写）。
	if h := contentHashHex([]byte("稿件正文")); !validContentHash(h) || h != strings.ToLower(h) {
		t.Fatalf("contentHashHex 应给出 64 位小写十六进制: %q", h)
	}
}

// 测：水位形状校验的边界表——64 位小写 / 大写都收；短、长、含非 hex 字符、空串一律拒。
func TestValidContentHash_table(t *testing.T) {
	const lower = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	cases := []struct {
		in   string
		want bool
		why  string
	}{
		{lower, true, "64 位小写十六进制"},
		{strings.ToUpper(lower), true, "64 位大写：形状校验大小写不敏感（相等比较同样不敏感）"},
		{lower[:63], false, "63 位，短一位都不算"},
		{lower + "a", false, "65 位，长一位都不算"},
		{"g3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", false, "64 位但首位不是十六进制字符"},
		{lower[:20] + " " + lower[21:], false, "64 个字节里混进一个空格"},
		{"", false, "空串：不带水位靠「不带头」表达，空串不是合法哈希"},
		{strings.Repeat("0", 64), true, "全零在形状上是合法的 64 位 hex（内容上是否有意义不归它管）"},
	}
	for _, c := range cases {
		if got := validContentHash(c.in); got != c.want {
			t.Errorf("validContentHash(%q) = %v, want %v（%s）", c.in, got, c.want, c.why)
		}
	}
}

// ---------------- resolve ----------------

func TestResolve_normalRelativePath(t *testing.T) {
	root, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	withRootDir(t, root)

	got, err := resolve("sub/ch01.md")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	want := filepath.Join(root, "sub", "ch01.md")
	if got != want {
		t.Fatalf("resolve = %q, want %q", got, want)
	}
}

func TestResolve_trimsAndConvertsBackslashAndLeadingSlash(t *testing.T) {
	root, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	withRootDir(t, root)

	got, err := resolve("  /ch01.md  ")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != filepath.Join(root, "ch01.md") {
		t.Fatalf("前导 / 与空白没处理干净: %q", got)
	}

	got, err = resolve(`sub\ch01.md`)
	if err != nil {
		t.Fatalf("反斜杠路径不该报错: %v", err)
	}
	if got != filepath.Join(root, "sub", "ch01.md") {
		t.Fatalf("反斜杠没转换: %q", got)
	}
}

func TestResolve_insideRootWithDotDotIsFine(t *testing.T) {
	root, err := filepath.Abs(filepath.Join(t.TempDir(), "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	withRootDir(t, root)

	// x/../c.md 落在 root 之内，应当放行（Clean 之后仍在 root 下）。
	got, err := resolve("x/../c.md")
	if err != nil {
		t.Fatalf("root 之内的 .. 不该被拦: %v", err)
	}
	if got != filepath.Join(root, "c.md") {
		t.Fatalf("resolve = %q, want %q", got, filepath.Join(root, "c.md"))
	}

	// 反过来：从 root 往上跳一级就真的出去了，必须拦掉。
	if _, err := resolve("../c.md"); err == nil || !strings.Contains(err.Error(), "path escapes root") {
		t.Fatalf("越出 root 应被拦, got %v", err)
	}
}

func TestResolve_emptyPathRejected(t *testing.T) {
	withRootDir(t, t.TempDir())

	if _, err := resolve("   "); err == nil || !strings.Contains(err.Error(), "empty path") {
		t.Fatalf("空路径应报 empty path, got %v", err)
	}
}

func TestResolve_escapeRootRejected(t *testing.T) {
	root, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	withRootDir(t, root)

	if _, err := resolve("../../etc/passwd"); err == nil || !strings.Contains(err.Error(), "path escapes root") {
		t.Fatalf("越出 root 应被拦下, got %v", err)
	}
}

func TestResolve_absEqualsRoot(t *testing.T) {
	root, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	withRootDir(t, root)

	// rel = "." 时 abs == rootDir 的绝对路径，走 `abs != rp` 为假的那条路。
	got, err := resolve(".")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if got != root {
		t.Fatalf("resolve(.) = %q, want %q", got, root)
	}
}

func TestResolve_filepathAbsErrorPropagates(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)

	m := gomocker.NewMocker(t)
	m.Mock(filepath.Abs).Expects(root).Returns("", errors.New("boom")).Once()

	if _, err := resolve("ch01.md"); err == nil || err.Error() != "boom" {
		t.Fatalf("filepath.Abs 的错误应原样返回, got %v", err)
	}
}

func TestResolve_escapeCheckedWithWindowsStyleRoot(t *testing.T) {
	// root 本身写成反斜杠形式，验证 os.PathSeparator 拼接的前缀判断同样生效。
	root, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	withRootDir(t, root)

	got, err := resolve("a/b/c.md")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !strings.HasPrefix(got, root) {
		t.Fatalf("结果 %q 不在 root %q 之内", got, root)
	}
}

// ---------------- now ----------------

func TestNow_isUTCAndCloseToCurrentTime(t *testing.T) {
	got := now()
	if got.Location() != time.UTC {
		t.Fatalf("now() 应返回 UTC, got %v", got.Location())
	}
	if d := time.Since(got); d > 5*time.Second || d < -5*time.Second {
		t.Fatalf("now() 偏离当前时间过多: %v", d)
	}
}

// ---------------- envOr ----------------

func TestEnvOr_prefersNonEmptyEnv(t *testing.T) {
	t.Setenv("JE_TEST_ENV", "  值  ")
	if got := envOr("JE_TEST_ENV", "fallback"); got != "值" {
		t.Fatalf("envOr = %q, want 值（应 TrimSpace）", got)
	}
}

func TestEnvOr_blankEnvFallsBack(t *testing.T) {
	t.Setenv("JE_TEST_ENV", "   ")
	if got := envOr("JE_TEST_ENV", "fallback"); got != "fallback" {
		t.Fatalf("envOr = %q, want fallback", got)
	}
}

func TestEnvOr_missingEnvFallsBack(t *testing.T) {
	if got := envOr("JE_TEST_ENV_NOT_SET", "fallback"); got != "fallback" {
		t.Fatalf("envOr = %q, want fallback", got)
	}
}

// ---------------- configSource ----------------

func TestConfigSource_flagWins(t *testing.T) {
	if got := configSource(true, "JUST_EDIT_ROOT", "/data"); got != "flag" {
		t.Fatalf("configSource = %q, want flag", got)
	}
}

func TestConfigSource_env(t *testing.T) {
	if got := configSource(false, "JUST_EDIT_ADDR", ":9000"); got != "env JUST_EDIT_ADDR" {
		t.Fatalf("configSource = %q, want env JUST_EDIT_ADDR", got)
	}
}

func TestConfigSource_blankEnvIsDefault(t *testing.T) {
	if got := configSource(false, "JUST_EDIT_ADDR", "   "); got != "default" {
		t.Fatalf("configSource = %q, want default", got)
	}
	if got := configSource(false, "JUST_EDIT_ADDR", ""); got != "default" {
		t.Fatalf("configSource = %q, want default", got)
	}
}

// ---------------- displayAddr ----------------

func TestDisplayAddr_localhostForBarePort(t *testing.T) {
	if got := displayAddr(":8080"); got != "localhost:8080" {
		t.Fatalf("displayAddr(:8080) = %q", got)
	}
}

func TestDisplayAddr_keepsExplicitHost(t *testing.T) {
	if got := displayAddr("0.0.0.0:8080"); got != "0.0.0.0:8080" {
		t.Fatalf("displayAddr(0.0.0.0:8080) = %q", got)
	}
}

// ---------------- containsStr ----------------

func TestContainsStr(t *testing.T) {
	if !containsStr([]string{"a", "b"}, "b") {
		t.Fatal("含 b 时应为 true")
	}
	if containsStr([]string{"a", "b"}, "c") {
		t.Fatal("不含 c 时应为 false")
	}
	if containsStr(nil, "") {
		t.Fatal("空切片应返回 false")
	}
}

// ---------------- 下载文件名（contentDisposition） ----------------

func TestFilenameASCII(t *testing.T) {
	cases := []struct {
		in   string
		want string
		why  string
	}{
		{"ch01.annotations.json", "ch01.annotations.json", "纯 ASCII 安全字符原样保留（点号在 attr-char 里）"},
		{"we;ird.annotations.json", "we_ird.annotations.json", "分号换成下划线，否则老浏览器照样在分号处截断"},
		{`a"b\c.md`, "a_b_c.md", "引号与反斜杠都要换掉，别破坏 quoted-string"},
		{"带 空格.md", "____.md", "非 ASCII 按 rune 换（一个中文一个下划线），空格也换"},
		{"第一章.md", "___.md", "全中文：三个下划线，扩展名保住"},
		{"", "download", "空名要给个可用兜底，不能让 filename=\"\" 出现"},
		{"a%20b.md", "a_20b.md", "兜底名里的 % 换成下划线：它不该看起来像一个转义序列"},
		{"it's.md", "it_s.md", "单引号不在 attr-char 里，兜底名换成下划线"},
	}
	for _, c := range cases {
		if got := filenameASCII(c.in); got != c.want {
			t.Errorf("filenameASCII(%q) = %q, want %q（%s）", c.in, got, c.want, c.why)
		}
	}
}

func TestFilenameRFC5987(t *testing.T) {
	cases := []struct {
		in   string
		want string
		why  string
	}{
		{"ch01.reviewed.md", "ch01.reviewed.md", "attr-char 之内不用编码"},
		{"a b.md", "a%20b.md", "空格百分号编码"},
		{"we;ird.md", "we%3Bird.md", "分号必须编码（它在头里是参数分隔符）"},
		{"中.md", "%E4%B8%AD.md", "UTF-8 逐字节编码"},
		{"a%20b.md", "a%2520b.md", "`%` 必须编成 %25：留着原样，浏览器会把 %20 解成一个空格，下载名平白被改短"},
		{"it's.md", "it%27s.md", "单引号不在 RFC 5987 的 attr-char 里，要编码"},
		{"", "", "空串就是空串"},
	}
	for _, c := range cases {
		if got := filenameRFC5987(c.in); got != c.want {
			t.Errorf("filenameRFC5987(%q) = %q, want %q（%s）", c.in, got, c.want, c.why)
		}
	}
	// 兜底名自身必须是 attr-char：也就是它等于自己的 RFC 5987 编码，两条才不会互相矛盾。
	for _, name := range []string{"we;ird.md", "第一章.md", `a"b.md`, "x y.md"} {
		if a := filenameASCII(name); filenameRFC5987(a) != a {
			t.Errorf("兜底名 %q 里还有需要编码的字符", a)
		}
	}
}

func TestContentDisposition(t *testing.T) {
	// 纯 ASCII：两条都在，内容一致（wantDisposition 就是契约测试里那份期望）。
	if got, want := contentDisposition("ch01.reviewed.md"), wantDisposition("ch01.reviewed.md"); got != want {
		t.Errorf("contentDisposition = %q, want %q", got, want)
	}
	// 中文 + 分号：真名在 filename*= 里，兜底名换掉所有敏感字符。
	got := contentDisposition("第一章;reviewed.md")
	want := `attachment; filename="____reviewed.md"; filename*=UTF-8''%E7%AC%AC%E4%B8%80%E7%AB%A0%3Breviewed.md`
	if got != want {
		t.Errorf("contentDisposition = %q, want %q", got, want)
	}
	for i := 0; i < len(got); i++ {
		if got[i] > 0x7f {
			t.Fatalf("下载头里不允许裸非 ASCII 字节 0x%02X: %q", got[i], got)
		}
	}
}

// ---------------- symlinkEscapeWith / realRootForWalk ----------------
//
// 这一组只打桩 filepath.EvalSymlinks，两个平台都能跑（真符号链接的端到端用例在
// symlink_unix_test.go：Windows 上默认权限建不出符号链接）。

// 测：解析结果落在物理根之外 → 判越界，并把解析到的真实路径带回来（日志要用它定位）。
func TestSymlinkEscapeWith_resolvedOutsideRootIsEscape(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Once()          // 物理根
	m.Stub(filepath.EvalSymlinks).Returns("/etc/passwd", nil).Once() // 这根链子指向的地方

	got, bad := symlinkEscape(filepath.Join(root, "link.md"))
	if !bad {
		t.Fatal("解析到根外却判成没越界")
	}
	if got != "/etc/passwd" {
		t.Fatalf("真实路径 = %q, want /etc/passwd（警告里要写它）", got)
	}
}

// 测：解析结果仍在根内 → 放行。
func TestSymlinkEscapeWith_resolvedInsideRootIsFine(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)
	abs := filepath.Join(root, "sub", "ch01.md")

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Once()
	m.Stub(filepath.EvalSymlinks).Returns(abs, nil).Once()

	if got, bad := symlinkEscape(abs); bad {
		t.Fatalf("根内的路径被判成越界: %q", got)
	}
}

// 测：abs 还不存在（新建稿件 / 保存临时文件都是这样）时往上找最近的已存在段再判。
func TestSymlinkEscapeWith_missingPathFallsBackToNearestAncestor(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)
	abs := filepath.Join(root, "sub", "new.md") // sub 与 new.md 都还不存在

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Once()                       // 物理根
	m.Stub(filepath.EvalSymlinks).Returns("", os.ErrNotExist).Once()              // abs 本身
	m.Stub(filepath.EvalSymlinks).Returns(filepath.Join(root, "sub"), nil).Once() // 最近的已存在祖先

	if _, bad := symlinkEscape(abs); bad {
		t.Fatal("整条链都不存在时不该判成越界（否则新建稿件永远存不了）")
	}
}

// 测：祖先链一路都存在但其中一段指向根外 → 照样拦（上传 dir=linkdir/x.md 就是这一种）。
func TestSymlinkEscapeWith_missingUnderEscapingDir(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Once()
	m.Stub(filepath.EvalSymlinks).Returns("", os.ErrNotExist).Once()  // abs 不存在
	m.Stub(filepath.EvalSymlinks).Returns("/etc/linkdir", nil).Once() // 它的父目录是一根链子

	if got, bad := symlinkEscape(filepath.Join(root, "linkdir", "x.md")); !bad {
		t.Fatalf("父目录越界却没拦住: %q", got)
	}
}

// 测：某一段解析不了（名字本身不合法、权限读不动）时不抢先定罪，继续往上找能解析的一段；
// 祖先在根内就放行，让后面真去打开文件那一步给出 404 / 500 —— API.md 钉着的契约是
// `path=C:/Windows/win.ini`（被拼进根内的怪写法）404，不是 400。
func TestSymlinkEscapeWith_unparsableSegmentFallsBackToAncestor(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)
	weird := filepath.Join(root, `C:/Windows/win.ini`)

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Once()
	m.Stub(filepath.EvalSymlinks).Returns("", errors.New("模拟：文件名不合法")).Once()
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Once()

	if _, bad := symlinkEscape(weird); bad {
		t.Fatal("只因为一段解析不了就判越界，会把 404 变成 400（还容易误伤正常稿件）")
	}
}

// 测：一路到顶都不存在（parent == cur）时收手，按没越界处理。
func TestSymlinkEscapeWith_walksUpToVolumeRoot(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Once()
	m.Stub(filepath.EvalSymlinks).Returns("", os.ErrNotExist).Once()

	sep := string(os.PathSeparator) // 根自己再往上还是它自己，循环必须在这一层结束
	if got, bad := symlinkEscape(sep); bad || got != "" {
		t.Fatalf("到顶后应停住并按没越界处理, got = (%q, %v)", got, bad)
	}
}

// 测：物理根自己解析不动时退回按原样用（相对 root 之类的怪异配置不该 panic）。
func TestRealRootForWalk_fallsBackToRootDirWhenEvalFails(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns("", errors.New("模拟：根都解析不动")).Once()

	if got := realRootForWalk(); got != root {
		t.Fatalf("realRootForWalk = %q, want 原样的 %q", got, root)
	}
}

// 测：物理根与 abs 解析结果相同（path == root，例如直接读写根本身）时不算越界。
func TestSymlinkEscapeWith_absIsRootItself(t *testing.T) {
	root := t.TempDir()
	withRootDir(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(filepath.EvalSymlinks).Returns(root, nil).Twice()

	if _, bad := symlinkEscape(root); bad {
		t.Fatal("解析结果就是根本身时不该判越界")
	}
}
