package main

// annotations.go 的单元测试：.just-edit/ 标注文件读写、五个 HTTP 接口、导出与 annTypeLabel，
// 逐分支覆盖（含全部错误分支）。真实读写走 t.TempDir()；
// 难构造的失败（os.MkdirAll / os.WriteFile / os.ReadFile / os.Stat 出错）用 gomocker v2 打桩。
//
// 「全修」第一批（数据安全与校验）后的新语义，本文件锁的是新契约：
//   - 标注文件读不动 → 500 "annotations file unreadable: <err>"，写接口绝不继续覆写；
//   - add/update/delete/export/json 统一 path 守卫（缺 path 400、穿越 400）；
//   - update/delete 对不存在的标注文件 → 404 "annotation not found" 且不落盘；
//   - delete 只删第一条同 id，响应 {ok,removed,count,savedAt}；
//   - add 校验 type/status 枚举、range 形状（只做形状，不按字节比对正文）、稿件必须存在、显式 id 查重 409；
//   - POST /api/annotations 必须显式带 annotations（缺失/null → 400），可选 ifSavedAt 乐观并发（不一致 → 409）；
//   - 「批次 1b」：POST /api/annotations 的整表覆盖对每一条按 add 同口径校验（type/status 枚举、range 形状、
//     空 id 生成 ann_<unixnano>、同批 id 查重），任一条非法 → 400 文案带 annotations[i] 下标且不写盘；
//     通过时按规范化后的列表落盘（补好的 status / id 写进去）——这是前端 app.js 唯一使用的标注写路径；
//   - export/json 只允许 GET，其它 → 405 "GET only"。
//
// 必须带编译参数运行（否则打桩不生效）：
//
//	go test -gcflags=all=-l -coverprofile=coverage_doc.out github.com/zhongjie-cai/just-edit
//
// 共享 helper（docRoot / mustWrite / decodeErrBody）定义在 documents_test.go，同包直接复用。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhongjie-cai/gomocker/v2"
)

// ---------------- 共享 helper ----------------

// annFilePath 返回 fileRel 对应的标注文件路径，出错即 t.Fatal。
func annFilePath(t *testing.T, fileRel string) string {
	t.Helper()
	p, err := annPathFor(fileRel)
	if err != nil {
		t.Fatalf("annPathFor(%q) 失败: %v", fileRel, err)
	}
	return p
}

// writeRawAnnotations 把原始 JSON 文本写入 fileRel 对应的标注文件。
func writeRawAnnotations(t *testing.T, fileRel, jsonText string) {
	t.Helper()
	if err := os.WriteFile(annFilePath(t, fileRel), []byte(jsonText), 0o644); err != nil {
		t.Fatalf("写标注文件失败: %v", err)
	}
}

// readRawAnnotations 读出 fileRel 对应标注文件的原始内容。
func readRawAnnotations(t *testing.T, fileRel string) string {
	t.Helper()
	data, err := os.ReadFile(annFilePath(t, fileRel))
	if err != nil {
		t.Fatalf("读标注文件失败: %v", err)
	}
	return string(data)
}

// annotationsFileAbsent 断言 fileRel 的标注文件**没有**落盘。
// 用 annotationFilePath（只读、不建目录）来检查：否则测试自身反而会把 .just-edit 建出来。
func annotationsFileAbsent(t *testing.T, fileRel string) {
	t.Helper()
	p := annotationFilePath(fileRel)
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("标注文件不该被创建出来: %s (stat = %v)", p, err)
	}
}

// seedManuscript 在当前 rootDir 下写一个稿件本体（add 的「稿件必须存在」前置）。
func seedManuscript(t *testing.T, rel string) {
	t.Helper()
	mustWrite(t, filepath.Join(rootDir, filepath.FromSlash(rel)), "# 标题\n第一段正文。\n")
}

// fixedNow 返回统一使用的打桩时间（2023-11-14T22:13:20Z）。
func fixedNow() time.Time { return time.Unix(1700000000, 0).UTC() }

// validAddBody 是满足 type/status/range 校验的最小 add 请求体（显式 id 由用例自行补）。
const validAddBody = `{"type":"comment","author":"张三","note":"加注","range":{"start":1,"end":4,"text":"abc"}}`

// decodeJSONBody 把响应体解成 map，便于断言「字段集合恰好是哪些键」。
func decodeJSONBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	return obj
}

// ---------------- annPathFor / annotationFilePath ----------------

// 测：annotationFilePath 与 annPathFor 给出同一个转义路径，但**不**创建 .just-edit 目录。
func TestAnnotationFilePath_samePathAsAnnPathForWithoutSideEffect(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	got := annotationFilePath("sub/ch01.md")
	want := filepath.Join(root, ".just-edit", "sub__ch01.md.annotations.json")
	if got != want {
		t.Fatalf("annotationFilePath = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(root, ".just-edit")); !os.IsNotExist(err) {
		t.Fatalf("只读路径计算不该创建 .just-edit 目录: %v", err)
	}
	// 与 annPathFor（写路径，会建目录）保持同一转义规则。
	viaWrite, err := annPathFor("sub/ch01.md")
	if err != nil {
		t.Fatalf("annPathFor 失败: %v", err)
	}
	if viaWrite != got {
		t.Fatalf("annPathFor 与 annotationFilePath 不一致: %q vs %q", viaWrite, got)
	}
}

// 测：成功分支——自动建 .just-edit 目录，相对路径里的 / 换成 __ 作文件名。
func TestAnnPathFor_buildsEscapedPathUnderJustEdit(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	p, err := annPathFor("sub/ch01.md")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	want := filepath.Join(root, ".just-edit", "sub__ch01.md.annotations.json")
	if p != want {
		t.Fatalf("annPathFor = %q, want %q", p, want)
	}
	if _, err := os.Stat(filepath.Join(root, ".just-edit")); err != nil {
		t.Fatalf(".just-edit 目录应已创建: %v", err)
	}
}

// 测：os.MkdirAll 失败分支——错误原样返回（打桩 stdlib）。
func TestAnnPathFor_mkdirAllErrorPropagates(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(errors.New("mkdir boom")).Once()

	if _, err := annPathFor("a.md"); err == nil || err.Error() != "mkdir boom" {
		t.Fatalf("MkdirAll 错误应原样返回, got %v", err)
	}
}

// ---------------- annotationFileExists / annotationSavedAt ----------------

// 测：标注文件存在 → true；不存在 → false（NotExist 不算错误）。
func TestAnnotationFileExists_trueWhenPresentFalseWhenAbsent(t *testing.T) {
	docRoot(t, t.TempDir())

	ok, err := annotationFileExists("a.md")
	if err != nil || ok {
		t.Fatalf("不存在应为 (false, nil), got (%v, %v)", ok, err)
	}
	if err := saveAnnotations("a.md", []Annotation{{ID: "x"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	ok, err = annotationFileExists("a.md")
	if err != nil || !ok {
		t.Fatalf("存在应为 (true, nil), got (%v, %v)", ok, err)
	}
}

// 测：os.Stat 出非 NotExist 错误 → 原样返回 error（打桩 stdlib）。
func TestAnnotationFileExists_statErrorPropagates(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.Stat).Returns(nil, errors.New("stat boom")).Once()

	ok, err := annotationFileExists("a.md")
	if err == nil || err.Error() != "stat boom" || ok {
		t.Fatalf("Stat 错误应原样返回, got (%v, %v)", ok, err)
	}
}

// 测：savedAt 水位——文件不存在为空串；存在为 mtime 的 RFC3339Nano UTC（Chtimes 钉成带纳秒的确定值）。
// 精度必须是纳秒级：秒级水位下同一秒内的两次写入撞成同一个值，乐观并发就检测不出来。
func TestAnnotationSavedAt_blankWhenAbsentRFC3339NanoWhenPresent(t *testing.T) {
	docRoot(t, t.TempDir())

	if got := annotationSavedAt("a.md"); got != "" {
		t.Fatalf("文件不存在时 savedAt = %q, want 空串", got)
	}
	if err := saveAnnotations("a.md", []Annotation{{ID: "x"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	stamp := time.Date(2024, 5, 1, 10, 0, 0, 123456700, time.UTC) // 纳秒取 100ns 的整数倍：Windows 的 mtime 粒度就是 100ns
	if err := os.Chtimes(annotationFilePath("a.md"), stamp, stamp); err != nil {
		t.Fatalf("Chtimes 失败: %v", err)
	}
	want := stamp.Format(time.RFC3339Nano)
	if got := annotationSavedAt("a.md"); got != want {
		t.Fatalf("savedAt = %q, want %q", got, want)
	}
	if got := annotationSavedAt("a.md"); !strings.Contains(got, ".1234567") {
		t.Fatalf("savedAt = %q 没带纳秒小数位，水位精度退化了", got)
	}
	// 秒级精度的 mtime 也照常回带（尾零按 Go 的 RFC3339Nano 规则消掉，不是 bug）。
	whole := time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(annotationFilePath("a.md"), whole, whole); err != nil {
		t.Fatalf("Chtimes 失败: %v", err)
	}
	if got := annotationSavedAt("a.md"); got != whole.Format(time.RFC3339) {
		t.Fatalf("整秒 mtime 的 savedAt = %q, want %q", got, whole.Format(time.RFC3339))
	}
}

// 测：同一秒内的两次写入，水位也必须互不相同（E 的动机：秒级 savedAt 会把「两次改动落在同一秒」
// 这种并发当成没变过，乐观并发检测直接漏掉）。
func TestAnnotationSavedAt_distinguishesWritesWithinSameSecond(t *testing.T) {
	docRoot(t, t.TempDir())

	if err := saveAnnotations("a.md", []Annotation{{ID: "v1"}}); err != nil {
		t.Fatalf("第一次保存失败: %v", err)
	}
	first := annotationSavedAt("a.md")

	// Windows 上文件 mtime 的粒度可以到 ~15.6ms，背靠背两次写入可能撞成同一个时间戳。
	// 所以给一个远小于 1 秒的重试窗口：既等得到时钟走一格，又仍然证明水位没有粗到「整秒」——
	// 整秒粒度正是秒级水位的漏检来源（同一秒内的两次改动会被认为没变过）。
	second := first
	deadline := time.Now().Add(200 * time.Millisecond)
	for second == first && time.Now().Before(deadline) {
		if err := saveAnnotations("a.md", []Annotation{{ID: "v2"}}); err != nil {
			t.Fatalf("保存失败: %v", err)
		}
		second = annotationSavedAt("a.md")
		if second == first {
			<-time.After(2 * time.Millisecond)
		}
	}

	if first == "" || second == "" {
		t.Fatalf("两次保存之后水位不该为空: %q / %q", first, second)
	}
	if second == first {
		t.Fatalf("200ms 内多次写入水位始终是 %q：没等到亚秒级变化", first)
	}
	if !strings.Contains(second, ".") {
		t.Fatalf("水位 %q 不带小数秒，精度粗于纳秒级", second)
	}
	for _, s := range []string{first, second} {
		if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
			t.Errorf("savedAt = %q 不是合法 RFC3339Nano: %v", s, err)
		}
	}
}

// ---------------- 枚举校验 ----------------

// 测：type / status 白名单——五个合法 type、两个合法 status，其余（含空串）都非法。
func TestValidAnnTypeAndStatus(t *testing.T) {
	for _, ok := range []string{"comment", "highlight", "insert", "delete", "replace"} {
		if !validAnnType(ok) {
			t.Errorf("validAnnType(%q) 应为 true", ok)
		}
	}
	for _, bad := range []string{"", "Comment", "unknown", "批注"} {
		if validAnnType(bad) {
			t.Errorf("validAnnType(%q) 应为 false", bad)
		}
	}
	for _, ok := range []string{"open", "resolved"} {
		if !validAnnStatus(ok) {
			t.Errorf("validAnnStatus(%q) 应为 true", ok)
		}
	}
	for _, bad := range []string{"", "Open", "wip", "已解决"} {
		if validAnnStatus(bad) {
			t.Errorf("validAnnStatus(%q) 应为 false", bad)
		}
	}
}

// ---------------- loadAnnotations ----------------

// 测：annPathFor 失败 → 直接向上抛错（loadAnnotations 的第一个 err != nil 分支）。
func TestLoadAnnotations_annPathForErrorPropagates(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(errors.New("mkdir boom")).Once()

	if _, err := loadAnnotations("a.md"); err == nil || err.Error() != "mkdir boom" {
		t.Fatalf("annPathFor 错误应原样返回, got %v", err)
	}
}

// 测：标注文件不存在 → os.IsNotExist 分支 → 返回空切片而非报错。
func TestLoadAnnotations_missingFileReturnsEmptySlice(t *testing.T) {
	docRoot(t, t.TempDir())

	list, err := loadAnnotations("fresh.md")
	if err != nil {
		t.Fatalf("文件不存在不该报错: %v", err)
	}
	if list == nil || len(list) != 0 {
		t.Fatalf("应返回空切片, got %#v", list)
	}
}

// 测：ReadFile 出非 NotExist 错误 → 返回错误分支（打桩 os.ReadFile）。
func TestLoadAnnotations_readFileErrorPropagates(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.ReadFile).Returns(nil, errors.New("read boom")).Once()

	if _, err := loadAnnotations("a.md"); err == nil || err.Error() != "read boom" {
		t.Fatalf("ReadFile 错误应原样返回, got %v", err)
	}
}

// 测：容忍 BOM——Windows 编辑器加过 EF BB BF 的文件也能正常解析。
func TestLoadAnnotations_stripsUTF8BOM(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "bom.md", "\xef\xbb\xbf{\"file\":\"bom.md\",\"annotations\":[{\"id\":\"b1\",\"author\":\"张三\"}]}\n")

	list, err := loadAnnotations("bom.md")
	if err != nil {
		t.Fatalf("带 BOM 也应能解析: %v", err)
	}
	if len(list) != 1 || list[0].ID != "b1" || list[0].Author != "张三" {
		t.Fatalf("解析结果不对: %#v", list)
	}
}

// 测：非法 JSON → json.Unmarshal 错误分支。
func TestLoadAnnotations_invalidJSONReturnsError(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "broken.md", "这根本不是 JSON{{{")

	if _, err := loadAnnotations("broken.md"); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}

// 测：annotations 字段为 null → af.Annotations == nil 分支 → 兜底成空切片。
func TestLoadAnnotations_nullAnnotationsBecomesEmptySlice(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "null.md", `{"file":"null.md","annotations":null}`)

	list, err := loadAnnotations("null.md")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if list == nil || len(list) != 0 {
		t.Fatalf("null 应兜底成空切片, got %#v", list)
	}
}

// 测：正常读取多条标注（各字段完整往返）。
func TestLoadAnnotations_readsAllFields(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "ok.md", `{"file":"ok.md","annotations":[
		{"id":"a1","type":"comment","author":"李四","note":"这里要改","range":{"start":3,"end":7,"text":"abcd"},
		 "status":"resolved","created_at":"2023-01-01T00:00:00Z","updated_at":"2023-01-02T00:00:00Z"}]}`)

	list, err := loadAnnotations("ok.md")
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("应有 1 条, got %d", len(list))
	}
	a := list[0]
	if a.ID != "a1" || a.Type != "comment" || a.Author != "李四" || a.Status != "resolved" {
		t.Fatalf("字段不对: %#v", a)
	}
	if a.Range.Start != 3 || a.Range.End != 7 || a.Range.Text != "abcd" {
		t.Fatalf("range 不对: %#v", a.Range)
	}
	if !a.CreatedAt.Equal(time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("created_at 不对: %v", a.CreatedAt)
	}
}

// ---------------- saveAnnotations ----------------

// 测：annPathFor 失败 → 直接向上抛错。
func TestSaveAnnotations_annPathForErrorPropagates(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.MkdirAll).Returns(errors.New("mkdir boom")).Once()

	if err := saveAnnotations("a.md", nil); err == nil || err.Error() != "mkdir boom" {
		t.Fatalf("annPathFor 错误应原样返回, got %v", err)
	}
}

// 测：list == nil 分支——落盘应是 "annotations": [] 而不是 null。
func TestSaveAnnotations_nilListWritesEmptyArray(t *testing.T) {
	docRoot(t, t.TempDir())

	if err := saveAnnotations("nil.md", nil); err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	raw := readRawAnnotations(t, "nil.md")
	if !strings.Contains(raw, `"annotations": []`) {
		t.Fatalf("nil 列表应序列化成空数组: %s", raw)
	}
	if !strings.Contains(raw, `"file": "nil.md"`) {
		t.Fatalf("应记录 file 字段: %s", raw)
	}
}

// 测：写入后读回，字段完整往返。
func TestSaveAnnotations_roundTrip(t *testing.T) {
	docRoot(t, t.TempDir())

	in := []Annotation{
		{ID: "x1", Type: "highlight", Author: "王五", Range: Range{Start: 0, End: 2, Text: "ab"}, Status: "open",
			CreatedAt: fixedNow(), UpdatedAt: fixedNow()},
		{ID: "x2", Type: "insert", Note: "补一句", Status: "open"},
	}
	if err := saveAnnotations("rt.md", in); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	out, err := loadAnnotations("rt.md")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if len(out) != 2 || out[0].ID != "x1" || out[1].ID != "x2" || out[1].Note != "补一句" {
		t.Fatalf("往返不一致: %#v", out)
	}
}

// 测：os.WriteFile 失败分支——错误原样返回（打桩 stdlib）。
func TestSaveAnnotations_writeFileErrorPropagates(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.WriteFile).Returns(errors.New("write boom")).Once()

	if err := saveAnnotations("a.md", []Annotation{{ID: "z"}}); err == nil || err.Error() != "write boom" {
		t.Fatalf("WriteFile 错误应原样返回, got %v", err)
	}
}

// ---------------- handleAnnotations：path 守卫 ----------------

// 测：缺 ?path= → 400。
func TestHandleAnnotations_missingPath(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodGet, "/api/annotations", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "missing ?path=" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：穿越 / 非法 path → resolve 拦下 → 400（GET 与 POST 同结论，与 export/md 一致）。
func TestHandleAnnotations_resolveGuardRejectsTraversal(t *testing.T) {
	docRoot(t, t.TempDir())

	q := "?path=" + url.QueryEscape("../secret.md")
	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodGet, "/api/annotations"+q, nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET 穿越 path 状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q, 应包含 path escapes root", msg)
	}

	rec2 := httptest.NewRecorder()
	handleAnnotations(rec2, httptest.NewRequest(http.MethodPost, "/api/annotations"+q,
		strings.NewReader(`{"annotations":[{"id":"x"}]}`)))
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("POST 穿越 path 状态码 = %d, want 400", rec2.Code)
	}
	if msg := decodeErrBody(t, rec2); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "../secret.md")
}

// ---------------- handleAnnotations：GET ----------------

// 测：GET 成功分支——返回 file + annotations + savedAt（标注文件存在时为 RFC3339Nano，含纳秒小数位）。
func TestHandleAnnotations_getSuccess(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "g1", Type: "comment", Status: "open"}}); err != nil {
		t.Fatalf("预置数据失败: %v", err)
	}
	stamp := time.Date(2024, 3, 3, 4, 5, 6, 700, time.UTC)
	if err := os.Chtimes(annotationFilePath("ch01.md"), stamp, stamp); err != nil {
		t.Fatalf("Chtimes 失败: %v", err)
	}

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodGet, "/api/annotations?path=ch01.md", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	obj := decodeJSONBody(t, rec)
	if obj["file"] != "ch01.md" {
		t.Errorf("file = %#v", obj["file"])
	}
	list, ok := obj["annotations"].([]any)
	if !ok || len(list) != 1 || list[0].(map[string]any)["id"] != "g1" {
		t.Fatalf("annotations 不对: %#v", obj["annotations"])
	}
	if obj["savedAt"] != stamp.Format(time.RFC3339Nano) {
		t.Errorf("savedAt = %#v, want %q", obj["savedAt"], stamp.Format(time.RFC3339Nano))
	}
}

// 测：GET 但标注文件不存在 → 200 + 空数组 + savedAt 为空串（只读不建文件）。
func TestHandleAnnotations_getMissingFileIsEmptyWithBlankSavedAt(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodGet, "/api/annotations?path=fresh.md", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	obj := decodeJSONBody(t, rec)
	if list, ok := obj["annotations"].([]any); !ok || len(list) != 0 {
		t.Fatalf("应为空数组: %#v", obj["annotations"])
	}
	if obj["savedAt"] != "" {
		t.Errorf("savedAt = %#v, want 空串", obj["savedAt"])
	}
	annotationsFileAbsent(t, "fresh.md")
}

// 测：GET 但标注文件损坏 → loadAnnotations 失败 → 500，文案带 annotations file unreadable 前缀。
func TestHandleAnnotations_getLoadError(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "bad.md", "oops 不是 JSON")

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodGet, "/api/annotations?path=bad.md", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "annotations file unreadable: ") {
		t.Fatalf("error = %q, 应以 annotations file unreadable: 开头", msg)
	}
}

// ---------------- handleAnnotations：POST 整表覆盖 ----------------

// 测：POST 请求体非法 JSON → 400 "invalid json: ..."。
func TestHandleAnnotations_postInvalidJSON(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations": [`)))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "invalid json: ") {
		t.Fatalf("error = %q, 应以 invalid json: 开头", msg)
	}
}

// 测：POST 缺 annotations 字段 / 为 null → 400 "missing annotations field"，绝不静默清表。
// （旧契约允许 `{}` 与 null 把整表清成 []；新契约明确拒绝——原「缺省也 200」的断言按新行为改写。）
func TestHandleAnnotations_postRejectsMissingOrNullAnnotations(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "keep"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	before := readRawAnnotations(t, "ch01.md")

	for _, body := range []string{`{}`, `{"annotations":null}`, `{"ifSavedAt":"2020-01-01T00:00:00Z"}`} {
		rec := httptest.NewRecorder()
		handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s 状态码 = %d, want 400", body, rec.Code)
		}
		if msg := decodeErrBody(t, rec); msg != "missing annotations field" {
			t.Fatalf("body %s error = %q", body, msg)
		}
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("被拒的覆盖请求改动了落盘文件:\n%s", after)
	}
}

// 测：POST 带 ifSavedAt 且与当前水位不一致 → 409，落盘一字未改；一致则 200。
func TestHandleAnnotations_postIfSavedAtConflictAndMatch(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "cur"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	stamp := time.Date(2024, 6, 1, 8, 0, 0, 500000, time.UTC) // 带纳秒：水位比对的就是 RFC3339Nano 串
	if err := os.Chtimes(annotationFilePath("ch01.md"), stamp, stamp); err != nil {
		t.Fatalf("Chtimes 失败: %v", err)
	}
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations":[{"id":"stale"}],"ifSavedAt":"2000-01-01T00:00:00Z"}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("水位不一致状态码 = %d, want 409", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "annotations changed concurrently, reload first" {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("409 之后落盘文件被改动:\n%s", after)
	}

	rec2 := httptest.NewRecorder()
	handleAnnotations(rec2, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations":[{"id":"fresh","type":"comment","range":{"start":0,"end":2,"text":"第一段"}}],"ifSavedAt":"`+stamp.Format(time.RFC3339Nano)+`"}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("水位一致应 200, got %d (%s)", rec2.Code, rec2.Body.String())
	}
	obj := decodeJSONBody(t, rec2)
	if obj["ok"] != true || obj["count"] != float64(1) {
		t.Fatalf("响应内容不对: %#v", obj)
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 1 || list[0].ID != "fresh" {
		t.Fatalf("覆盖结果不对: %v %#v", err, list)
	}
}

// 测（Windows 回归锁）：连续落盘的水位必须**严格前进**。
// NTFS 上连续 WriteFile + Stat 有概率读到同一个 mtime（本机实测 3000 次里 1303 次相同，Linux 0 次），
// 那样 ifSavedAt 的乐观并发就完全检测不出来 —— 这条在 GitHub 的 Windows runner 上红过一次。
func TestSaveAnnotations_watermarkStrictlyAdvances(t *testing.T) {
	docRoot(t, t.TempDir())
	prev := ""
	for i := 0; i < 200; i++ {
		if err := saveAnnotations("ch01.md", []Annotation{{ID: fmt.Sprintf("a%d", i)}}); err != nil {
			t.Fatalf("第 %d 次保存失败: %v", i, err)
		}
		cur := annotationSavedAt("ch01.md")
		if cur == "" {
			t.Fatalf("第 %d 次保存后水位是空串", i)
		}
		if prev != "" {
			pt, err1 := time.Parse(time.RFC3339Nano, prev)
			ct, err2 := time.Parse(time.RFC3339Nano, cur)
			if err1 != nil || err2 != nil {
				t.Fatalf("水位不是 RFC3339Nano: %q / %q", prev, cur)
			}
			if !ct.After(pt) {
				t.Fatalf("第 %d 次保存后水位没前进: %q → %q（惰性 mtime 又露馅了）", i, prev, cur)
			}
		}
		prev = cur
	}
	// 上一次水位在未来（同步盘 / 手工 touch 过）时，新水位要从它往后推，而不是把时间戳拽回当下。
	future := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(annotationFilePath("ch01.md"), future, future); err != nil {
		t.Fatalf("Chtimes 失败: %v", err)
	}
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "z"}}); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	if got := annotationSavedAt("ch01.md"); !strings.HasPrefix(got, "2099-01-01") {
		t.Errorf("未来水位之上还要前进: %q", got)
	}
}

func TestStampAfterWrite(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.annotations.json")
	if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	stampOf := func() time.Time {
		t.Helper()
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("Stat 失败: %v", err)
		}
		return info.ModTime().UTC()
	}
	nearNow := func(why string) {
		t.Helper()
		if d := time.Since(stampOf()); d < -5*time.Second || d > 5*time.Second {
			t.Errorf("%s：水位应在当下附近，实际偏差 %v", why, d)
		}
	}

	if err := stampAfterWrite(p, ""); err != nil {
		t.Fatalf("没有旧水位时不该报错: %v", err)
	}
	nearNow("prev 为空")

	future := time.Date(2099, 5, 6, 7, 8, 9, 123456700, time.UTC)
	if err := stampAfterWrite(p, future.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("未来旧水位时不该报错: %v", err)
	}
	if got := stampOf(); !got.Equal(future.Add(time.Millisecond)) {
		t.Errorf("未来旧水位应 +1ms 前进: got %s", got.Format(time.RFC3339Nano))
	}
	if err := stampAfterWrite(p, "不是个时间"); err != nil {
		t.Fatalf("旧水位是垃圾串时不该报错: %v", err)
	}
	nearNow("旧水位解析失败")
	if err := stampAfterWrite(p, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("旧水位在过去时不该报错: %v", err)
	}
	nearNow("旧水位在过去")

	m := gomocker.NewMocker(t)
	m.Mock(os.Chtimes).Expects(gomocker.Anything(), gomocker.Anything(), gomocker.Anything()).
		Returns(errors.New("read-only volume")).Once()
	if err := stampAfterWrite(p, ""); err == nil {
		t.Error("Chtimes 的错误要原样传出来（调用方只打日志，不该当成保存失败）")
	}
}

// 测：数据已经写下去了，水位推不动（只读卷 / 权限怪相）不能报「保存失败」，但要打一声：
// 那样并发检测在这台机器上会变迟钝，运维得看得见。
func TestSaveAnnotations_stampFailureIsNotAFailure(t *testing.T) {
	docRoot(t, t.TempDir())
	m := gomocker.NewMocker(t)
	m.Mock(os.Chtimes).Expects(gomocker.Anything(), gomocker.Anything(), gomocker.Anything()).
		Returns(errors.New("read-only volume")).Once()
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a"}}); err != nil {
		t.Fatalf("Chtimes 失败不该让保存失败: %v", err)
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 1 || list[0].ID != "a" {
		t.Fatalf("数据必须真的落盘: %v %#v", err, list)
	}
}

// 测：POST 覆盖但现有标注文件读不动 → 500，绝不覆写（数据安全核心分支）。
func TestHandleAnnotations_postLoadErrorNeverOverwrites(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "ch01.md", `{"file":"ch01.md","annotations":[{"id":"手写的",},]}`)
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations":[{"id":"新覆写"}]}`)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "annotations file unreadable: ") {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("读不动时绝不该覆写标注文件:\n%s", after)
	}
}

// 测：POST 保存失败（os.WriteFile 打桩报错）→ 500。
func TestHandleAnnotations_postSaveError(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.WriteFile).Returns(errors.New("write boom")).Once()

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations":[{"id":"p1","type":"comment","range":{"start":0,"end":1}}]}`)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "write boom" {
		t.Fatalf("error = %q, want write boom", msg)
	}
}

// 测：POST 成功分支——整体覆盖并回 {ok,count,savedAt}；空数组也合法。
func TestHandleAnnotations_postSuccessOverwritesAll(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "old1"}, {ID: "old2"}}); err != nil {
		t.Fatalf("预置数据失败: %v", err)
	}

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations":[{"id":"new1","type":"comment","note":"覆盖","range":{"start":0,"end":2},"status":"resolved"},{"id":"new2","type":"highlight","range":{"start":3,"end":9}}]}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	obj := decodeJSONBody(t, rec)
	if obj["ok"] != true || obj["count"] != float64(2) {
		t.Fatalf("响应内容不对: %#v", obj)
	}
	// 写操作回带的水位就是磁盘 mtime 的 RFC3339Nano（批次 2 起改成纳秒级）。
	info, serr := os.Stat(annotationFilePath("ch01.md"))
	if serr != nil {
		t.Fatalf("stat 标注文件失败: %v", serr)
	}
	wantSavedAt := info.ModTime().UTC().Format(time.RFC3339Nano)
	if s, _ := obj["savedAt"].(string); s != wantSavedAt {
		t.Errorf("savedAt = %q, want 磁盘 mtime 的 RFC3339Nano %q", s, wantSavedAt)
	} else if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
		t.Errorf("savedAt = %q 不是 RFC3339Nano: %v", s, err)
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if len(list) != 2 || list[0].ID != "new1" || list[1].ID != "new2" {
		t.Fatalf("覆盖结果不对: %#v", list)
	}
	if _, err := os.Stat(filepath.Join(root, ".just-edit")); err != nil {
		t.Fatalf("目录不该被破坏: %v", err)
	}
}

// ---------------- handleAnnotations：POST 逐条校验 + 规范化（批次 1b） ----------------

// 测：整表覆盖对**每一条**按 add 同口径校验——未知/缺省 type、非法 status、range 形状、
// 同一批里重复 id，一律 400 且文案带条目下标 annotations[i]；校验在写盘之前，落盘文件一字未改。
// （前端 app.js 只走这条写路径，add 上的校验够不到 UI，所以这里必须自己拦。）
func TestHandleAnnotations_postRejectsEachInvalidEntry(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "keep", Type: "comment", Status: "open", Range: Range{Start: 0, End: 1}}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	before := readRawAnnotations(t, "ch01.md")

	cases := []struct {
		what string
		body string
		want string
	}{
		{"未知 type", `[{"id":"x","type":"批注","range":{"start":0,"end":1}}]`, "annotations[0]: invalid type: 批注"},
		{"缺省 type（空串）", `[{"id":"x","range":{"start":0,"end":1}}]`, "annotations[0]: invalid type: "},
		{"非法 status（第 2 条）", `[{"id":"a","type":"comment","status":"resolved","range":{"start":0,"end":1}},` +
			`{"id":"b","type":"comment","status":"wip","range":{"start":0,"end":1}}]`, "annotations[1]: invalid status: wip"},
		{"range 起点为负", `[{"id":"x","type":"comment","range":{"start":-1,"end":3}}]`, "annotations[0]: invalid range"},
		{"缺省 range（零宽）", `[{"id":"a","type":"comment","range":{"start":0,"end":1}},{"id":"b","type":"comment"}]`, "annotations[1]: invalid range"},
		{"end == start", `[{"id":"x","type":"comment","range":{"start":4,"end":4}}]`, "annotations[0]: invalid range"},
		{"同批重复 id", `[{"id":"dup","type":"comment","range":{"start":0,"end":1}},` +
			`{"id":"dup","type":"highlight","range":{"start":2,"end":3}}]`, "annotations[1]: duplicate id: dup"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
			strings.NewReader(`{"annotations":`+c.body+`}`)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: 状态码 = %d, want 400 (%s)", c.what, rec.Code, rec.Body.String())
		}
		if msg := decodeErrBody(t, rec); msg != c.want {
			t.Errorf("%s: error = %q, want %q", c.what, msg, c.want)
		}
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("被逐条校验拒掉的覆盖请求改动了落盘文件:\n%s", after)
	}
}

// 测：合法列表里的缺省值被规范化后写回——status 空 → open、id 空 → ann_<unixnano>（now 打桩）；
// 显式给出的 id / status 原样保留；响应仍是 {ok,count,savedAt}。
func TestHandleAnnotations_postNormalizesBlankStatusAndID(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once() // 只有那条空 id 需要生成

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations":[{"id":"keep","type":"replace","status":"resolved","range":{"start":0,"end":2,"text":"第一章"}},`+
			`{"type":"highlight","range":{"start":5,"end":6,"text":"越界也无所谓"}}]}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	obj := decodeJSONBody(t, rec)
	if obj["ok"] != true || obj["count"] != float64(2) {
		t.Fatalf("响应内容不对: %#v", obj)
	}
	if s, _ := obj["savedAt"].(string); s == "" {
		t.Errorf("覆盖成功后 savedAt 不该为空: %#v", obj)
	}
	wantID := "ann_" + strconv.FormatInt(fixedNow().UnixNano(), 10)

	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 2 {
		t.Fatalf("读回失败: %v %#v", err, list)
	}
	if list[0].ID != "keep" || list[0].Status != "resolved" {
		t.Errorf("显式给出的 id / status 不该被动: %#v", list[0])
	}
	if list[1].ID != wantID {
		t.Errorf("空 id 应生成 %q, got %q", wantID, list[1].ID)
	}
	if list[1].Status != "open" {
		t.Errorf("空 status 应规范化成 open, got %q", list[1].Status)
	}
	// 补好的值必须真的落盘，不是只在内存里改。
	raw := readRawAnnotations(t, "ch01.md")
	if !strings.Contains(raw, wantID) {
		t.Errorf("生成的 id 没写进文件:\n%s", raw)
	}
	if n := strings.Count(raw, `"status": "open"`); n != 1 {
		t.Errorf("规范化出来的 open 应只出现 1 次（另一条是 resolved）, got %d:\n%s", n, raw)
	}
}

// 测：空 id 生成出来的值与同批另一条显式 id 撞上 → 也算重复（400），且不创建标注文件。
func TestHandleAnnotations_postGeneratedIDCollidesInBatch(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once()

	generated := "ann_" + strconv.FormatInt(fixedNow().UnixNano(), 10)
	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodPost, "/api/annotations?path=ch01.md",
		strings.NewReader(`{"annotations":[{"id":"`+generated+`","type":"comment","range":{"start":0,"end":1}},`+
			`{"type":"comment","range":{"start":0,"end":2}}]}`)))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "annotations[1]: duplicate id: "+generated {
		t.Fatalf("error = %q, want annotations[1]: duplicate id: %s", msg, generated)
	}
	annotationsFileAbsent(t, "ch01.md")
}

// 测：既不是 GET 也不是 POST → default 分支 405。
func TestHandleAnnotations_methodNotAllowed(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotations(rec, httptest.NewRequest(http.MethodDelete, "/api/annotations?path=ch01.md", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d, want 405", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "GET/POST only" {
		t.Fatalf("error = %q", msg)
	}
}

// ---------------- handleAnnotationAdd ----------------

// 测：方法不是 POST → 405（方法守卫先于 path 守卫）。
func TestHandleAnnotationAdd_rejectsNonPOST(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodGet, "/api/annotations/add?path=ch01.md", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d, want 405", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "POST only" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：缺 ?path= → 400，且不再往 .just-edit/.annotations.json 写东西（旧契约的空 path 落盘已废除）。
func TestHandleAnnotationAdd_missingPath(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add", strings.NewReader(validAddBody)))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "missing ?path=" {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "")
}

// 测：穿越 path → resolve 400，与 export/md 同结论，不落任何标注文件。
func TestHandleAnnotationAdd_traversalPathRejected(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost,
		"/api/annotations/add?path="+url.QueryEscape("../../etc/passwd"), strings.NewReader(validAddBody)))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "../../etc/passwd")
}

// 测：请求体非法 JSON → 400（解码错误文案原样返回）。
func TestHandleAnnotationAdd_invalidJSON(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader("{")))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
}

// 测：type 校验——未知类型 / 缺省（空串）→ 400 "invalid type: <v>"，不落盘。
// （旧契约不校验 type，空串照收；本用例按新契约改写。）
func TestHandleAnnotationAdd_invalidType(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	for _, body := range []string{
		`{"type":"完全没见过的类型","range":{"start":0,"end":1}}`,
		`{"note":"没有 type","range":{"start":0,"end":1}}`,
	} {
		rec := httptest.NewRecorder()
		handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
			strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("状态码 = %d, want 400 (body: %s)", rec.Code, body)
		}
		if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "invalid type: ") {
			t.Fatalf("error = %q, 应以 invalid type: 开头", msg)
		}
	}
	annotationsFileAbsent(t, "ch01.md")
}

// 测：status 校验——显式给了非法值 → 400 "invalid status: <v>"；缺省仍默认 open（默认分支见 defaults 用例）。
func TestHandleAnnotationAdd_invalidStatus(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(`{"type":"comment","status":"wip","range":{"start":0,"end":1}}`)))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "invalid status: wip" {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "ch01.md")
}

// 测：range 只做形状校验——start<0、end<=start → 400 "invalid range"；
// 形状合法但超出正文的（UTF-16 下标语义）不在这里拦。
func TestHandleAnnotationAdd_invalidRangeShape(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	for _, body := range []string{
		`{"type":"comment","range":{"start":-1,"end":5}}`,
		`{"type":"comment","range":{"start":5,"end":5}}`,
		`{"type":"comment","range":{"start":5,"end":4}}`,
		`{"type":"comment"}`, // 缺省 range = {0,0,""} → end<=start
	} {
		rec := httptest.NewRecorder()
		handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
			strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("状态码 = %d, want 400 (body: %s)", rec.Code, body)
		}
		if msg := decodeErrBody(t, rec); msg != "invalid range" {
			t.Fatalf("error = %q, want invalid range (body: %s)", msg, body)
		}
	}

	// 形状合法但正文里根本没有对应内容 → 仍应 200（不按字节比对正文，CJK 偏移语义不同）。
	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(`{"type":"highlight","range":{"start":999999,"end":1000000,"text":"正文里根本没有这段"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("形状合法的越界 range 应 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// 测：稿件本体不存在 → 404 "manuscript not found"，不创建标注文件。
func TestHandleAnnotationAdd_manuscriptNotFound(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ghost.md",
		strings.NewReader(validAddBody)))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "manuscript not found" {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "ghost.md")
}

// 测：现有标注文件读不动 → 500 "annotations file unreadable"，坏文件原样保留（不覆写丢数据）。
func TestHandleAnnotationAdd_loadErrorNeverOverwrites(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")
	writeRawAnnotations(t, "ch01.md", "这真的不是 JSON")
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(validAddBody)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "annotations file unreadable: ") {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("add 在标注文件读不动时不该覆写它:\n%s", after)
	}
}

// 测：显式给的 id 已存在 → 409 "duplicate id"，文件不变。
func TestHandleAnnotationAdd_duplicateIDConflict(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1", Type: "comment"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(`{"id":"a1","type":"comment","range":{"start":0,"end":1}}`)))

	if rec.Code != http.StatusConflict {
		t.Fatalf("状态码 = %d, want 409", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "duplicate id" {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("409 不该改动落盘文件:\n%s", after)
	}
}

// 测：ID/Status/CreatedAt 全缺省 → 走三条兜底分支（ID 用打桩 now 生成、Status=open、CreatedAt=now），
// UpdatedAt 也取打桩 now；响应 = 标注本体摊平 + savedAt。
func TestHandleAnnotationAdd_defaultsMissingFields(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Times(3) // ID 一次、CreatedAt 一次、UpdatedAt 一次

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(validAddBody)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	obj := decodeJSONBody(t, rec)
	wantID := "ann_" + strconv.FormatInt(fixedNow().UnixNano(), 10)
	if obj["id"] != wantID {
		t.Fatalf("生成的 ID = %#v, want %q", obj["id"], wantID)
	}
	if obj["status"] != "open" {
		t.Fatalf("缺省 status 应为 open, got %#v", obj["status"])
	}
	if obj["created_at"] != fixedNow().Format(time.RFC3339) || obj["updated_at"] != fixedNow().Format(time.RFC3339) {
		t.Fatalf("created/updated 应为打桩时间: %#v", obj)
	}
	if s, _ := obj["savedAt"].(string); s == "" {
		t.Errorf("add 响应应带非空 savedAt: %#v", obj)
	}

	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 1 || list[0].ID != wantID {
		t.Fatalf("标注未落盘: %v %#v", err, list)
	}
}

// 测：ID/Status/CreatedAt 都提供 → 三条兜底分支都不走，仅 UpdatedAt 取 now。
func TestHandleAnnotationAdd_keepsProvidedFields(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once() // 只有 UpdatedAt 调 now

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(`{"id":"a9","type":"comment","status":"resolved","created_at":"2020-02-02T03:04:05Z","range":{"start":0,"end":1,"text":""}}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	var got Annotation
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if got.ID != "a9" || got.Status != "resolved" {
		t.Fatalf("提供的字段不该被覆盖: %#v", got)
	}
	if !got.CreatedAt.Equal(time.Date(2020, 2, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("created_at 不该被改: %v", got.CreatedAt)
	}
	if !got.UpdatedAt.Equal(fixedNow()) {
		t.Fatalf("updated_at 应为打桩时间: %v", got.UpdatedAt)
	}
}

// 测：已有标注时追加——loadAnnotations 成功、append 后总数 +1。
func TestHandleAnnotationAdd_appendsToExisting(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Twice() // CreatedAt 一次、UpdatedAt 一次

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(`{"id":"a2","type":"comment","range":{"start":0,"end":1,"text":""}}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if len(list) != 2 || list[0].ID != "a1" || list[1].ID != "a2" {
		t.Fatalf("追加结果不对: %#v", list)
	}
}

// 测：保存失败（os.WriteFile 打桩）→ 500。
func TestHandleAnnotationAdd_saveError(t *testing.T) {
	docRoot(t, t.TempDir())
	seedManuscript(t, "ch01.md")

	m := gomocker.NewMocker(t)
	m.Stub(os.WriteFile).Returns(errors.New("write boom")).Once()

	rec := httptest.NewRecorder()
	handleAnnotationAdd(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/add?path=ch01.md",
		strings.NewReader(`{"id":"a1","type":"comment","range":{"start":0,"end":1,"text":""}}`)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "write boom" {
		t.Fatalf("error = %q, want write boom", msg)
	}
}

// ---------------- handleAnnotationUpdate ----------------

// 测：方法不是 POST → 405。
func TestHandleAnnotationUpdate_rejectsNonPOST(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodGet, "/api/annotations/update?path=ch01.md&id=a1", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d, want 405", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "POST only" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：缺 ?path= 与穿越 path → 400（统一 path 守卫）。
func TestHandleAnnotationUpdate_pathGuard(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?id=a1",
		strings.NewReader(`{"note":"x"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 path 状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "missing ?path=" {
		t.Fatalf("error = %q", msg)
	}

	rec2 := httptest.NewRecorder()
	handleAnnotationUpdate(rec2, httptest.NewRequest(http.MethodPost,
		"/api/annotations/update?path="+url.QueryEscape("../x.md")+"&id=a1", strings.NewReader(`{"note":"x"}`)))
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("穿越 path 状态码 = %d, want 400", rec2.Code)
	}
	if msg := decodeErrBody(t, rec2); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "../x.md")
}

// 测：请求体非法 JSON → 400。
func TestHandleAnnotationUpdate_invalidJSON(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
		strings.NewReader("]")))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
}

// 测：patch 提供非法 type / status → 400，且不写盘（文件原样）。
func TestHandleAnnotationUpdate_invalidPatchEnumsNoWrite(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1", Type: "comment", Status: "open"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	before := readRawAnnotations(t, "ch01.md")

	for _, body := range []string{
		`{"type":"nope"}`,
		`{"type":""}`,
		`{"status":"wip"}`,
		`{"status":""}`,
	} {
		rec := httptest.NewRecorder()
		handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
			strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s 状态码 = %d, want 400", body, rec.Code)
		}
		if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "invalid type: ") && !strings.HasPrefix(msg, "invalid status: ") {
			t.Fatalf("body %s error = %q", body, msg)
		}
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("非法枚举的 patch 不该写盘:\n%s", after)
	}
}

// 测：标注文件本来不存在 → 404 "annotation not found"，且**不得**凭空落盘。
func TestHandleAnnotationUpdate_missingFile404CreatesNothing(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=fresh.md&id=a1",
		strings.NewReader(`{"note":"x"}`)))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "annotation not found" {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "fresh.md")
}

// 测：存在性检查的 os.Stat 出非 NotExist 错误 → 500（打桩 stdlib）。
func TestHandleAnnotationUpdate_existsStatError500(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.Stat).Returns(nil, errors.New("stat boom")).Once()

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
		strings.NewReader(`{"note":"x"}`)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "stat boom" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：标注文件存在但读不动 → 500 unreadable，坏文件原样保留。
func TestHandleAnnotationUpdate_loadErrorNeverOverwrites(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "ch01.md", "{{{ 坏 JSON")
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
		strings.NewReader(`{"note":"x"}`)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "annotations file unreadable: ") {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("update 在标注文件读不动时不该覆写它:\n%s", after)
	}
}

// 测：id 不在列表里 → 404，落盘一字未改。
func TestHandleAnnotationUpdate_notFound(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1", Note: "旧"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=ghost",
		strings.NewReader(`{"note":"新"}`)))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "annotation not found" {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("未命中不该改动落盘文件:\n%s", after)
	}
}

// 测：命中且五个可改字段都给 → 每个 != nil 分支都走，created_at 不动、UpdatedAt 打桩刷新，
// 响应 {ok,annotation(改后整条),savedAt}，落盘生效。
func TestHandleAnnotationUpdate_patchAllFields(t *testing.T) {
	docRoot(t, t.TempDir())
	seed := Annotation{ID: "a1", Type: "comment", Author: "张三", Note: "旧", Status: "open",
		Range: Range{Start: 1, End: 2, Text: "旧"}, CreatedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := saveAnnotations("ch01.md", []Annotation{seed}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once()

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
		strings.NewReader(`{"type":"replace","author":"李四","note":"新批注","status":"resolved","range":{"start":7,"end":9,"text":"新选区"}}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	obj := decodeJSONBody(t, rec)
	if obj["ok"] != true {
		t.Fatalf("ok 不对: %#v", obj)
	}
	echo, _ := obj["annotation"].(map[string]any)
	if echo == nil {
		t.Fatalf("响应应带 annotation 对象: %#v", obj)
	}
	if echo["type"] != "replace" || echo["author"] != "李四" || echo["note"] != "新批注" || echo["status"] != "resolved" {
		t.Errorf("响应里的 annotation 回显不对: %#v", echo)
	}
	if echo["created_at"] != "2020-01-01T00:00:00Z" || echo["updated_at"] != fixedNow().Format(time.RFC3339) {
		t.Errorf("created_at 不该动、updated_at 应刷新: %#v", echo)
	}
	if s, _ := obj["savedAt"].(string); s == "" {
		t.Errorf("update 响应应带非空 savedAt: %#v", obj)
	}

	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 1 {
		t.Fatalf("读回失败: %v %#v", err, list)
	}
	got := list[0]
	if got.Type != "replace" || got.Author != "李四" || got.Note != "新批注" || got.Status != "resolved" {
		t.Fatalf("字段未更新: %#v", got)
	}
	if got.Range.Start != 7 || got.Range.End != 9 || got.Range.Text != "新选区" {
		t.Fatalf("range 未更新: %#v", got.Range)
	}
	if !got.CreatedAt.Equal(seed.CreatedAt) || !got.UpdatedAt.Equal(fixedNow()) {
		t.Fatalf("created/updated 不对: %v / %v", got.CreatedAt, got.UpdatedAt)
	}
}

// 测：range patch 不做形状校验（规格只要求校验 type/status）——形状坏的 range 也照改。
func TestHandleAnnotationUpdate_rangePatchNotShapeValidated(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1", Range: Range{Start: 0, End: 1}}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once()

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
		strings.NewReader(`{"range":{"start":-9,"end":-1,"text":"越界也无所谓"}}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 1 || list[0].Range.Start != -9 || list[0].Range.End != -1 {
		t.Fatalf("range 未按原样写入: %v %#v", err, list)
	}
}

// 测：命中但 patch 里所有字段都是 null → 各 != nil 分支都为假，原字段保留。
func TestHandleAnnotationUpdate_emptyPatchKeepsFields(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1", Note: "旧", Status: "open"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once()

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
		strings.NewReader(`{}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 1 {
		t.Fatalf("读回失败: %v %#v", err, list)
	}
	if list[0].Note != "旧" || list[0].Status != "open" {
		t.Fatalf("空 patch 不该改字段: %#v", list[0])
	}
	if !list[0].UpdatedAt.Equal(fixedNow()) {
		t.Fatalf("updated_at 仍应刷新: %v", list[0].UpdatedAt)
	}
}

// 测：重复 id 时只改第一条（与 delete「只删第一条」口径一致）。
func TestHandleAnnotationUpdate_onlyFirstOfDuplicates(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "dup", Note: "第一条"}, {ID: "dup", Note: "第二条"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once()

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=dup",
		strings.NewReader(`{"note":"只改第一条"}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 2 {
		t.Fatalf("读回失败: %v %#v", err, list)
	}
	if list[0].Note != "只改第一条" || list[1].Note != "第二条" {
		t.Fatalf("update 应只作用于第一条: %#v", list)
	}
}

// 测：保存失败（os.WriteFile 打桩）→ 500。
func TestHandleAnnotationUpdate_saveError(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(os.WriteFile).Returns(errors.New("write boom")).Once()

	rec := httptest.NewRecorder()
	handleAnnotationUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/update?path=ch01.md&id=a1",
		strings.NewReader(`{"note":"新"}`)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "write boom" {
		t.Fatalf("error = %q, want write boom", msg)
	}
}

// ---------------- handleAnnotationDelete ----------------

// 测：方法不是 POST → 405。
func TestHandleAnnotationDelete_rejectsNonPOST(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodGet, "/api/annotations/delete?path=ch01.md&id=a1", nil))

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d, want 405", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "POST only" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：缺 ?path= 与穿越 path → 400（统一 path 守卫）。
func TestHandleAnnotationDelete_pathGuard(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?id=a1", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 path 状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "missing ?path=" {
		t.Fatalf("error = %q", msg)
	}

	rec2 := httptest.NewRecorder()
	handleAnnotationDelete(rec2, httptest.NewRequest(http.MethodPost,
		"/api/annotations/delete?path="+url.QueryEscape("../x.md")+"&id=a1", nil))
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("穿越 path 状态码 = %d, want 400", rec2.Code)
	}
	if msg := decodeErrBody(t, rec2); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "../x.md")
}

// 测：标注文件本来不存在 → 404 "annotation not found"，且**不得**落一个空文件
// （旧契约对不存在的 path 会落盘空标注文件，本用例按新行为改写）。
func TestHandleAnnotationDelete_missingFile404CreatesNothing(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?path=fresh.md&id=x", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "annotation not found" {
		t.Fatalf("error = %q", msg)
	}
	annotationsFileAbsent(t, "fresh.md")
}

// 测：存在性检查的 os.Stat 出非 NotExist 错误 → 500（打桩 stdlib）。
func TestHandleAnnotationDelete_existsStatError500(t *testing.T) {
	docRoot(t, t.TempDir())

	m := gomocker.NewMocker(t)
	m.Stub(os.Stat).Returns(nil, errors.New("stat boom")).Once()

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?path=ch01.md&id=a1", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "stat boom" {
		t.Fatalf("error = %q", msg)
	}
}

// 测：标注文件存在但读不动 → 500 unreadable，坏文件原样保留。
func TestHandleAnnotationDelete_loadErrorNeverOverwrites(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "ch01.md", "坏坏坏")
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?path=ch01.md&id=a1", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "annotations file unreadable: ") {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("delete 在标注文件读不动时不该覆写它:\n%s", after)
	}
}

// 测：删除命中的 id——只删第一条，响应 {ok,removed:1,count,savedAt}，剩余项顺序不变。
func TestHandleAnnotationDelete_removesMatchedID(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1"}, {ID: "a2"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?path=ch01.md&id=a1", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	obj := decodeJSONBody(t, rec)
	if obj["ok"] != true || obj["removed"] != float64(1) || obj["count"] != float64(1) {
		t.Fatalf("响应内容不对: %#v", obj)
	}
	if s, _ := obj["savedAt"].(string); s == "" {
		t.Errorf("delete 响应应带非空 savedAt: %#v", obj)
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 1 || list[0].ID != "a2" {
		t.Fatalf("删除结果不对: %v %#v", err, list)
	}
}

// 测：同 id 多条时只删第一条（与 update 的「只改第一条」口径一致；
// 旧实现会把同 id 全部删掉，本用例锁新语义）。
func TestHandleAnnotationDelete_removesOnlyFirstOfDuplicates(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "dup", Note: "第一条"}, {ID: "dup", Note: "第二条"}, {ID: "keep"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?path=ch01.md&id=dup", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	obj := decodeJSONBody(t, rec)
	if obj["removed"] != float64(1) || obj["count"] != float64(2) {
		t.Fatalf("响应不对: %#v", obj)
	}
	list, err := loadAnnotations("ch01.md")
	if err != nil || len(list) != 2 || list[0].Note != "第二条" || list[1].ID != "keep" {
		t.Fatalf("应只删掉第一条 dup: %v %#v", err, list)
	}
}

// 测：id 不在列表里 → 404 "annotation not found"，落盘一字未改。
// （旧契约是 200 + count 不变；新契约按「delete 没删到东西也是 not found」改写。）
func TestHandleAnnotationDelete_missingIDNow404(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1"}, {ID: "a2"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}
	before := readRawAnnotations(t, "ch01.md")

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?path=ch01.md&id=ghost", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "annotation not found" {
		t.Fatalf("error = %q", msg)
	}
	if after := readRawAnnotations(t, "ch01.md"); after != before {
		t.Fatalf("未命中不该改动落盘文件:\n%s", after)
	}
}

// 测：保存失败（os.WriteFile 打桩）→ 500。
func TestHandleAnnotationDelete_saveError(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("ch01.md", []Annotation{{ID: "a1"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(os.WriteFile).Returns(errors.New("write boom")).Once()

	rec := httptest.NewRecorder()
	handleAnnotationDelete(rec, httptest.NewRequest(http.MethodPost, "/api/annotations/delete?path=ch01.md&id=a1", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	if msg := decodeErrBody(t, rec); msg != "write boom" {
		t.Fatalf("error = %q, want write boom", msg)
	}
}

// ---------------- handleExportJSON ----------------

// 测：方法守卫——非 GET → 405 "GET only"。
func TestHandleExportJSON_methodGuard(t *testing.T) {
	docRoot(t, t.TempDir())

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleExportJSON(rec, httptest.NewRequest(method, "/api/export/json?path=ch01.md", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 状态码 = %d, want 405", method, rec.Code)
		}
		if msg := decodeErrBody(t, rec); msg != "GET only" {
			t.Fatalf("%s error = %q", method, msg)
		}
	}
}

// 测：缺 path → 400；同一个非法 path 在 export/json 与 export/md 必须给同一个结论（400）。
func TestHandleExportJSON_pathGuardMatchesExportMD(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleExportJSON(rec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺 path 状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); msg != "missing ?path=" {
		t.Fatalf("error = %q", msg)
	}

	for _, bad := range []string{"../secret.md", "a/../../b/x.md"} {
		q := "?path=" + url.QueryEscape(bad)
		recJ := httptest.NewRecorder()
		handleExportJSON(recJ, httptest.NewRequest(http.MethodGet, "/api/export/json"+q, nil))
		recM := httptest.NewRecorder()
		handleExportMD(recM, httptest.NewRequest(http.MethodGet, "/api/export/md"+q, nil))
		if recJ.Code != http.StatusBadRequest || recM.Code != http.StatusBadRequest {
			t.Fatalf("path=%q 两侧结论应同为 400, got json=%d md=%d", bad, recJ.Code, recM.Code)
		}
		if decodeErrBody(t, recJ) != decodeErrBody(t, recM) {
			t.Fatalf("path=%q 两侧文案应一致: %q vs %q", bad, decodeErrBody(t, recJ), decodeErrBody(t, recM))
		}
	}
}

// 测：标注文件损坏 → loadAnnotations 失败 → 500，文案带统一前缀。
func TestHandleExportJSON_loadError(t *testing.T) {
	docRoot(t, t.TempDir())
	writeRawAnnotations(t, "bad.md", "{{{ 坏文件")

	rec := httptest.NewRecorder()
	handleExportJSON(rec, httptest.NewRequest(http.MethodGet, "/api/export/json?path=bad.md", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.HasPrefix(msg, "annotations file unreadable: ") {
		t.Fatalf("error = %q", msg)
	}
}

// 测：成功分支——附件头 + 文件名去扩展名 + annotationsFile 结构完整。
func TestHandleExportJSON_successDownloadsAttachment(t *testing.T) {
	docRoot(t, t.TempDir())
	if err := saveAnnotations("sub/ch01.md", []Annotation{{ID: "e1", Type: "comment", Status: "open"}}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	rec := httptest.NewRecorder()
	handleExportJSON(rec, httptest.NewRequest(http.MethodGet, "/api/export/json?path=sub/ch01.md", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != wantDisposition("ch01.annotations.json") {
		t.Fatalf("Content-Disposition = %q", got)
	}
	var af annotationsFile
	if err := json.Unmarshal(rec.Body.Bytes(), &af); err != nil {
		t.Fatalf("导出内容不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if af.File != "sub/ch01.md" || len(af.Annotations) != 1 || af.Annotations[0].ID != "e1" {
		t.Fatalf("导出内容不对: %#v", af)
	}
}

// ---------------- handleExportMD ----------------

// 测：路径越出 root → resolve 失败 → 400。
func TestHandleExportMD_resolveError(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleExportMD(rec, httptest.NewRequest(http.MethodGet, "/api/export/md?path=../secret.md", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d, want 400", rec.Code)
	}
	if msg := decodeErrBody(t, rec); !strings.Contains(msg, "path escapes root") {
		t.Fatalf("error = %q, 应包含 path escapes root", msg)
	}
}

// 测：稿件不存在 → os.ReadFile 失败 → 404。
func TestHandleExportMD_manuscriptNotFound(t *testing.T) {
	docRoot(t, t.TempDir())

	rec := httptest.NewRecorder()
	handleExportMD(rec, httptest.NewRequest(http.MethodGet, "/api/export/md?path=ghost.md", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d, want 404", rec.Code)
	}
}

// 测：批次 3 给 export/md 补上的方法守卫 —— 非 GET 一律 405 "GET only"（与 export/json 对齐），
// 且响应就是那个 JSON 错误：下载头没设、导出内容一个字节都没写。
func TestHandleExportMD_methodGuard(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "ch01.md"), "# 标题\n正文一段\n")

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleExportMD(rec, httptest.NewRequest(method, "/api/export/md?path=ch01.md", nil))

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 状态码 = %d, want 405", method, rec.Code)
		}
		if msg := decodeErrBody(t, rec); msg != "GET only" {
			t.Fatalf("%s error = %q, want GET only", method, msg)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%s Content-Type = %q, want application/json…（方法守卫在最前）", method, ct)
		}
		if cd := rec.Header().Get("Content-Disposition"); cd != "" {
			t.Fatalf("%s 不该设下载头: %q", method, cd)
		}
		if body := rec.Body.String(); strings.Contains(body, "just-edit export") || strings.Contains(body, "正文一段") {
			t.Fatalf("%s 405 之后不该写任何导出内容: %s", method, body)
		}
	}
}

// 测：标注文件读不动 → 500 + 统一前缀（批次 3 之前这里刻意按「没有标注」导出 200，已废除）；
// 关键是「先确认读得动，再开始写」：状态行之外不写任何导出内容，也不设下载头。
func TestHandleExportMD_loadErrorIs500AndWritesNothing(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "ch01.md"), "# 标题\n正文一段\n")
	writeRawAnnotations(t, "ch01.md", "{{{ 坏文件")

	rec := httptest.NewRecorder()
	handleExportMD(rec, httptest.NewRequest(http.MethodGet, "/api/export/md?path=ch01.md", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d, want 500 (body: %s)", rec.Code, rec.Body.String())
	}
	msg := decodeErrBody(t, rec)
	if !strings.HasPrefix(msg, errAnnUnreadable) {
		t.Fatalf("error = %q, want 前缀 %q", msg, errAnnUnreadable)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json…（导出头不该先设）", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != "" {
		t.Fatalf("读不动时不该设下载头: %q", cd)
	}
	body := rec.Body.String()
	for _, banned := range []string{"just-edit export", "Review Annotations", "正文一段"} {
		if strings.Contains(body, banned) {
			t.Fatalf("读不动时不该写出 %q: %s", banned, body)
		}
	}
}

// 测：读不动时的 500 文案与 /api/annotations、/api/export/json 完全同前缀（三接口一致）。
func TestHandleExportMD_loadErrorMatchesOtherAnnotationEndpoints(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "ch01.md"), "正文一段\n")
	writeRawAnnotations(t, "ch01.md", "这不是 JSON")

	recMD := httptest.NewRecorder()
	handleExportMD(recMD, httptest.NewRequest(http.MethodGet, "/api/export/md?path=ch01.md", nil))
	recJ := httptest.NewRecorder()
	handleExportJSON(recJ, httptest.NewRequest(http.MethodGet, "/api/export/json?path=ch01.md", nil))
	recA := httptest.NewRecorder()
	handleAnnotations(recA, httptest.NewRequest(http.MethodGet, "/api/annotations?path=ch01.md", nil))

	for _, rec := range []*httptest.ResponseRecorder{recMD, recJ, recA} {
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("状态码 = %d, want 500 (%s)", rec.Code, rec.Body.String())
		}
	}
	if decodeErrBody(t, recMD) != decodeErrBody(t, recJ) || decodeErrBody(t, recMD) != decodeErrBody(t, recA) {
		t.Fatalf("三接口的 500 文案应一致: md=%q json=%q ann=%q",
			decodeErrBody(t, recMD), decodeErrBody(t, recJ), decodeErrBody(t, recA))
	}
}

// 测：成功分支——导出头注释 + 原文 + 标注汇总；
// 覆盖 status==resolved / open、Range.Text 有/无、Note 有/无 等循环内分支。
func TestHandleExportMD_successRendersAnnotations(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)
	mustWrite(t, filepath.Join(root, "ch01.md"), "# 标题\n第一段")
	if err := saveAnnotations("ch01.md", []Annotation{
		{ID: "a1", Type: "replace", Author: "张三", Note: "改成这样", Status: "resolved",
			Range: Range{Start: 0, End: 5, Text: "旧文本\n换行"}},
		{ID: "a2", Type: "weird", Author: "李四"},
	}); err != nil {
		t.Fatalf("预置失败: %v", err)
	}

	m := gomocker.NewMocker(t)
	m.Stub(now).Returns(fixedNow()).Once()

	rec := httptest.NewRecorder()
	handleExportMD(rec, httptest.NewRequest(http.MethodGet, "/api/export/md?path=ch01.md", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "text/markdown; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != wantDisposition("ch01.reviewed.md") {
		t.Fatalf("Content-Disposition = %q", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<!-- just-edit export | file: ch01.md | time: " + fixedNow().Format(time.RFC3339) + " -->",
		"# 标题\n第一段",
		"## Review Annotations (2)",
		"### [1] replace - 张三 (resolved)",
		"> quoted: 旧文本 换行", // 换行被压成空格
		"note: 改成这样",
		"### [2] weird - 李四 (open)",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("导出缺少 %q\n--- body ---\n%s", want, body)
		}
	}
	// 第二条没有 quoted / note，两条合计各只出现一次。
	if n := strings.Count(body, "> quoted:"); n != 1 {
		t.Fatalf("quoted 行应只出现 1 次, got %d:\n%s", n, body)
	}
	if n := strings.Count(body, "\nnote: "); n != 1 {
		t.Fatalf("note 行应只出现 1 次, got %d:\n%s", n, body)
	}
}

// ---------------- annTypeLabel ----------------

// 测：五种已知类型 + 未识别类型原样返回（default）。
func TestAnnTypeLabel_coversAllCases(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"highlight", "highlight"},
		{"insert", "insert-suggest"},
		{"delete", "delete-mark"},
		{"replace", "replace"},
		{"comment", "comment"},
		{"whatever", "whatever"},
		{"", ""},
	}
	for _, c := range cases {
		if got := annTypeLabel(c.in); got != c.want {
			t.Fatalf("annTypeLabel(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
