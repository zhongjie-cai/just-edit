// 审阅标注：.just-edit/ 下的持久化读写、增删改查接口、导出 JSON / Markdown。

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

func annPathFor(fileRel string) (string, error) {
	dir := filepath.Join(rootDir, ".just-edit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	base := strings.ReplaceAll(filepath.ToSlash(fileRel), "/", "__")
	return filepath.Join(dir, base+".annotations.json"), nil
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
	return os.WriteFile(p, data, 0o644)
}

// GET /api/annotations?path=  读取全部标注
// POST /api/annotations?path=  用请求体数组整体覆盖
func handleAnnotations(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "missing ?path=")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := loadAnnotations(rel)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"file": rel, "annotations": list})
	case http.MethodPost:
		var body struct {
			Annotations []Annotation `json:"annotations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		if err := saveAnnotations(rel, body.Annotations); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(body.Annotations)})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET/POST only")
	}
}

// POST /api/annotations/add?path=  新增单条
func handleAnnotationAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel := r.URL.Query().Get("path")
	var a Annotation
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if a.ID == "" {
		a.ID = fmt.Sprintf("ann_%d", now().UnixNano())
	}
	if a.Status == "" {
		a.Status = "open"
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now()
	}
	a.UpdatedAt = now()
	list, _ := loadAnnotations(rel)
	list = append(list, a)
	if err := saveAnnotations(rel, list); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// POST /api/annotations/update?path=&id=  更新状态/内容
func handleAnnotationUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel := r.URL.Query().Get("path")
	id := r.URL.Query().Get("id")
	var patch struct {
		Note   *string `json:"note"`
		Status *string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	list, _ := loadAnnotations(rel)
	found := false
	for i := range list {
		if list[i].ID == id {
			if patch.Note != nil {
				list[i].Note = *patch.Note
			}
			if patch.Status != nil {
				list[i].Status = *patch.Status
			}
			list[i].UpdatedAt = now()
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "annotation not found")
		return
	}
	if err := saveAnnotations(rel, list); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// POST /api/annotations/delete?path=&id=  删除单条
func handleAnnotationDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel := r.URL.Query().Get("path")
	id := r.URL.Query().Get("id")
	list, _ := loadAnnotations(rel)
	out := make([]Annotation, 0, len(list))
	for _, a := range list {
		if a.ID != id {
			out = append(out, a)
		}
	}
	if err := saveAnnotations(rel, out); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(out)})
}

// GET /api/export/json?path=  一键导出标注为 JSON
func handleExportJSON(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	list, err := loadAnnotations(rel)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".annotations.json"))
	_ = json.NewEncoder(w).Encode(annotationsFile{File: rel, Annotations: list})
}

// GET /api/export/md?path=  一键导出标注为 Markdown
func handleExportMD(w http.ResponseWriter, r *http.Request) {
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
	list, _ := loadAnnotations(rel)

	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".reviewed.md"))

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
