package main

// documents.go 的单元测试：handleHealth / handleListFiles / handleFile / handleUpload，
// 逐分支覆盖（含全部错误分支）。真实文件操作优先走 t.TempDir()；
// 难以构造的失败分支（os.MkdirAll / os.WriteFile / os.Rename / os.Stat / io.Copy）用 gomocker v2 打桩。
// 必须带编译参数运行（否则打桩不生效）：
//
//	go test -gcflags=all=-l -coverprofile=coverage_doc.out github.com/zhongjie-cai/just-edit

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// ---------------- 共享 helper ----------------

// docRoot 临时把全局 rootDir 换成 dir，测完还原。
// （与 util_test.go 里的 withRootDir 同用途，这里另写一个不同名的，不去改动那个文件。）
func docRoot(t *testing.T, dir string) {
	t.Helper()
	old := rootDir
	rootDir = dir
	t.Cleanup(func() { rootDir = old })
}

// mustWrite 往绝对路径写文件（自动建父目录），失败即 t.Fatal。
func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录失败 %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写入文件失败 %s: %v", path, err)
	}
}

// decodeErrBody 从 writeErr 的响应体里取出 error 文案。
func decodeErrBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	return body["error"]
}

// errReader 一读就报错，用来触发请求体读取失败的分支。
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("body boom") }

// multipartUploadRequest 构造 multipart/form-data 上传请求。
// fileName 为空表示不带 file 字段（用来触发“缺少表单字段 file”分支）。
func multipartUploadRequest(t *testing.T, target string, fields map[string]string, fileName, fileContent string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if fileName != "" {
		fw, err := w.CreateFormFile("file", fileName)
		if err != nil {
			t.Fatalf("构造 multipart 失败: %v", err)
		}
		if _, err := fw.Write([]byte(fileContent)); err != nil {
			t.Fatalf("构造 multipart 失败: %v", err)
		}
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("构造 multipart 失败: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("收尾 multipart 失败: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, target, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

// ---------------- inReservedDir / tooLargeText ----------------

// 测：保留目录判定——目录本身、里面任意深度、大小写变体都算命中；
// 名字像但不是保留目录的（.just-editX / just-edit / sub/.just-edit / x.just-edit）、稿件根本身都不算。
// 走 filepath.Rel 逐段比较，所以 Windows 的分隔符与大小写、以及「字符串前缀硬拼」的坑都覆盖到。
func TestInReservedDir_matchesReservedDirNotLookalikes(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	inside := []string{
		".just-edit",
		filepath.Join(".just-edit", "a.md.annotations.json"),
		filepath.Join(".just-edit", "deep", "deeper", "x.md"),
		filepath.Join(".JUST-EDIT", "a.md"),
		filepath.Join(".Just-Edit", "a.md"),
		// .git 同样拦：稿件根本身就是仓库，`.git/config` 里可能存着用户写进远端地址的 user:token@。
		".git",
		filepath.Join(".git", "config"),
		filepath.Join(".git", "objects", "ab", "cd12"),
		filepath.Join(".GIT", "config"),
		filepath.Join(".Git", "refs", "heads", "main.md"),
	}
	for _, rel := range inside {
		if !inReservedDir(filepath.Join(root, rel)) {
			t.Errorf("inReservedDir(%q) = false, want true（保留目录里的东西必须挡住）", rel)
		}
	}

	outside := []string{
		".",
		"a.md",
		".just-editX",
		filepath.Join(".just-editX", "x.md"),
		filepath.Join("just-edit", "x.md"),
		filepath.Join("sub", ".just-edit", "x.md"),
		filepath.Join("x.just-edit.md"),
		// 名字像 .git 但不是 .git 的必须照常能用：.gitignore 是稿件根里最常见的可编辑文件之一。
		".gitignore",
		filepath.Join(".gitignore"),
		filepath.Join(".github", "workflows", "ci.md"),
		filepath.Join("sub", ".git", "config"), // 子目录里的 .git（worktree / submodule 的指针目录）不在拦截范围
		"x.git",
		filepath.Join("x.git", "config"),
	}
	for _, rel := range outside {
		p := root
		if rel != "." {
			p = filepath.Join(root, rel)
		}
		if inReservedDir(p) {
			t.Errorf("inReservedDir(%q) = true, want false（同名但不是保留目录，不能误伤）", rel)
		}
	}
}

// 测：filepath.Rel 比不了（rootDir 不是绝对路径）时一律按「保留目录内」处理：宁可误拒也不误放行。
func TestInReservedDir_refusesWhenRelCannotBeComputed(t *testing.T) {
	docRoot(t, "relative-root-not-absolute") // 相对路径 + 绝对 abs → Rel 直接报错

	if !inReservedDir(filepath.Join(t.TempDir(), "anything.md")) {
		t.Fatal("Rel 失败时应保守判成保留目录内（400 而不是放行）")
	}
}

// 测：超限文案里的 MiB 数字直接来自上限常量（常量改了文案不会各说各话）。
func TestTooLargeText_numbersComeFromLimitConstants(t *testing.T) {
	if got := tooLargeText("body", maxFileBodyBytes); got != "body too large (limit 64 MiB)" {
		t.Fatalf("文案 = %q, want body too large (limit 64 MiB)", got)
	}
	if got := tooLargeText("upload", maxUploadBytes); got != "upload too large (limit 32 MiB)" {
		t.Fatalf("文案 = %q, want upload too large (limit 32 MiB)", got)
	}
}

// ---------------- handleHealth ----------------

// 测：唯一分支，200 + {"status":"ok","version":version}。
func TestHandleHealth_returnsOKWithVersion(t *testing.T) {
	rec := httptest.NewRecorder()
	handleHealth(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if body["status"] != "ok" {
		t.Fatalf("status = %q, want ok", body["status"])
	}
	if body["version"] != version {
		t.Fatalf("version = %q, want %q", body["version"], version)
	}
}

// 测：方法不是 GET → 405 "GET only"（批次 2 补上的守卫，文案与其它 GET 型接口统一）。
func TestHandleHealth_rejectsNonGET(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleHealth(rec, httptest.NewRequest(method, "/healthz", strings.NewReader("{}")))

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 状态码 = %d, want 405", method, rec.Code)
		}
		if msg := decodeErrBody(t, rec); msg != "GET only" {
			t.Fatalf("%s error = %q, want GET only", method, msg)
		}
	}
}

// ---------------- handleListFiles ----------------

// 测：方法不是 GET → 405。
func TestHandleListFiles_rejectsNonGET(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleListFiles(rec, httptest.NewRequest(http.MethodPost, "/api/files", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d, want 405", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "GET only" {
		t.Fatalf("error = %q, want GET only", msg)
	}
}

// 测：walk 成功分支里各过滤条件——
// 目录放行、.md/.markdown/.txt（含大写扩展名）收录、其它扩展名跳过、
// 以 . 开头的隐藏文件名跳过、out != nil、无 warning、按 Path 升序。
func TestHandleListFiles_walkFiltersAndSorts(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	mustWrite(t, filepath.Join(root, "a.md"), "# A")
	mustWrite(t, filepath.Join(root, "UPPER.MD"), "x")
	mustWrite(t, filepath.Join(root, "notes.txt"), "n")
	mustWrite(t, filepath.Join(root, "sub", "b.markdown"), "bb")
	mustWrite(t, filepath.Join(root, "sub", "deep", "c.txt"), "ccc")
	mustWrite(t, filepath.Join(root, "image.png"), "not-a-manuscript")
	mustWrite(t, filepath.Join(root, ".hidden.md"), "hidden")
	mustWrite(t, filepath.Join(root, "sub", ".also-hidden.txt"), "hidden")

	rec := httptest.NewRecorder()
	handleListFiles(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	var resp struct {
		Files   []fileMeta `json:"files"`
		Warning string     `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.Warning != "" {
		t.Fatalf("不该有 warning: %q", resp.Warning)
	}

	wantPaths := []string{"UPPER.MD", "a.md", "notes.txt", "sub/b.markdown", "sub/deep/c.txt"}
	gotPaths := make([]string, 0, len(resp.Files))
	for _, f := range resp.Files {
		gotPaths = append(gotPaths, f.Path)
	}
	if strings.Join(gotPaths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("文件列表 = %v, want %v（png/隐藏文件应被过滤，且按 Path 排序）", gotPaths, wantPaths)
	}

	byPath := map[string]fileMeta{}
	for _, f := range resp.Files {
		byPath[f.Path] = f
	}
	if f := byPath["sub/b.markdown"]; f.Name != "b.markdown" || f.Size != 2 {
		t.Fatalf("sub/b.markdown 元数据不对: %#v", f)
	}
	if _, err := time.Parse(time.RFC3339, byPath["a.md"].ModTime); err != nil {
		t.Fatalf("mod_time 不是 RFC3339: %q (%v)", byPath["a.md"].ModTime, err)
	}
}

// 测：rootDir 不存在 → filepath.Walk 的 walkFn 收到非 nil err 并原样返回（walkFn 的 err 分支）、
// out == nil 时兜底成空数组（out==nil 分支）、Walk 出错走带 warning 的响应分支。
func TestHandleListFiles_walkErrorAddsWarning(t *testing.T) {
	docRoot(t, filepath.Join(t.TempDir(), "no-such-dir"))

	rec := httptest.NewRecorder()
	handleListFiles(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	var resp struct {
		Files   []fileMeta `json:"files"`
		Warning string     `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.Warning == "" {
		t.Fatalf("walk 失败时应带 warning: %s", rec.Body.String())
	}
	if resp.Files == nil || len(resp.Files) != 0 {
		t.Fatalf("files 应为空数组而非 null: %#v", resp.Files)
	}
}

// ---------------- handleFile ----------------

// 测：缺 ?path= → 400。
func TestHandleFile_missingPath(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodGet, "/api/file", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "missing ?path=" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：resolve 失败（越出 root）→ 400。
func TestHandleFile_pathEscapingRootRejected(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodGet, "/api/file?path=../../etc/passwd", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q, 应包含 path escapes root", msg)
	}
}

// 测：目标落在保留目录 .just-edit 里 → 400 "reserved path"（GET 与 POST 都一样）。
// 各种写法都必须被挡下：直接写、目录本身、大小写、./x/../.just-edit/y、多余分隔符。
// 挡下之后 .just-edit 里不多出任何文件（标注存储没法用文件接口直写 *.annotations.json）。
func TestHandleFile_reservedPathRejectedOnGETAndPOST(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	if err := os.MkdirAll(filepath.Join(root, ".just-edit"), 0o755); err != nil {
		t.Fatalf("建保留目录失败: %v", err)
	}
	mustWrite(t, filepath.Join(root, ".just-edit", "keep.md.annotations.json"), `{"file":"keep.md","annotations":[]}`)

	variants := []string{
		".just-edit/keep.md.annotations.json",
		".just-edit",
		".JUST-EDIT/keep.md.annotations.json",
		"./.just-edit/x.md",
		"./x/../.just-edit/y.md",
		"sub/../.just-edit/deep/z.md",
		".//.just-edit//w.md",
		".just-edit/",
	}
	for _, v := range variants {
		target := "/api/file?" + apiQ(map[string]string{"path": v})

		recGet := httptest.NewRecorder()
		handleFile(recGet, httptest.NewRequest(http.MethodGet, target, nil))
		if recGet.Code != http.StatusBadRequest {
			t.Fatalf("GET %q 状态码 = %d, want 400 (body: %s)", v, recGet.Code, recGet.Body.String())
		}
		if msg := decodeErrBody(t, recGet); msg != "reserved path" {
			t.Errorf("GET %q error = %q, want 恰好 reserved path", v, msg)
		}

		recPost := httptest.NewRecorder()
		handleFile(recPost, httptest.NewRequest(http.MethodPost, target, strings.NewReader("坏写入")))
		if recPost.Code != http.StatusBadRequest {
			t.Fatalf("POST %q 状态码 = %d, want 400 (body: %s)", v, recPost.Code, recPost.Body.String())
		}
		if msg := decodeErrBody(t, recPost); msg != "reserved path" {
			t.Errorf("POST %q error = %q, want 恰好 reserved path", v, msg)
		}
	}

	// 磁盘核对：保留目录里只有预置的那一个文件，任何变体都没落新东西。
	entries, err := os.ReadDir(filepath.Join(root, ".just-edit"))
	if err != nil {
		t.Fatalf("读保留目录失败: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, "|") != "keep.md.annotations.json" {
		t.Fatalf("保留目录里多了东西: %v", names)
	}
	if data, err := os.ReadFile(filepath.Join(root, ".just-edit", "keep.md.annotations.json")); err != nil ||
		string(data) != `{"file":"keep.md","annotations":[]}` {
		t.Fatalf("保留目录里的文件被改写了: %q (%v)", data, err)
	}
}

// 测：同名但不在保留目录里的路径不误伤（sub/.just-edit、.just-editX、just-edit 都能正常保存）。
func TestHandleFile_lookalikeDirsAreNotBlocked(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	for _, rel := range []string{".just-editX/x.md", "just-edit/x.md", "sub/.just-edit/x.md", "x.just-edit.md"} {
		rec := httptest.NewRecorder()
		handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?"+apiQ(map[string]string{"path": rel}), strings.NewReader("正常内容")))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %q 状态码 = %d, want 200 (body: %s)", rel, rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%q 没落盘: %v", rel, err)
		}
	}
}

// 测：守卫顺序 —— 方法判定排在 path / 越界 / 保留目录之前，
// 所以「方法不对 + 参数也不对」永远是 405，不会漂到 400。
func TestHandleFile_methodGuardWinsOverEveryPathProblem(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	badPaths := []string{"", "../../etc/passwd", ".just-edit/x.md.annotations.json", "note.md"}
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch} {
		for _, p := range badPaths {
			target := "/api/file"
			if p != "" {
				target += "?" + apiQ(map[string]string{"path": p})
			}
			rec := httptest.NewRecorder()
			handleFile(rec, httptest.NewRequest(method, target, strings.NewReader("x")))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s: 状态码 = %d, want 405 (body: %s)", method, target, rec.Code, rec.Body.String())
			}
			if msg := decodeErrBody(t, rec); msg != "GET/POST only" {
				t.Fatalf("%s error = %q, want GET/POST only", method, msg)
			}
		}
	}
}

// 测：POST 正文超过 64 MiB → 413，且不写盘（旧行为：LimitReader 静默截断后照样回 ok:true）。
func TestHandleFile_postBodyAboveLimitRejectedAndNeverWritten(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "原来的正文")

	body := bytes.Repeat([]byte("x"), (64<<20)+1) // 刚好越界一点点：64 MiB + 1 字节
	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", bytes.NewReader(body)))

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("状态码 = %d, want 413 (body: %s)", rec.Code, truncate(rec.Body.String(), 200))
	}
	if msg := decodeErrBody(t, rec); msg != "body too large (limit 64 MiB)" {
		t.Fatalf("error = %q, want body too large (limit 64 MiB)", msg)
	}
	if data, err := os.ReadFile(filepath.Join(root, "note.md")); err != nil || string(data) != "原来的正文" {
		t.Fatalf("超限保存改动了磁盘上的稿件: %q (%v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(root, "note.md.tmp")); !os.IsNotExist(err) {
		t.Fatalf("超限保存不该留下 .tmp: %v", err)
	}
	// 磁盘上本来没有的稿件，超限时也不该被创建出来。
	rec2 := httptest.NewRecorder()
	handleFile(rec2, httptest.NewRequest(http.MethodPost, "/api/file?path=fresh.md", bytes.NewReader(body)))
	if rec2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("新稿件超限状态码 = %d, want 413", rec2.Code)
	}
	if _, err := os.Stat(filepath.Join(root, "fresh.md")); !os.IsNotExist(err) {
		t.Fatalf("超限保存竟然创建了新稿件: %v", err)
	}
}

// 测：上限之内的大正文（1 MiB）行为完全不变——200 + saved_bytes 正确 + 内容原样落盘。
func TestHandleFile_postOneMiBStillSaves(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	body := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=big.md", bytes.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, truncate(rec.Body.String(), 200))
	}
	var resp struct {
		OK         bool   `json:"ok"`
		SavedBytes int64  `json:"saved_bytes"`
		Path       string `json:"path"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v", err)
	}
	if !resp.OK || resp.Path != "big.md" || resp.SavedBytes != int64(len(body)) {
		t.Fatalf("响应内容不对: %#v", resp)
	}
	data, err := os.ReadFile(filepath.Join(root, "big.md"))
	if err != nil || !bytes.Equal(data, body) {
		t.Fatalf("1 MiB 正文没有原样落盘: %d 字节 (%v)", len(data), err)
	}
}

// 测：GET 成功分支——设置 text/markdown 头并原样写出文件内容。
func TestHandleFile_getSuccessWritesContent(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "ch01.md"), "# 第一章\n正文")

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodGet, "/api/file?path=ch01.md", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/markdown; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if rec.Body.String() != "# 第一章\n正文" {
		t.Fatalf("响应体 = %q", rec.Body.String())
	}
}

// 测：GET 文件不存在 → os.ReadFile 失败 → 404。
func TestHandleFile_getNotFound(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodGet, "/api/file?path=ghost.md", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "file not found") {
		t.Fatalf("error = %q, 应包含 file not found", msg)
	}
}

// 测：POST 读取请求体失败 → 400 "read body failed"（用永远报错的 Body）。
func TestHandleFile_postBodyReadError(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", errReader{}))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "read body failed" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：POST 时 os.MkdirAll 失败 → 500（打桩 stdlib）。
func TestHandleFile_postMkdirAllError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(errors.New("mkdir boom")).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=sub/note.md", strings.NewReader("内容")))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "mkdir boom" {
		t.Fatalf("error = %q, want mkdir boom", msg)
	}
}

// 测：POST 时建临时文件失败 → 500（os.CreateTemp 这一步）。
func TestHandleFile_postCreateTempError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.CreateTemp).Returns(nil, errors.New("create tmp boom")).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "create tmp boom" {
		t.Fatalf("error = %q, want create tmp boom", msg)
	}
}

// 测：POST 保存里「写 / Sync / Chmod」三步各自失败 → 500，而且**临时文件被收掉**、
// 正式文件根本没被创建（原子写的全部意义就在这）。
func TestHandleFile_postWriteSyncChmodErrorsLeaveNoTempFile(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	cases := []struct {
		name string
		stub func(m gomocker.Mocker)
		want string
	}{
		{"Write", func(m gomocker.Mocker) { m.Stub((*os.File).Write).Returns(0, errors.New("write boom")).Once() }, "write boom"},
		{"Sync", func(m gomocker.Mocker) {
			m.Stub((*os.File).Write).Returns(len("内容"), nil).Once()
			m.Stub((*os.File).Sync).Returns(errors.New("sync boom")).Once()
		}, "sync boom"},
		{"Chmod", func(m gomocker.Mocker) {
			m.Stub((*os.File).Write).Returns(len("内容"), nil).Once()
			m.Stub((*os.File).Sync).Returns(nil).Once()
			m.Stub((*os.File).Chmod).Returns(errors.New("chmod boom")).Once()
		}, "chmod boom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := gomocker.NewMocker(t)
			c.stub(m)

			rec := httptest.NewRecorder()
			handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
			}
			if msg := decodeErrBody(t, rec); msg != c.want {
				t.Fatalf("error = %q, want %q", msg, c.want)
			}
			leftovers := tmpLeftovers(t, root)
			if len(leftovers) != 0 {
				t.Fatalf("失败路径留下了临时文件: %v", leftovers)
			}
			if _, err := os.Stat(filepath.Join(root, "note.md")); !os.IsNotExist(err) {
				t.Fatalf("失败时不该出现正式文件: %v", err)
			}
		})
	}
}

// 测：POST 时 os.Rename（原子替换）失败 → 500；且临时文件收不掉时只警告、不再叠一个错误。
func TestHandleFile_postRenameError(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(os.Rename).Returns(errors.New("rename boom")).Once()
	m.Stub(os.Remove).Returns(errors.New("remove boom")).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "rename boom" {
		t.Fatalf("error = %q, want rename boom", msg)
	}
}

// tmpLeftovers 列出目录里所有 `*.tmp-*` / `*.tmp` 残留（原子写的失败路径不该留下这些）。
func tmpLeftovers(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.Contains(info.Name(), ".tmp") {
			out = append(out, info.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描临时文件残留失败: %v", err)
	}
	return out
}

// 测：POST 成功分支——临时文件 + Rename 原子替换，Stat 拿到 info（info != nil 为真），saved_bytes 正确。
func TestHandleFile_postSuccessSavesAtomically(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=sub/note.md", strings.NewReader("新内容")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK          bool   `json:"ok"`
		Path        string `json:"path"`
		SavedBytes  int64  `json:"saved_bytes"`
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if !resp.OK || resp.Path != "sub/note.md" {
		t.Fatalf("响应内容不对: %#v", resp)
	}
	if resp.SavedBytes != int64(len("新内容")) {
		t.Fatalf("saved_bytes = %d, want %d", resp.SavedBytes, len("新内容"))
	}
	data, err := os.ReadFile(filepath.Join(root, "sub", "note.md"))
	if err != nil {
		t.Fatalf("落盘失败: %v", err)
	}
	if string(data) != "新内容" {
		t.Fatalf("落盘内容 = %q", data)
	}
	// 复核成功时 contentHash 必须给出，且与盘上正文一致（前端下一轮保存就拿它当水位）。
	if resp.ContentHash != contentHashHex(data) {
		t.Fatalf("contentHash = %q, want 盘上正文的哈希 %q", resp.ContentHash, contentHashHex(data))
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("成功后不该留下临时文件: %v", leftovers)
	}
	// CreateTemp 建出来是 0600，代码里显式 Chmod 回 0644：稿件要跟以前一样能被同步盘 / Samba 读，
	// 也不能是可写性丢失的只读文件（Windows 上权限位是合成的，所以只断「不属于只读」）。
	info, err := os.Stat(filepath.Join(root, "sub", "note.md"))
	if err != nil {
		t.Fatalf("Stat 失败: %v", err)
	}
	if info.Mode()&0o200 == 0 {
		t.Fatalf("保存后的稿件不该是只读的: mode=%v", info.Mode())
	}
}

// 测：POST 成功后 os.Stat 返回 nil FileInfo（兜底分支）→ saved_bytes 退回按请求体长度报告，
// 而不是静默报 0（界面上「已保存 0 字节」是会把人吓一跳的）。
// 现实中 Rename 成功后 Stat 一般不会失败，只能打桩触发；注意 os.MkdirAll 内部也会调 os.Stat，
// 所以必须把 MkdirAll/WriteFile/Rename 一并打桩成 no-op，避免真实 MkdirAll 拿到 (nil, nil) 后空指针。
func TestHandleFile_postSuccessNilStatInfoYieldsBodyBytes(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(os.Rename).Returns(nil).Once()
	m.Stub(os.Stat).Returns(nil, nil).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		SavedBytes  int64  `json:"saved_bytes"`
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.SavedBytes != int64(len("内容")) {
		t.Fatalf("info 为 nil 时 saved_bytes 应兜底成请求体长度 %d, got %d", len("内容"), resp.SavedBytes)
	}
	// 复核连文件信息都没拿到 → contentHash 刻意留空串（宁缺勿假，见 handleFile 注释）。
	if resp.ContentHash != "" {
		t.Fatalf("复核失败时 contentHash 应为空串, got %q", resp.ContentHash)
	}
}

// 测：POST 存盘后 os.Stat 报错（权限突变、杀软占着文件）→ 仍然 200，
// 但 saved_bytes 按请求体长度报告并留一行警告，不能把字节数报成 0。
func TestHandleFile_postStatErrorFallsBackToBodyBytes(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "old")

	m := gomocker.NewMocker(t)
	m.Stub(os.Stat).Returns(nil, errors.New("stat boom: 拒绝访问")).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("新的正文")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		SavedBytes int64 `json:"saved_bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.SavedBytes != int64(len("新的正文")) {
		t.Fatalf("Stat 失败时 saved_bytes 应兜底成请求体长度 %d, got %d", len("新的正文"), resp.SavedBytes)
	}
	if data, err := os.ReadFile(filepath.Join(root, "note.md")); err != nil || string(data) != "新的正文" {
		t.Fatalf("兜底分支不该影响真正写盘的内容: %q (%v)", data, err)
	}
}

// 测：既不是 GET 也不是 POST → default 分支 405。
func TestHandleFile_methodNotAllowed(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPut, "/api/file?path=note.md", strings.NewReader("x")))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d, want 405", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "GET/POST only" {
		t.Fatalf("error = %q", msg)
	}
}

// ---------------- handleUpload ----------------

// 测：方法不是 POST → 405。
func TestHandleUpload_rejectsNonPOST(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleUpload(rec, httptest.NewRequest(http.MethodGet, "/api/upload", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d, want 405", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "POST only" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：Content-Type 不是 multipart → ParseMultipartForm 失败 → 400。
func TestHandleUpload_parseMultipartFormError(t *testing.T) {
	docRoot(t, t.TempDir())

	req := httptest.NewRequest(http.MethodPost, "/api/upload", strings.NewReader("这不是 multipart 表单"))
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "解析上传失败") {
		t.Fatalf("error = %q, 应包含 解析上传失败", msg)
	}
}

// 测：合法 multipart 但没有 file 字段 → r.FormFile 失败 → 400。
func TestHandleUpload_missingFileField(t *testing.T) {
	docRoot(t, t.TempDir())

	req := multipartUploadRequest(t, "/api/upload", map[string]string{"dir": ""}, "", "")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "缺少表单字段 file") {
		t.Fatalf("error = %q, 应包含 缺少表单字段 file", msg)
	}
}

// 测：rename="." 经 filepath.Base 后仍是 "." → 非法文件名 400。
func TestHandleUpload_illegalFileName(t *testing.T) {
	docRoot(t, t.TempDir())

	req := multipartUploadRequest(t, "/api/upload", map[string]string{"rename": "."}, "orig.md", "x")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "非法文件名" {
		t.Fatalf("error = %q, want 非法文件名", msg)
	}
}

// 测：扩展名不在白名单 → 400。
func TestHandleUpload_unsupportedExtension(t *testing.T) {
	docRoot(t, t.TempDir())

	req := multipartUploadRequest(t, "/api/upload", nil, "evil.exe", "MZ")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "仅支持") {
		t.Fatalf("error = %q, 应包含 仅支持", msg)
	}
}

// 测：dir 里塞 .. 使 resolve 失败 → 400。
func TestHandleUpload_dirEscapingRootRejected(t *testing.T) {
	docRoot(t, t.TempDir())

	req := multipartUploadRequest(t, "/api/upload", map[string]string{"dir": ".."}, "x.md", "x")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q, 应包含 path escapes root", msg)
	}
}

// 测：dir 指向保留目录 .just-edit（含大小写 / ./ / ../ 绕路）→ 400 "reserved path"，
// 且 .just-edit 里不多出文件、稿件根里也不多出文件。
func TestHandleUpload_reservedDirRejected(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	if err := os.MkdirAll(filepath.Join(root, ".just-edit"), 0o755); err != nil {
		t.Fatalf("建保留目录失败: %v", err)
	}

	for _, dir := range []string{".just-edit", ".JUST-EDIT", "./.just-edit", "sub/../.just-edit", ".just-edit/deep"} {
		req := multipartUploadRequest(t, "/api/upload", map[string]string{"dir": dir}, "sneak.md", "x")
		rec := httptest.NewRecorder()
		handleUpload(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("dir=%q 状态码 = %d, want 400 (body: %s)", dir, rec.Code, rec.Body.String())
		}
		if msg := decodeErrBody(t, rec); msg != "reserved path" {
			t.Errorf("dir=%q error = %q, want 恰好 reserved path", dir, msg)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, ".just-edit"))
	if err != nil {
		t.Fatalf("读保留目录失败: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("保留目录里被上传塞进了东西: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(root, "just-edit", "sneak.md")); !os.IsNotExist(err) {
		t.Fatalf("同名但非保留目录的 just-edit 被误建: %v", err)
	}
}

// 测：multipart 请求体超过 32 MiB 硬上限 → 413（ParseMultipartForm 拿到 *http.MaxBytesError），
// 磁盘上什么都不落；上限之内的大文件（1 MiB）仍然正常保存、内容一致。
// 旧行为：32 MiB 只是 ParseMultipartForm 的内存阈值，33 MiB 也照样收下。
func TestHandleUpload_aboveHardLimitRejected(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	req := multipartUploadRequest(t, "/api/upload", nil, "huge.md", string(bytes.Repeat([]byte("x"), (32<<20)+1)))
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("状态码 = %d, want 413 (body: %s)", rec.Code, truncate(rec.Body.String(), 200))
	}
	if msg := decodeErrBody(t, rec); msg != "upload too large (limit 32 MiB)" {
		t.Fatalf("error = %q, want upload too large (limit 32 MiB)", msg)
	}
	if _, err := os.Stat(filepath.Join(root, "huge.md")); !os.IsNotExist(err) {
		t.Fatalf("超限上传落了盘: %v", err)
	}

	// 上限之内照常成功（顺带证明 413 分支没有把正常路径带坏）。
	okReq := multipartUploadRequest(t, "/api/upload", nil, "one-mib.md", string(bytes.Repeat([]byte("y"), 1<<20)))
	okRec := httptest.NewRecorder()
	handleUpload(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("1 MiB 上传状态码 = %d, want 200 (body: %s)", okRec.Code, truncate(okRec.Body.String(), 200))
	}
	if info, err := os.Stat(filepath.Join(root, "one-mib.md")); err != nil || info.Size() != 1<<20 {
		t.Fatalf("1 MiB 上传落盘不对: %v (%v)", info, err)
	}
}

// 测：目标已存在且 overwrite != "true" → 409 冲突分支。
func TestHandleUpload_conflictWhenFileExists(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "dup.md"), "old")

	req := multipartUploadRequest(t, "/api/upload", nil, "dup.md", "new")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "文件已存在") {
		t.Fatalf("error = %q, 应包含 文件已存在", msg)
	}
	data, err := os.ReadFile(filepath.Join(root, "dup.md"))
	if err != nil || string(data) != "old" {
		t.Fatalf("409 时不该改动原文件: %q (%v)", data, err)
	}
}

// 测：目标已存在但 overwrite="true" → 继续走成功路径覆盖。
func TestHandleUpload_overwriteExistingSucceeds(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "dup.md"), "old")

	req := multipartUploadRequest(t, "/api/upload", map[string]string{"overwrite": "true"}, "dup.md", "new")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "dup.md"))
	if err != nil || string(data) != "new" {
		t.Fatalf("覆盖失败: %q (%v)", data, err)
	}
}

// 测：os.MkdirAll 失败 → 500（打桩 stdlib）。
func TestHandleUpload_mkdirAllError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(errors.New("mkdir boom")).Once()

	req := multipartUploadRequest(t, "/api/upload", map[string]string{"dir": "sub"}, "x.md", "x")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "mkdir boom" {
		t.Fatalf("error = %q, want mkdir boom", msg)
	}
}

// 测：建临时文件失败 → 500（打桩 os.CreateTemp：目录不可写、盘满、名字冲突都走这里）。
func TestHandleUpload_createTempError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.CreateTemp).Returns(nil, errors.New("create boom")).Once()

	req := multipartUploadRequest(t, "/api/upload", nil, "x.md", "x")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "create boom" {
		t.Fatalf("error = %q, want create boom", msg)
	}
}

// 测：io.Copy 写目标失败 → 500（打桩 io.Copy，模拟磁盘写失败）。
// 注意 ParseMultipartForm 自己内部也会用 io.Copy，所以先在打桩前把表单解析好：
// handler 里的 ParseMultipartForm 看到 MultipartForm 已存在就直接返回，
// 于是被打桩的 io.Copy 只会命中 handler 自己的那一次拷贝。
func TestHandleUpload_ioCopyError(t *testing.T) {
	docRoot(t, t.TempDir())

	req := multipartUploadRequest(t, "/api/upload", nil, "x.md", "x")
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("预解析表单失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(io.Copy).Returns(int64(0), errors.New("copy boom")).Once()

	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "copy boom" {
		t.Fatalf("error = %q, want copy boom", msg)
	}
}

// 测：上传中途写失败**不会**在稿件目录留下半截目标文件，也不会盖掉原来那篇完整的稿件。
// 以前是 os.Create(正式名) + Copy：Copy 一失败，目录里就剩一个被截断的稿件，
// 用户下一次打开看到的是残缺内容。
func TestHandleUpload_writeFailureLeavesOriginalIntact(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "x.md"), "原来完整的稿件")

	req := multipartUploadRequest(t, "/api/upload", map[string]string{"overwrite": "true"}, "x.md", "新的很长")
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("预解析表单失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(io.Copy).Returns(int64(3), errors.New("copy boom")).Once()

	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "x.md"))
	if err != nil || string(data) != "原来完整的稿件" {
		t.Fatalf("写失败不该动到原稿件: %q (%v)", data, err)
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("失败路径留下了临时文件: %v", leftovers)
	}
}

// 测：上传路径上「建临时文件 / Sync / Chmod / Rename」各自失败 → 500，且不留临时文件、不动目标。
func TestHandleUpload_tempStageErrors(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "x.md"), "原稿")

	cases := []struct {
		name string
		stub func(m gomocker.Mocker)
		want string
	}{
		{"CreateTemp", func(m gomocker.Mocker) {
			m.Stub(os.CreateTemp).Returns(nil, errors.New("create tmp boom")).Once()
		}, "create tmp boom"},
		{"Sync", func(m gomocker.Mocker) {
			m.Stub((*os.File).Sync).Returns(errors.New("sync boom")).Once()
		}, "sync boom"},
		{"Chmod", func(m gomocker.Mocker) {
			m.Stub((*os.File).Sync).Returns(nil).Once()
			m.Stub((*os.File).Chmod).Returns(errors.New("chmod boom")).Once()
		}, "chmod boom"},
		{"Rename", func(m gomocker.Mocker) {
			m.Stub((*os.File).Sync).Returns(nil).Once()
			m.Stub((*os.File).Chmod).Returns(nil).Once()
			m.Stub(os.Rename).Returns(errors.New("rename boom")).Once()
		}, "rename boom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := multipartUploadRequest(t, "/api/upload", map[string]string{"overwrite": "true"}, "x.md", "新的很长")
			if err := req.ParseMultipartForm(32 << 20); err != nil {
				t.Fatalf("预解析表单失败: %v", err)
			}
			m := gomocker.NewMocker(t)
			c.stub(m)

			rec := httptest.NewRecorder()
			handleUpload(rec, req)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
			}
			if msg := decodeErrBody(t, rec); msg != c.want {
				t.Fatalf("error = %q, want %q", msg, c.want)
			}
			data, err := os.ReadFile(filepath.Join(root, "x.md"))
			if err != nil || string(data) != "原稿" {
				t.Fatalf("%s 失败时不该动到原稿件: %q (%v)", c.name, data, err)
			}
			if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
				t.Fatalf("%s 失败后留下了临时文件: %v", c.name, leftovers)
			}
		})
	}
}

// 测：成功分支——rename + dir 组合，落到 root/sub/renamed.md，返回 targetRel 与字节数。
func TestHandleUpload_successToSubdirWithRename(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	req := multipartUploadRequest(t, "/api/upload",
		map[string]string{"dir": "sub", "rename": "renamed.md"}, "orig.md", "hello")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK          bool   `json:"ok"`
		Path        string `json:"path"`
		Size        int64  `json:"size"`
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if !resp.OK || resp.Path != "sub/renamed.md" || resp.Size != int64(len("hello")) {
		t.Fatalf("响应内容不对: %#v", resp)
	}
	data, err := os.ReadFile(filepath.Join(root, "sub", "renamed.md"))
	if err != nil || string(data) != "hello" {
		t.Fatalf("落盘内容不对: %q (%v)", data, err)
	}
	// 成功响应新增 contentHash：对拷进临时文件的字节算（Rename 后就是盘上正文），不回读。
	if resp.ContentHash != contentHashHex(data) {
		t.Fatalf("contentHash = %q, want 上传字节的哈希 %q", resp.ContentHash, contentHashHex(data))
	}
}

// 测：不带 rename 时用 header.Filename 兜底（name == "" → name = header.Filename 分支），
// 顺带验证生成的 ID 之外的 .markdown 扩展名也放行。
func TestHandleUpload_keepsOriginalFilenameWhenNoRename(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	req := multipartUploadRequest(t, "/api/upload", map[string]string{"rename": "  "}, "note.markdown", "# 原样")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.Path != "note.markdown" {
		t.Fatalf("path = %q, want note.markdown（rename 为空白应回退到原始文件名）", resp.Path)
	}
	if _, err := os.Stat(filepath.Join(root, "note.markdown")); err != nil {
		t.Fatalf("文件未落盘: %v", err)
	}
}

// ---------------- 稿件列表：隐藏目录整棵剪掉、越界符号链接不进列表 ----------------

// 测：以 . 开头的目录整棵跳过（filepath.SkipDir）。
// 稿件根往往就是个 git 仓库：`.git/objects` 里几千上万个文件以前每个都要走一遍 walkFn
// （实测 6000 个松散对象让一次 /api/files 花掉 7.6 秒），而隐藏目录**里面**的 .md
// 还会当稿件冒出来（`.obsidian/README.md` 就这么露过）。
func TestHandleListFiles_prunesHiddenDirectories(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	mustWrite(t, filepath.Join(root, "a.md"), "# A")
	mustWrite(t, filepath.Join(root, "sub", "b.md"), "# B")
	for _, hidden := range []string{
		filepath.Join(".git", "objects", "ab", "cd1234.md"),
		filepath.Join(".git", "COMMIT_EDITMSG.md"),
		filepath.Join(".obsidian", "README.md"),
		filepath.Join(".cache", "deep", "deeper", "note.txt"),
	} {
		mustWrite(t, filepath.Join(root, hidden), "不该出现在列表里")
	}

	rec := httptest.NewRecorder()
	handleListFiles(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	var resp struct {
		Files []fileMeta `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	got := make([]string, 0, len(resp.Files))
	for _, f := range resp.Files {
		got = append(got, f.Path)
	}
	if strings.Join(got, ",") != "a.md,sub/b.md" {
		t.Fatalf("文件列表 = %v, want a.md,sub/b.md（隐藏目录要整棵剪掉，包括里面的 .md）", got)
	}
}

// 测：稿件根**自己**的名字以 . 开头时不能被剪掉 —— 根不是「隐藏目录」，它就是内容本身。
func TestHandleListFiles_rootNamedHiddenStillLists(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".books")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("建根失败: %v", err)
	}
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "a.md"), "A")
	mustWrite(t, filepath.Join(root, ".git", "config"), "x")

	rec := httptest.NewRecorder()
	handleListFiles(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))
	var resp struct {
		Files []fileMeta `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if len(resp.Files) != 1 || resp.Files[0].Path != "a.md" {
		t.Fatalf("文件列表 = %+v, want 只有 a.md（根名字带 . 不等于根该被剪掉）", resp.Files)
	}
}

// 测：解析符号链接后落到根外的稿件候选不进列表（列出来也读不到，只会让人以为「列表里有、点开报错」）。
// 打桩 symlinkEscapeWith 而不是真建符号链接：Windows 上默认权限建不出符号链接，
// 两个平台都要钉住这同一条分支（真符号链接的端到端用例在 symlink_unix_test.go）。
func TestHandleListFiles_skipsEntriesResolvingOutsideRoot(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "a.md"), "A")
	mustWrite(t, filepath.Join(root, "link.md"), "指向根外的链子")

	m := gomocker.NewMocker(t)
	m.Stub(symlinkEscapeWith).Returns("", false).Once()                                     // a.md：在根内
	m.Stub(symlinkEscapeWith).Returns(filepath.Join(root, "..", "outside.md"), true).Once() // link.md：越界

	rec := httptest.NewRecorder()
	handleListFiles(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))
	var resp struct {
		Files []fileMeta `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if len(resp.Files) != 1 || resp.Files[0].Path != "a.md" {
		t.Fatalf("文件列表 = %+v, want 只有 a.md", resp.Files)
	}
}

// 测：filepath.Rel 算不出来时只跳过这一条并留一行警告，既不 panic 也不静默丢稿；
// Walk 本身没出错，所以响应里不该带 warning（那是给「整个目录都读不动」用的）。
func TestHandleListFiles_relErrorSkipsThatEntry(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "a.md"), "A")

	m := gomocker.NewMocker(t)
	m.Stub(filepath.Rel).Returns("", errors.New("Rel: can't make a.md into relative")).Once()

	rec := httptest.NewRecorder()
	handleListFiles(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	var resp struct {
		Files   []fileMeta `json:"files"`
		Warning string     `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if len(resp.Files) != 0 {
		t.Fatalf("Rel 失败的那条不该进列表: %+v", resp.Files)
	}
	if resp.Warning != "" {
		t.Fatalf("Rel 只影响单条，不该把整次列目录标成 warning: %q", resp.Warning)
	}
}

// ---------------- .git 与符号链接：文件接口的边界 ----------------

// 测：`.git` 与 `.just-edit` 一样是保留目录 —— GET / POST /api/file 与 POST /api/upload 一律
// 400 "reserved path"，而且响应里绝不能带上 `.git/config` 的内容：那里面可能有用户自己写进
// 远端地址的 `user:token@`（实测修之前 `?path=.git/config` 会把令牌原样读出来）。
func TestFileAPI_gitDirIsReservedEverywhere(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	const secret = "https://alice:TOKENSECRET123@github.com/x/y.git"
	mustWrite(t, filepath.Join(root, ".git", "config"), "[remote \"origin\"]\n\turl = "+secret+"\n")

	getRec := httptest.NewRecorder()
	handleFile(getRec, httptest.NewRequest(http.MethodGet, "/api/file?path=.git/config", nil))
	if msg := decodeErrBody(t, getRec); getRec.Code != http.StatusBadRequest || msg != "reserved path" {
		t.Fatalf("GET .git/config: 状态码 = %d, error = %q, want 400 + 恰好 reserved path", getRec.Code, msg)
	}
	if strings.Contains(getRec.Body.String(), "TOKENSECRET123") {
		t.Fatalf("响应体泄漏了 .git/config 里的令牌: %s", getRec.Body.String())
	}

	postRec := httptest.NewRecorder()
	handleFile(postRec, httptest.NewRequest(http.MethodPost, "/api/file?path=.git%2Fconfig", strings.NewReader("改你")))
	if msg := decodeErrBody(t, postRec); postRec.Code != http.StatusBadRequest || msg != "reserved path" {
		t.Fatalf("POST .git/config: 状态码 = %d, error = %q, want 400 + 恰好 reserved path", postRec.Code, msg)
	}

	upRec := httptest.NewRecorder()
	handleUpload(upRec, multipartUploadRequest(t, "/api/upload", map[string]string{"dir": ".git"}, "config.md", "改你"))
	if msg := decodeErrBody(t, upRec); upRec.Code != http.StatusBadRequest || msg != "reserved path" {
		t.Fatalf("上传到 .git: 状态码 = %d, error = %q, want 400 + 恰好 reserved path", upRec.Code, msg)
	}

	// 名字像但不是保留目录的照旧能用：`.gitignore` 是稿件根里最常见的可编辑文件之一。
	igRec := httptest.NewRecorder()
	handleFile(igRec, httptest.NewRequest(http.MethodPost, "/api/file?path=.gitignore", strings.NewReader("coverage.out\n")))
	if igRec.Code != http.StatusOK {
		t.Fatalf("写 .gitignore: 状态码 = %d, want 200 (body: %s)", igRec.Code, igRec.Body.String())
	}
}

// 测：GET 一个解析到根外的符号链接 → 400 "path escapes root"，且不回根外那份内容。
// 这是「字符串层没越界、物理层越界」那条洞：修之前实测能把根外文件原样读出来。
func TestHandleFile_getRejectsSymlinkEscapingRoot(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "link.md"), "本地占位")

	m := gomocker.NewMocker(t)
	m.Stub(symlinkEscape).Returns(filepath.Join(root, "..", "outside-secret.md"), true).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodGet, "/api/file?path=link.md", nil))
	if msg := decodeErrBody(t, rec); rec.Code != http.StatusBadRequest || msg != "path escapes root" {
		t.Fatalf("状态码 = %d, error = %q, want 400 + path escapes root", rec.Code, msg)
	}
}

// 测：POST 走的是同一道守卫（写入侧同样不能顺着链子写到根外）。
func TestHandleFile_postRejectsSymlinkEscapingRoot(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "link.md"), "本地占位")

	m := gomocker.NewMocker(t)
	m.Stub(symlinkEscape).Returns("/outside/target.md", true).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=link.md", strings.NewReader("写到根外")))
	if msg := decodeErrBody(t, rec); rec.Code != http.StatusBadRequest || msg != "path escapes root" {
		t.Fatalf("状态码 = %d, error = %q, want 400 + path escapes root", rec.Code, msg)
	}
	if _, err := os.Stat(filepath.Join(root, "link.md.tmp")); !os.IsNotExist(err) {
		t.Fatalf("被拦下时不该留下临时文件: %v", err)
	}
}

// 测：临时文件不再是固定的 `<目标>.tmp`，而是 os.CreateTemp 的随机后缀 + O_CREATE|O_EXCL。
// 于是「预先在稿件目录放一根 `x.md.tmp`（甚至是符号链接）把写入引到别处」这条路走不通：
// 名字猜不到、名字被占用时也不会复用。这里放一个诱饵文件，断言保存照常成功、诱饵一字未动。
func TestHandleFile_postIgnoresPlantedTmpFiles(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	planted := filepath.Join(root, "new.md.tmp")
	mustWrite(t, planted, "别人放好的诱饵")

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=new.md", strings.NewReader("正文")))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "new.md"))
	if err != nil || string(data) != "正文" {
		t.Fatalf("落盘内容不对: %q (%v)", data, err)
	}
	decoy, err := os.ReadFile(planted)
	if err != nil || string(decoy) != "别人放好的诱饵" {
		t.Fatalf("别人的文件被动过: %q (%v)", decoy, err)
	}
}

// 测：上传目标目录里藏着指向根外的符号链接（`dir` 只剥了文件名，链子是物理层的事）→ 400。
func TestHandleUpload_rejectsSymlinkEscapingRoot(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(symlinkEscape).Returns("/etc/target.md", true).Once()

	rec := httptest.NewRecorder()
	handleUpload(rec, multipartUploadRequest(t, "/api/upload", map[string]string{"dir": "linkdir"}, "x.md", "x"))
	if msg := decodeErrBody(t, rec); rec.Code != http.StatusBadRequest || msg != "path escapes root" {
		t.Fatalf("状态码 = %d, error = %q, want 400 + path escapes root", rec.Code, msg)
	}
}

// 测：保存路径上 Close 失败（延迟写入错误）→ 500；以及「临时文件也删不掉」只警告不叠错。
func TestHandleFile_postCloseFailureAndRemoveFailure(t *testing.T) {
	t.Run("Close 失败", func(t *testing.T) {
		closeStubRoot(t)
		m := gomocker.NewMocker(t)
		m.Stub((*os.File).Close).Returns(errors.New("close boom")).Twice()

		rec := httptest.NewRecorder()
		handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))
		if msg := decodeErrBody(t, rec); rec.Code != http.StatusInternalServerError || msg != "close boom" {
			t.Fatalf("状态码 = %d, error = %q, want 500 + close boom", rec.Code, msg)
		}
	})
	t.Run("失败后临时文件删不掉", func(t *testing.T) {
		root := t.TempDir()
		docRoot(t, root)
		m := gomocker.NewMocker(t)
		m.Stub((*os.File).Chmod).Returns(errors.New("chmod boom")).Once()
		m.Stub(os.Remove).Returns(errors.New("remove boom")).Once()

		rec := httptest.NewRecorder()
		handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))
		if msg := decodeErrBody(t, rec); rec.Code != http.StatusInternalServerError || msg != "chmod boom" {
			t.Fatalf("状态码 = %d, error = %q, want 500 + chmod boom（删不掉只警告，不该盖掉真正的错）", rec.Code, msg)
		}
	})
}

// 测：上传失败后临时文件也删不掉 → 仍然回原来那句错，警告只进日志。
func TestHandleUpload_removeFailureKeepsOriginalError(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	req := multipartUploadRequest(t, "/api/upload", nil, "x.md", "x")
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("预解析表单失败: %v", err)
	}
	m := gomocker.NewMocker(t)
	m.Stub((*os.File).Sync).Returns(errors.New("sync boom")).Once()
	m.Stub(os.Remove).Returns(errors.New("remove boom")).Once()

	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if msg := decodeErrBody(t, rec); rec.Code != http.StatusInternalServerError || msg != "sync boom" {
		t.Fatalf("状态码 = %d, error = %q, want 500 + sync boom", rec.Code, msg)
	}
}

// closeStubRoot 给「打桩 (*os.File).Close」这类用例准备稿件根。
// Stub 把真 Close 换掉了，文件句柄不会被释放，Windows 上 t.TempDir() 的自动清理就会撞上
// 「file is being used by another process」而把用例判红。这里改成手工目录 + 清理时忽略这一个
// 特定错误（进程退出时系统本来就回收句柄），而不是为了能打桩去改生产代码。
func closeStubRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "je-close-stub-")
	if err != nil {
		t.Fatalf("建临时目录失败: %v", err)
	}
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("建稿件根失败: %v", err)
	}
	t.Cleanup(func() {
		if e := os.RemoveAll(dir); e != nil && !strings.Contains(e.Error(), "being used by another process") {
			t.Errorf("清理 %s 失败: %v", dir, e)
		}
	})
	docRoot(t, root)
	return root
}

// 测：io.Copy 成功但 dst.Close() 报错（磁盘满 / SMB/NFS 断开的延迟写入错误通常在 Close 才报出来）
// → 必须 500，不能回 ok。以前 Close 挂在 defer 上，这个错误就被吞了：
// 接口告诉前端「已上传」，盘上却是个不完整甚至 0 字节的稿件。
func TestHandleUpload_closeErrorIsNotSwallowed(t *testing.T) {
	closeStubRoot(t)

	req := multipartUploadRequest(t, "/api/upload", nil, "x.md", "x")
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("预解析表单失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub((*os.File).Close).Returns(errors.New("close boom: 设备上没有空间")).Once()

	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	msg := decodeErrBody(t, rec)
	if !strings.Contains(msg, "写入未落盘") || !strings.Contains(msg, "设备上没有空间") {
		t.Fatalf("error = %q, 应说明写入未落盘并带上 Close 的原话", msg)
	}
	// 关键契约：这时绝不能回 ok —— 前端「已上传」+ 盘上残缺文件是最坏的组合。
	if strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("Close 失败却回了 ok: %s", rec.Body.String())
	}
}

// 测：io.Copy 已经失败、随后收尾 Close 也失败 → 回的还是 io.Copy 那句错，
// Close 的失败只进日志，不能把真正的错盖掉。
func TestHandleUpload_copyErrorThenCloseError(t *testing.T) {
	closeStubRoot(t)

	req := multipartUploadRequest(t, "/api/upload", nil, "x.md", "x")
	if err := req.ParseMultipartForm(32 << 20); err != nil {
		t.Fatalf("预解析表单失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(io.Copy).Returns(int64(7), errors.New("copy boom")).Once()
	m.Stub((*os.File).Close).Returns(errors.New("close boom")).Once()

	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if msg := decodeErrBody(t, rec); rec.Code != http.StatusInternalServerError || msg != "copy boom" {
		t.Fatalf("状态码 = %d, error = %q, want 500 + copy boom", rec.Code, msg)
	}
}

// ---------------- 稿件正文并发水位（X-Content-Hash / If-Content-Hash / ifContentHash） ----------------

// 测：GET 成功额外带出 X-Content-Hash（= 响应正文**字节**的 SHA-256，64 位小写十六进制）；
// 状态码、Content-Type、正文一字不改；空稿件带空字节的哈希；404 不带水位头。
func TestHandleFile_getSetsXContentHashHeader(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	const content = "\ufeff# 第一章\r\n主角推开门。\r\n" // BOM + CRLF：哈希按字节算，不是按字符
	mustWrite(t, filepath.Join(root, "ch01.md"), content)

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodGet, "/api/file?path=ch01.md", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/markdown; charset=utf-8" {
		t.Fatalf("Content-Type = %q，一字不许改", got)
	}
	if rec.Body.String() != content {
		t.Fatalf("正文被改写了: %q", rec.Body.String())
	}
	if got, want := rec.Header().Get("X-Content-Hash"), contentHashHex([]byte(content)); got != want {
		t.Fatalf("X-Content-Hash = %q, want %q", got, want)
	}

	mustWrite(t, filepath.Join(root, "empty.md"), "")
	rec2 := httptest.NewRecorder()
	handleFile(rec2, httptest.NewRequest(http.MethodGet, "/api/file?path=empty.md", nil))
	if got, want := rec2.Header().Get("X-Content-Hash"), contentHashHex(nil); got != want {
		t.Fatalf("空稿件 X-Content-Hash = %q, want 空字节哈希 %q（e3b0…，不是缺省）", got, want)
	}

	rec3 := httptest.NewRecorder()
	handleFile(rec3, httptest.NewRequest(http.MethodGet, "/api/file?path=ghost.md", nil))
	if rec3.Code != http.StatusNotFound || rec3.Header().Get("X-Content-Hash") != "" {
		t.Fatalf("404 不该带水位头: status=%d header=%q", rec3.Code, rec3.Header().Get("X-Content-Hash"))
	}
}

// 测：POST 带正确水位 → 200，响应 contentHash 与盘上正文一致（新水位的闭环：前端拿它存下一轮）。
func TestHandleFile_postFreshWatermarkReturnsDiskContentHash(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "旧正文")

	req := httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("新正文"))
	req.Header.Set("If-Content-Hash", contentHashHex([]byte("旧正文")))
	rec := httptest.NewRecorder()
	handleFile(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		SavedBytes  int64  `json:"saved_bytes"`
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "note.md"))
	if err != nil || string(data) != "新正文" {
		t.Fatalf("落盘不对: %q (%v)", data, err)
	}
	if resp.ContentHash != contentHashHex(data) || resp.ContentHash != contentHashHex([]byte("新正文")) {
		t.Fatalf("contentHash = %q, want 盘上正文的哈希", resp.ContentHash)
	}
	if resp.SavedBytes != int64(len("新正文")) {
		t.Fatalf("saved_bytes = %d，原有字段不许变", resp.SavedBytes)
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("留下临时文件: %v", leftovers)
	}
}

// 测：过期水位 → 409 恰好那句文案；盘上内容仍旧；没有任何 *.tmp-* 残留
// （检查排在 MkdirAll / CreateTemp 之前：绝不写盘、绝不建临时文件）。
func TestHandleFile_postStaleWatermark409TouchesNothing(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "旧正文")

	req := httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("覆盖尝试"))
	req.Header.Set("If-Content-Hash", contentHashHex([]byte("我当初读到的正文")))
	rec := httptest.NewRecorder()
	handleFile(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "manuscript changed concurrently, reload first" {
		t.Fatalf("error = %q, want 恰好 manuscript changed concurrently, reload first", msg)
	}
	if data, err := os.ReadFile(filepath.Join(root, "note.md")); err != nil || string(data) != "旧正文" {
		t.Fatalf("409 时动了稿件: %q (%v)", data, err)
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("409 留下了临时文件: %v", leftovers)
	}
}

// 测：不带水位（或头值为空串）→ 行为与从前一字不差；成功响应同样新增 contentHash。
func TestHandleFile_postWithoutWatermarkStillWorks(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "旧正文")

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("新正文")))
	if rec.Code != http.StatusOK {
		t.Fatalf("不带水位状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v", err)
	}
	if resp.ContentHash != contentHashHex([]byte("新正文")) {
		t.Fatalf("contentHash = %q, want 新正文的哈希", resp.ContentHash)
	}

	// 头在但值为空串 = 当作没带（向后兼容口径）。
	req2 := httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("又一轮"))
	req2.Header.Set("If-Content-Hash", "")
	rec2 := httptest.NewRecorder()
	handleFile(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("空串水位状态码 = %d, want 200 (body: %s)", rec2.Code, rec2.Body.String())
	}
	if data, err := os.ReadFile(filepath.Join(root, "note.md")); err != nil || string(data) != "又一轮" {
		t.Fatalf("空串水位下没照常保存: %q (%v)", data, err)
	}
}

// 测：水位形状不是 64 位十六进制 → 400 invalid content hash，且在任何磁盘操作之前收手：
// 已存在的稿件一字不动、不存在的稿件绝不因 400 被创建、不留临时文件。
func TestHandleFile_postMalformedWatermark400BeforeAnyDiskTouch(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "旧正文")

	const good = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	bad := []struct{ in, why string }{
		{"abc", "太短"},
		{good[:63], "63 位"},
		{good + "a", "65 位"},
		{"z3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", "64 位但含非 hex 字符"},
		{good[:20] + " " + good[21:], "64 字节里混空格"},
	}
	for _, c := range bad {
		for _, p := range []string{"note.md", "fresh.md"} { // 已存在 / 不存在：都必须 400 且没碰磁盘
			req := httptest.NewRequest(http.MethodPost, "/api/file?path="+p, strings.NewReader("正文"))
			req.Header.Set("If-Content-Hash", c.in)
			rec := httptest.NewRecorder()
			handleFile(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("path=%s（%s）状态码 = %d, want 400 (body: %s)", p, c.why, rec.Code, rec.Body.String())
			}
			if msg := decodeErrBody(t, rec); msg != "invalid content hash" {
				t.Errorf("path=%s（%s）error = %q, want 恰好 invalid content hash", p, c.why, msg)
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "note.md")); err != nil || string(data) != "旧正文" {
		t.Fatalf("400 动了已存在的稿件: %q (%v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(root, "fresh.md")); !os.IsNotExist(err) {
		t.Fatalf("400 竟然创建了新稿件: %v", err)
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("400 留下了临时文件: %v", leftovers)
	}
}

// 测：新建稿件带任意（形状合法、甚至明显对不上）的水位 → 照常成功：没有旧版本就谈不上并发覆盖。
func TestHandleFile_postNewFileIgnoresWatermark(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	req := httptest.NewRequest(http.MethodPost, "/api/file?path=sub/fresh.md", strings.NewReader("新稿件"))
	req.Header.Set("If-Content-Hash", contentHashHex([]byte("某个根本不存在的旧正文")))
	rec := httptest.NewRecorder()
	handleFile(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "sub", "fresh.md"))
	if err != nil || string(data) != "新稿件" {
		t.Fatalf("新稿件没落盘: %q (%v)", data, err)
	}
	var resp struct {
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v", err)
	}
	if resp.ContentHash != contentHashHex([]byte("新稿件")) {
		t.Fatalf("contentHash = %q, want 盘上正文的哈希", resp.ContentHash)
	}
}

// 测：水位比较大小写不敏感——全大写且相等 → 200；全大写但已过期 → 仍是 409（形状合法，不混进 400）。
func TestHandleFile_postWatermarkComparisonIsCaseInsensitive(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "正文A")

	req := httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("正文C"))
	req.Header.Set("If-Content-Hash", strings.ToUpper(contentHashHex([]byte("正文A"))))
	rec := httptest.NewRecorder()
	handleFile(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("全大写且相等的应放行: 状态码 = %d (body: %s)", rec.Code, rec.Body.String())
	}

	// 此刻盘上已是「正文C」；再拿「正文A」的大写水位去存 → 不等，409。
	req2 := httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("正文D"))
	req2.Header.Set("If-Content-Hash", strings.ToUpper(contentHashHex([]byte("正文A"))))
	rec2 := httptest.NewRecorder()
	handleFile(rec2, req2)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("大写过期水位状态码 = %d, want 409 (body: %s)", rec2.Code, rec2.Body.String())
	}
	if msg := decodeErrBody(t, rec2); msg != "manuscript changed concurrently, reload first" {
		t.Fatalf("error = %q", msg)
	}
	if data, err := os.ReadFile(filepath.Join(root, "note.md")); err != nil || string(data) != "正文C" {
		t.Fatalf("409 时动了稿件: %q (%v)", data, err)
	}
}

// 测：水位合法，但已存在的稿件读不出内容（权限、杀软占用）→ 500 带原话：
// 核验不了水位就绝不盲写；也不回 409——「并发改过」是没证据的结论。
// POST 这条流程里 handler 只在水位这一步用 os.ReadFile，打桩它即可。
func TestHandleFile_postWatermarkUnreadableExistingManuscript500(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "旧正文")

	m := gomocker.NewMocker(t)
	m.Stub(os.ReadFile).Returns(nil, errors.New("read boom: 拒绝访问")).Once()

	req := httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("盲写覆盖"))
	req.Header.Set("If-Content-Hash", contentHashHex([]byte("旧正文")))
	rec := httptest.NewRecorder()
	handleFile(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "read boom: 拒绝访问" {
		t.Fatalf("error = %q, want 读失败的原话", msg)
	}
	// 事后查盘必须绕开打桩：gomocker v2 的 Stub 超数时按钳制重复最后一组返回值（原函数到用例
	// 收尾才还原），这里再调 os.ReadFile 读到的会是桩——改用 os.Open 亲自看盘上是什么样。
	f, oerr := os.Open(filepath.Join(root, "note.md"))
	if oerr != nil {
		t.Fatalf("核验失败后打不开稿件: %v", oerr)
	}
	data, rerr := io.ReadAll(f)
	_ = f.Close()
	if rerr != nil || string(data) != "旧正文" {
		t.Fatalf("核验失败时动了稿件: %q (%v)", data, rerr)
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("500 留下了临时文件: %v", leftovers)
	}
}

// 测：写盘成功但复核那一步 os.Stat 报错 → 仍 200、saved_bytes 走既有兜底，
// 而 contentHash 刻意留空串：那一刻对盘上正文没把握，报一个「看起来很合法」的哈希
// 会让前端拿它当水位去存下一轮，把假保证锁进乐观锁里。（打桩姿势同 NilStatInfo 用例：
// MkdirAll / Rename 先 stub 成 no-op，免得被 MkdirAll 内部的 os.Stat 抢先消耗。）
func TestHandleFile_postVerificationFailureLeavesContentHashEmpty(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "note.md"), "旧")

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(os.Rename).Returns(nil).Once()
	m.Stub(os.Stat).Returns(nil, errors.New("stat boom: 拒绝访问")).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("新正文")))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		SavedBytes  int64  `json:"saved_bytes"`
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v", err)
	}
	if resp.SavedBytes != int64(len("新正文")) {
		t.Fatalf("saved_bytes = %d, want 按请求体兜底 %d", resp.SavedBytes, len("新正文"))
	}
	if resp.ContentHash != "" {
		t.Fatalf("复核失败时 contentHash 应为空串（宁缺勿假）, got %q", resp.ContentHash)
	}
}

// 测：上传带正确水位 + overwrite → 200；contentHash = 上传字节的哈希（与盘上一致）；原有字段不变。
func TestHandleUpload_freshWatermarkOverwriteReturnsContentHash(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "dup.md"), "old")

	req := multipartUploadRequest(t, "/api/upload",
		map[string]string{"overwrite": "true", "ifContentHash": contentHashHex([]byte("old"))}, "dup.md", "new")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK          bool   `json:"ok"`
		Path        string `json:"path"`
		Size        int64  `json:"size"`
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v", err)
	}
	if !resp.OK || resp.Path != "dup.md" || resp.Size != int64(len("new")) {
		t.Fatalf("原有字段被改动: %#v", resp)
	}
	data, err := os.ReadFile(filepath.Join(root, "dup.md"))
	if err != nil || string(data) != "new" {
		t.Fatalf("覆盖失败: %q (%v)", data, err)
	}
	if resp.ContentHash != contentHashHex(data) || resp.ContentHash != contentHashHex([]byte("new")) {
		t.Fatalf("contentHash = %q, want 上传字节（=盘上正文）的哈希", resp.ContentHash)
	}
}

// 测：上传带过期水位（即便勾选了 overwrite）→ 409 同一句文案；目标不动、不留临时文件。
// 乐观锁压在「覆盖」之上：勾选覆盖 ≠ 放弃水位。
func TestHandleUpload_staleWatermark409TouchesNothing(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "dup.md"), "old")

	req := multipartUploadRequest(t, "/api/upload",
		map[string]string{"overwrite": "true", "ifContentHash": contentHashHex([]byte("别人的版本"))}, "dup.md", "new")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "manuscript changed concurrently, reload first" {
		t.Fatalf("error = %q, want 恰好 manuscript changed concurrently, reload first", msg)
	}
	if data, err := os.ReadFile(filepath.Join(root, "dup.md")); err != nil || string(data) != "old" {
		t.Fatalf("409 时动了目标: %q (%v)", data, err)
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("409 留下了临时文件: %v", leftovers)
	}
}

// 测：两种 409 并存时，「同名已存在且未覆盖」的判定优先（它的先后顺序没被水位动过）。
func TestHandleUpload_existsConflict409PrecedesWatermark409(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "dup.md"), "old")

	req := multipartUploadRequest(t, "/api/upload",
		map[string]string{"ifContentHash": contentHashHex([]byte("错水位"))}, "dup.md", "new")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "文件已存在") {
		t.Fatalf("error = %q, 应优先老文案「文件已存在」（水位判定不许抢它的顺序）", msg)
	}
}

// 测：上传水位形状非法 → 400 invalid content hash；目标存在与否都止步于任何落盘动作之前。
func TestHandleUpload_malformedWatermark400(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "dup.md"), "old")

	for _, name := range []string{"dup.md", "fresh.md"} {
		req := multipartUploadRequest(t, "/api/upload",
			map[string]string{"overwrite": "true", "ifContentHash": "not-a-hash"}, name, "new")
		rec := httptest.NewRecorder()
		handleUpload(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: 状态码 = %d, want 400 (body: %s)", name, rec.Code, rec.Body.String())
		}
		if msg := decodeErrBody(t, rec); msg != "invalid content hash" {
			t.Errorf("%s: error = %q, want 恰好 invalid content hash", name, msg)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "dup.md")); err != nil || string(data) != "old" {
		t.Fatalf("400 动了已存在目标: %q (%v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(root, "fresh.md")); !os.IsNotExist(err) {
		t.Fatalf("400 创建了不存在的目标: %v", err)
	}
	if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
		t.Fatalf("400 留下了临时文件: %v", leftovers)
	}
}

// 测：目标不存在 + 过期（形状合法）水位 → 放行：新建上传没有可被并发覆盖的旧版本；
// 成功响应同样带 contentHash。
func TestHandleUpload_missingTargetIgnoresStaleWatermark(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	req := multipartUploadRequest(t, "/api/upload",
		map[string]string{"ifContentHash": contentHashHex([]byte("不存在的旧版本"))}, "fresh.md", "新稿件")
	rec := httptest.NewRecorder()
	handleUpload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "fresh.md"))
	if err != nil || string(data) != "新稿件" {
		t.Fatalf("新上传没落盘: %q (%v)", data, err)
	}
	var resp struct {
		ContentHash string `json:"contentHash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v", err)
	}
	if resp.ContentHash != contentHashHex([]byte("新稿件")) {
		t.Fatalf("contentHash = %q, want 上传字节的哈希", resp.ContentHash)
	}
}

// 测：上传水位同样大小写不敏感（全大写相等 → 放行）；
// 目标已存在但读不出内容 + 带水位 → 500，与 /api/file 一条口径。
func TestHandleUpload_watermarkCaseInsensitiveAndUnreadableTarget(t *testing.T) {
	t.Run("大写相等水位放行", func(t *testing.T) {
		root := t.TempDir()
		docRoot(t, root)
		mustWrite(t, filepath.Join(root, "dup.md"), "old")

		req := multipartUploadRequest(t, "/api/upload",
			map[string]string{"overwrite": "true", "ifContentHash": strings.ToUpper(contentHashHex([]byte("old")))}, "dup.md", "new")
		rec := httptest.NewRecorder()
		handleUpload(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
		}
	})
	t.Run("已存在但读不出 → 500", func(t *testing.T) {
		root := t.TempDir()
		docRoot(t, root)
		mustWrite(t, filepath.Join(root, "dup.md"), "old")

		m := gomocker.NewMocker(t)
		m.Stub(os.ReadFile).Returns(nil, errors.New("read boom: 拒绝访问")).Once()

		req := multipartUploadRequest(t, "/api/upload",
			map[string]string{"overwrite": "true", "ifContentHash": contentHashHex([]byte("old"))}, "dup.md", "new")
		rec := httptest.NewRecorder()
		handleUpload(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
		}
		if msg := decodeErrBody(t, rec); msg != "read boom: 拒绝访问" {
			t.Fatalf("error = %q, want 读失败的原话", msg)
		}
		// 同上：os.ReadFile 正被钳制的桩占着，事后查盘走 os.Open。
		f, oerr := os.Open(filepath.Join(root, "dup.md"))
		if oerr != nil {
			t.Fatalf("核验失败后打不开目标: %v", oerr)
		}
		data, rerr := io.ReadAll(f)
		_ = f.Close()
		if rerr != nil || string(data) != "old" {
			t.Fatalf("核验失败时动了目标: %q (%v)", data, rerr)
		}
		if leftovers := tmpLeftovers(t, root); len(leftovers) != 0 {
			t.Fatalf("500 留下了临时文件: %v", leftovers)
		}
	})
}
