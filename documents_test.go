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
		"x.just-edit.md",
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

// 测：POST 时 os.WriteFile（写临时文件）失败 → 500。
func TestHandleFile_postWriteFileError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.WriteFile).Returns(errors.New("write boom")).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "write boom" {
		t.Fatalf("error = %q, want write boom", msg)
	}
}

// 测：POST 时 os.Rename（原子替换）失败 → 500。
func TestHandleFile_postRenameError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.Rename).Returns(errors.New("rename boom")).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "rename boom" {
		t.Fatalf("error = %q, want rename boom", msg)
	}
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
		OK         bool   `json:"ok"`
		Path       string `json:"path"`
		SavedBytes int64  `json:"saved_bytes"`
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
	if _, err := os.Stat(filepath.Join(root, "sub", "note.md.tmp")); !os.IsNotExist(err) {
		t.Fatalf("临时 .tmp 文件应已被 Rename 掉, err = %v", err)
	}
}

// 测：POST 成功后 os.Stat 返回 nil FileInfo（info != nil 为假的兜底分支）→ saved_bytes = 0。
// 现实中 Rename 成功后 Stat 一般不会失败，只能打桩触发；注意 os.MkdirAll 内部也会调 os.Stat，
// 所以必须把 MkdirAll/WriteFile/Rename 一并打桩成 no-op，避免真实 MkdirAll 拿到 (nil, nil) 后空指针。
func TestHandleFile_postSuccessNilStatInfoYieldsZeroBytes(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(nil).Once()
	m.Stub(os.WriteFile).Returns(nil).Once()
	m.Stub(os.Rename).Returns(nil).Once()
	m.Stub(os.Stat).Returns(nil, nil).Once()

	rec := httptest.NewRecorder()
	handleFile(rec, httptest.NewRequest(http.MethodPost, "/api/file?path=note.md", strings.NewReader("内容")))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		SavedBytes int64 `json:"saved_bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if resp.SavedBytes != 0 {
		t.Fatalf("info 为 nil 时 saved_bytes 应为 0, got %d", resp.SavedBytes)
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

// 测：os.Create 失败 → 500（打桩 stdlib）。
func TestHandleUpload_createFileError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.Create).Returns(nil, errors.New("create boom")).Once()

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
		OK   bool   `json:"ok"`
		Path string `json:"path"`
		Size int64  `json:"size"`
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
