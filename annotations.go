// 审阅标注：.just-edit/ 下的持久化读写、增删改查接口、导出 JSON / Markdown。
//
// 数据安全与校验契约（「全修」第一批改动，语义以本注释为准）：
//   - 所有标注接口统一走 path 守卫：缺 path → 400 "missing ?path="，
//     穿越 / 非法 path 由 resolve 拦下 → 400（与 export/md 对同一个非法 path 给同一结论）；
//   - 标注文件读不动（坏 JSON / 权限等）一律 500 "annotations file unreadable: <err>"，
//     写操作（含整表覆盖 POST）绝不继续 saveAnnotations 覆写，防止「读不动被当成没有」再写回丢数据；
//   - update / delete 不凭空创建标注文件：文件不存在 → 404 "annotation not found" 且不落盘；
//     delete 只删第一条同 id（与 update「只改第一条」口径一致）；
//   - add 校验 type / status 枚举与 range 形状（只做形状：start/end 是前端 JS 的 UTF-16 码元下标，
//     与 Go 字节下标不等价，绝不按字节比对稿件正文），稿件本体必须存在（404），
//     显式给出的 id 查重（409），留空则生成 ann_<unixnano>；
//   - 整表覆盖（POST /api/annotations）必须显式携带 annotations 字段（缺失 / null → 400），
//     响应附 savedAt（标注文件 mtime 的 RFC3339Nano UTC，不存在则空串；自己写的时候会把 mtime
//     显式推到「比上一次更靠后」，Windows 上连续写入的 mtime 有概率一模一样，见 stampAfterWrite），
//     请求体可选 ifSavedAt 做乐观并发：与当前 savedAt 不一致 → 409，不带则行为不变；
//     「批次 1b」：整表覆盖对**每一条**按 add 同口径校验（type/status 枚举、range 形状、
//     空 id 生成、同一批 id 查重），任一条非法 → 400 且不写盘，文案带条目下标 annotations[i]；
//     校验通过后按规范化后的列表落盘（补好的 status / id 会写进去）——
//     这条才是前端 app.js 真正走的写路径（persistAnnotations 只调它）；
//   - export/json 与 export/md（「全修」批次 3 补齐）都只允许 GET，其它方法 → 405 "GET only"；
//     两者对「标注文件读不动」也是同一结论：500 + errAnnUnreadable，且 md 侧不写任何导出内容。

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// errAnnUnreadable 是标注文件读不动时所有接口统一的错误文案前缀。
const errAnnUnreadable = "annotations file unreadable: "

// validAnnTypes / validAnnStatuses 是标注 type / status 的白名单。
var (
	validAnnTypes    = []string{"comment", "highlight", "insert", "delete", "replace"}
	validAnnStatuses = []string{"open", "resolved"}
)

func validAnnType(t string) bool   { return containsStr(validAnnTypes, t) }
func validAnnStatus(s string) bool { return containsStr(validAnnStatuses, s) }

// annotationFilePath 计算标注文件的落盘路径（转义规则与 annPathFor 一致），
// 但**不创建** .just-edit 目录——存在性检查 / savedAt 这类只读路径不能有副作用。
func annotationFilePath(fileRel string) string {
	dir := filepath.Join(rootDir, ".just-edit")
	base := strings.ReplaceAll(filepath.ToSlash(fileRel), "/", "__")
	return filepath.Join(dir, base+".annotations.json")
}

// annPathFor 返回标注文件路径并确保 .just-edit 目录存在（写路径用它）。
func annPathFor(fileRel string) (string, error) {
	p := annotationFilePath(fileRel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return p, nil
}

// annotationFileExists 判断 fileRel 的标注文件是否已经存在（update / delete 用它实现
// 「文件不存在 → 404 不落盘，不凭空创建」）。只有 stat 本身出非 NotExist 的错误才返回 error。
func annotationFileExists(fileRel string) (bool, error) {
	_, err := os.Stat(annotationFilePath(fileRel))
	switch {
	case err == nil:
		return true, nil
	case os.IsNotExist(err):
		return false, nil
	default:
		return false, err
	}
}

// annotationSavedAt 返回标注文件 mtime 的 RFC3339Nano（UTC），文件不存在 / stat 失败返回空串。
// 它是并发水位：GET 与写操作都回传，写请求体可带 ifSavedAt，服务端对不上就 409。
// 用 Nano 而不是秒级 RFC3339：同一秒内的两次写入水位必须不同，否则并发检测会漏。
func annotationSavedAt(fileRel string) string {
	info, err := os.Stat(annotationFilePath(fileRel))
	if err != nil {
		return ""
	}
	return info.ModTime().UTC().Format(time.RFC3339Nano)
}

// annotationPathGuard 是所有标注接口统一的 path 守卫：缺 path → 400 "missing ?path="，
// resolve（穿越 / 非法）失败 → 400（文案与 export/md 一致）。
// ok=false 时错误响应已经写好，调用方必须直接 return。
func annotationPathGuard(w http.ResponseWriter, r *http.Request) (rel, abs string, ok bool) {
	rel = r.URL.Query().Get("path")
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "missing ?path=")
		return "", "", false
	}
	abs, err := resolve(rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return "", "", false
	}
	return rel, abs, true
}

// annotationWithSavedAt 把标注本体与 savedAt 水位摊平成同一个 JSON 对象：
// 保持「add 的响应就是那条标注本身」的旧形状，只是新增 savedAt 键。
type annotationWithSavedAt struct {
	Annotation
	SavedAt string `json:"savedAt"`
}

func loadAnnotations(fileRel string) ([]Annotation, error) {
	p, err := annPathFor(fileRel)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return []Annotation{}, nil
		}
		return nil, err
	}
	// 容忍 BOM：标注文件常被 Windows 编辑器手工改过，开头带 EF BB BF 会让 json 解析失败。
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var af annotationsFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, err
	}
	if af.Annotations == nil {
		af.Annotations = []Annotation{}
	}
	return af.Annotations, nil
}

func saveAnnotations(fileRel string, list []Annotation) error {
	p, err := annPathFor(fileRel)
	if err != nil {
		return err
	}
	if list == nil {
		list = []Annotation{}
	}
	data, _ := json.MarshalIndent(annotationsFile{File: fileRel, Annotations: list}, "", "  ")
	prev := annotationSavedAt(fileRel) // 写之前的水位：落盘后要确保它严格前进
	if err := os.WriteFile(p, data, 0o644); err != nil {
		logErrorf("[api] 标注写盘失败（%s）：%v", fileRel, err)
		return err
	}
	logDebugf("[api] 标注已写盘：%s（%d 条，%d B）", fileRel, len(list), len(data))
	if err := stampAfterWrite(p, prev); err != nil {
		// 数据已经写下去了，不能因为水位推不动就报保存失败；但要说一声：
		// 水位没能前进，意味着「别处改过」这类并发在这台机器上可能检测不到。
		logWarnf("[api] 标注水位 mtime 推进失败（%s）：%v —— 并发检测可能变迟钝", fileRel, err)
	}
	return nil
}

// stampAfterWrite 把标注文件的 mtime 显式钉到 max(now, 上一次水位 + 1ms)。
//
// 为什么要自己动手：savedAt 水位就是标注文件的 mtime，而 Windows/NTFS 上「写完顺手更新的时间戳」
// 是惰性落盘的 —— 本机实测连续 3000 次 WriteFile + Stat，有 1303 次读到的 mtime 与上一次**一模一样**
// （Linux 上 0 次）。水位不前进，「别处改过」的乐观并发就检测不出来，
// 这个坑在 GitHub 的 Windows runner 上以用例红一次的形式出现过。
// 显式 Chtimes 之后 Stat 立刻能读到（两个平台都验过），所以写的人负责把水位推出去，读的人只管比大小。
func stampAfterWrite(p string, prev string) error {
	t := now()
	if prev != "" {
		if pt, err := time.Parse(time.RFC3339Nano, prev); err == nil {
			if cand := pt.Add(time.Millisecond); cand.After(t) {
				t = cand
			}
		}
	}
	return os.Chtimes(p, t, t)
}

// normalizeAnnotationList 按 add 的同一口径校验并**就地**规范化整表覆盖提交的列表：
//   - type ∈ validAnnTypes，否则 annotations[i]: invalid type: <v>；
//   - status 空 → 补 open；给了但不在 validAnnStatuses → annotations[i]: invalid status: <v>；
//   - range 形状：start >= 0 且 end > start，否则 annotations[i]: invalid range
//     （同样不按字节比对稿件正文：偏移是前端 JS 的 UTF-16 码元下标）；
//   - id 空 → 生成 ann_<unixnano>（与 add 一致，走本包 now()）；同一批里重复 →
//     annotations[i]: duplicate id: <v>。
//
// 任一条不合格即返回错误，调用方 400 且不写盘；通过时 list 里已补好 status / id，落盘的就是这一份。
func normalizeAnnotationList(list []Annotation) error {
	seen := make(map[string]bool, len(list))
	for i := range list {
		a := &list[i]
		if !validAnnType(a.Type) {
			return fmt.Errorf("annotations[%d]: invalid type: %s", i, a.Type)
		}
		if a.Status == "" {
			a.Status = "open"
		} else if !validAnnStatus(a.Status) {
			return fmt.Errorf("annotations[%d]: invalid status: %s", i, a.Status)
		}
		if a.Range.Start < 0 || a.Range.End <= a.Range.Start {
			return fmt.Errorf("annotations[%d]: invalid range", i)
		}
		if a.ID == "" {
			a.ID = fmt.Sprintf("ann_%d", now().UnixNano())
		}
		if seen[a.ID] {
			return fmt.Errorf("annotations[%d]: duplicate id: %s", i, a.ID)
		}
		seen[a.ID] = true
	}
	return nil
}

// GET /api/annotations?path=   读取全部标注（响应带 savedAt 水位）
// POST /api/annotations?path=  整体覆盖；必须显式带 annotations，可选 ifSavedAt 乐观并发，
// 顺序：path 守卫 → body 解析 → 必须有 annotations → ifSavedAt 水位 → 现有文件可读 → 逐条校验/规范化 → 落盘。
func handleAnnotations(w http.ResponseWriter, r *http.Request) {
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := loadAnnotations(rel)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"file":        rel,
			"annotations": list,
			"savedAt":     annotationSavedAt(rel),
		})
	case http.MethodPost:
		var body struct {
			Annotations *[]Annotation `json:"annotations"`
			IfSavedAt   *string       `json:"ifSavedAt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		// 必须显式带 annotations：字段缺失 / null 都是 400，绝不允许「静默清表」。
		if body.Annotations == nil {
			writeErr(w, http.StatusBadRequest, "missing annotations field")
			return
		}
		current := annotationSavedAt(rel)
		if body.IfSavedAt != nil && *body.IfSavedAt != current {
			writeErr(w, http.StatusConflict, "annotations changed concurrently, reload first")
			return
		}
		// 先读一遍：读不动就 500，绝不覆写（旧的「list, _ :=」写法会把坏文件整个替换掉，丢数据）。
		if _, err := loadAnnotations(rel); err != nil {
			writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
			return
		}
		// 逐条校验 + 规范化（前端整表覆盖走的就是这条路，add 上的保护够不到这里）。
		// 任一条非法 → 400 且不写盘；通过时按补好 status / id 的列表落盘。
		if err := normalizeAnnotationList(*body.Annotations); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := saveAnnotations(rel, *body.Annotations); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"count":   len(*body.Annotations),
			"savedAt": annotationSavedAt(rel),
		})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET/POST only")
	}
}

// POST /api/annotations/add?path=  新增单条
// 顺序：方法守卫 → path 守卫 → body 解析 → 字段校验 → 稿件存在性 → load → id 查重 → 落盘。
func handleAnnotationAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel, abs, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	var a Annotation
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !validAnnType(a.Type) {
		writeErr(w, http.StatusBadRequest, "invalid type: "+a.Type)
		return
	}
	if a.Status == "" {
		a.Status = "open"
	} else if !validAnnStatus(a.Status) {
		writeErr(w, http.StatusBadRequest, "invalid status: "+a.Status)
		return
	}
	// range 只做形状校验（start >= 0 且 end > start）：偏移是前端 JS 的 UTF-16 码元下标，
	// Go 里按字节比对稿件正文对 CJK 必然错位，所以不比对文本内容。
	if a.Range.Start < 0 || a.Range.End <= a.Range.Start {
		writeErr(w, http.StatusBadRequest, "invalid range")
		return
	}
	if _, err := os.Stat(abs); err != nil {
		writeErr(w, http.StatusNotFound, "manuscript not found")
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	if a.ID == "" {
		a.ID = fmt.Sprintf("ann_%d", now().UnixNano())
	} else {
		for i := range list {
			if list[i].ID == a.ID {
				writeErr(w, http.StatusConflict, "duplicate id")
				return
			}
		}
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now()
	}
	a.UpdatedAt = now()
	list = append(list, a)
	if err := saveAnnotations(rel, list); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, annotationWithSavedAt{Annotation: a, SavedAt: annotationSavedAt(rel)})
}

// POST /api/annotations/update?path=&id=  更新单条（只改第一条命中；可 patch type/author/note/status/range）
func handleAnnotationUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	var patch struct {
		Type   *string `json:"type"`
		Author *string `json:"author"`
		Note   *string `json:"note"`
		Status *string `json:"status"`
		Range  *Range  `json:"range"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 提供的 type / status 按与 add 相同的枚举校验，非法 → 400 且不写盘。
	if patch.Type != nil && !validAnnType(*patch.Type) {
		writeErr(w, http.StatusBadRequest, "invalid type: "+*patch.Type)
		return
	}
	if patch.Status != nil && !validAnnStatus(*patch.Status) {
		writeErr(w, http.StatusBadRequest, "invalid status: "+*patch.Status)
		return
	}
	exists, err := annotationFileExists(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !exists {
		// 不凭空创建：该稿件从来没有标注文件 → 404，且不落盘。
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	idx := -1
	for i := range list {
		if list[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	if patch.Type != nil {
		list[idx].Type = *patch.Type
	}
	if patch.Author != nil {
		list[idx].Author = *patch.Author
	}
	if patch.Note != nil {
		list[idx].Note = *patch.Note
	}
	if patch.Status != nil {
		list[idx].Status = *patch.Status
	}
	if patch.Range != nil {
		list[idx].Range = *patch.Range
	}
	// created_at 不动，updated_at 刷新。
	list[idx].UpdatedAt = now()
	if err := saveAnnotations(rel, list); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"annotation": list[idx],
		"savedAt":    annotationSavedAt(rel),
	})
}

// POST /api/annotations/delete?path=&id=  删除单条（只删第一条同 id，与 update 口径一致）
func handleAnnotationDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	id := r.URL.Query().Get("id")
	exists, err := annotationFileExists(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !exists {
		// 旧实现对不存在的 path 会落一个空标注文件；新契约不凭空创建 → 404。
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	idx := -1
	for i := range list {
		if list[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	out := append(list[:idx], list[idx+1:]...)
	if err := saveAnnotations(rel, out); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"removed": 1,
		"count":   len(out),
		"savedAt": annotationSavedAt(rel),
	})
}

// GET /api/export/json?path=  一键导出标注为 JSON（只允许 GET；path 守卫与 export/md 同结论）
func handleExportJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rel, _, ok := annotationPathGuard(w, r)
	if !ok {
		return
	}
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}
	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", contentDisposition(name+".annotations.json"))
	_ = json.NewEncoder(w).Encode(annotationsFile{File: rel, Annotations: list})
}

// GET /api/export/md?path=  一键导出标注为 Markdown
// 「全修」批次 3 收掉批次 1 故意留的口子：读标注失败不再降级成「没有标注」的 200，
// 而是与其它标注接口同口径 —— 500 "annotations file unreadable: <err>"，
// 并且此时**一个字节的导出内容都不写**（先确认读得动，再设下载头、再流式输出）。
// 方法守卫与 export/json 对齐：只允许 GET，其它 → 405 "GET only"。
func handleExportMD(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rel := r.URL.Query().Get("path")
	mdAbs, err := resolve(rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	src, err := os.ReadFile(mdAbs)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	// 读标注必须在写任何导出内容之前：读不动就 500，响应体就是那个 JSON 错误。
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errAnnUnreadable+err.Error())
		return
	}

	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", contentDisposition(name+".reviewed.md"))

	body := string(src)
	fmt.Fprintf(w, "<!-- just-edit export | file: %s | time: %s -->\n\n", rel, now().Format(time.RFC3339))
	fmt.Fprint(w, body)

	fmt.Fprintf(w, "\n\n---\n\n## Review Annotations (%d)\n\n", len(list))
	for i, a := range list {
		status := "open"
		if a.Status == "resolved" {
			status = "resolved"
		}
		fmt.Fprintf(w, "### [%d] %s - %s (%s)\n\n", i+1, annTypeLabel(a.Type), a.Author, status)
		if a.Range.Text != "" {
			fmt.Fprintf(w, "> quoted: %s\n\n", strings.ReplaceAll(a.Range.Text, "\n", " "))
		}
		if a.Note != "" {
			fmt.Fprintf(w, "note: %s\n\n", a.Note)
		}
	}
}

func annTypeLabel(t string) string {
	switch t {
	case "highlight":
		return "highlight"
	case "insert":
		return "insert-suggest"
	case "delete":
		return "delete-mark"
	case "replace":
		return "replace"
	case "comment":
		return "comment"
	}
	return t
}
