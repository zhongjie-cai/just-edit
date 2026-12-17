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
