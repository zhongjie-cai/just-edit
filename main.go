// just-edit: 面向长篇书稿的 Web 在线编辑与审阅工具。
// 单二进制 HTTP 服务：托管静态前端 + 提供文件读写与审阅标注 REST 接口。
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------------- 数据模型 ----------------

// Range 描述一段被选中文本。
// start/end 是相对"渲染后纯文本镜像"的字符偏移（绝对位置，跨段落有效）。
// text 保存选中时的原文，用于稿件被改写后做二次对齐兜底。
type Range struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Text  string `json:"text"`
}

// Annotation 是一条审阅标注，对标 Word 的批注/修订语义。
type Annotation struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`   // highlight | insert | delete | comment | replace
	Author    string    `json:"author"` // 审阅人
	Note      string    `json:"note"`   // 批注内容 / 替换后文本
	Range     Range     `json:"range"`
	Status    string    `json:"status"` // open | resolved
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type fileMeta struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time"`
}

type annotationsFile struct {
	File        string       `json:"file"`
	Annotations []Annotation `json:"annotations"`
}

// ---------------- 全局配置 ----------------

var (
	rootDir   string
	version   = "1.0.0"
	isGitRepo bool
)

// ---------------- 工具函数 ----------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// resolve 把用户传入的相对路径安全地映射到 rootDir 之内，杜绝路径穿越。
func resolve(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if rel == "" {
		return "", fmt.Errorf("empty path")
	}
	if strings.HasPrefix(rel, "/") {
		rel = rel[1:]
	}
	abs := filepath.Clean(filepath.Join(rootDir, rel))
	rp, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	if abs != rp && !strings.HasPrefix(abs, rp+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root")
	}
	return abs, nil
}

func now() time.Time { return time.Now().UTC() }

// ---------------- HTTP 处理器 ----------------

func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": version})
}

// GET /api/files -> 列出可加载的稿件
func handleListFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	var out []fileMeta
	err := filepath.Walk(rootDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		name := strings.ToLower(info.Name())
		if !strings.HasSuffix(name, ".md") && !strings.HasSuffix(name, ".markdown") && !strings.HasSuffix(name, ".txt") {
			return nil
		}
		rel, _ := filepath.Rel(rootDir, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(filepath.Base(rel), ".") {
			return nil
		}
		out = append(out, fileMeta{
			Name:    filepath.Base(p),
			Path:    rel,
			Size:    info.Size(),
			ModTime: info.ModTime().UTC().Format(time.RFC3339),
		})
		return nil
	})
	if out == nil {
		out = []fileMeta{}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"files": out, "warning": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

// GET  /api/file?path=  读取稿件原文
// POST /api/file?path=  保存稿件原文（请求体为原始 markdown 文本）
func handleFile(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "missing ?path=")
		return
	}
	abs, err := resolve(rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch r.Method {
	case http.MethodGet:
		data, err := os.ReadFile(abs)
		if err != nil {
			writeErr(w, http.StatusNotFound, "file not found: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write(data)
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "read body failed")
			return
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		tmp := abs + ".tmp"
		if err := os.WriteFile(tmp, body, 0o644); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := os.Rename(tmp, abs); err != nil { // 原子替换，避免半截写入
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		info, _ := os.Stat(abs)
		var sz int64
		if info != nil {
			sz = info.Size()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": rel, "saved_bytes": sz})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET/POST only")
	}
}

// 标注持久化文件路径：与稿件同名，放在 .just-edit/ 下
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


// ---------------- 上传（MD/JSON 到指定目录，支持覆盖 / 重命名） ----------------

// POST /api/upload  multipart/form-data
//   file      文件本体
//   dir       目标子目录（相对稿件根，可空）
//   rename    另存文件名（留空=用原始文件名）
//   overwrite "true" 时覆盖同名文件，否则返回 409
func handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "解析上传失败: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少表单字段 file: "+err.Error())
		return
	}
	defer file.Close()

	dir := strings.TrimSpace(r.FormValue("dir"))
	rename := strings.TrimSpace(r.FormValue("rename"))
	overwrite := r.FormValue("overwrite") == "true"

	name := rename
	if name == "" {
		name = header.Filename
	}
	name = filepath.Base(name) // 剥离任何目录成分，防路径穿越
	if name == "" || name == "." || name == "/" {
		writeErr(w, http.StatusBadRequest, "非法文件名")
		return
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".markdown", ".txt", ".json":
	default:
		writeErr(w, http.StatusBadRequest, "仅支持 .md/.markdown/.txt/.json 文件")
		return
	}

	targetRel := filepath.ToSlash(filepath.Join(dir, name))
	abs, err := resolve(targetRel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := os.Stat(abs); err == nil && !overwrite {
		writeErr(w, http.StatusConflict, "文件已存在: "+targetRel+"（可勾选覆盖或改用其它文件名）")
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	dst, err := os.Create(abs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer dst.Close()
	n, err := io.Copy(dst, file)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": targetRel, "size": n})
}

// ---------------- Git（在稿件根目录内调用系统 git） ----------------

func runGit(args ...string) (string, string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = rootDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func safeBranchName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 200 {
		return false
	}
	if strings.HasPrefix(s, "-") || strings.Contains(s, "..") || strings.Contains(s, " ") {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		if r >= 0x4e00 && r <= 0x9fff {
			continue
		}
		switch r {
		case '_', '-', '/', '.':
			continue
		}
		return false
	}
	return true
}

// GET /api/git/status
func handleGitStatus(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeJSON(w, http.StatusOK, map[string]any{"isRepo": false})
		return
	}
	branch, _, _ := runGit("rev-parse", "--abbrev-ref", "HEAD")
	statusOut, _, _ := runGit("status", "--porcelain")
	type change struct {
		Status string `json:"status"`
		File   string `json:"file"`
	}
	changes := []change{}
	for _, line := range strings.Split(strings.TrimSpace(statusOut), "\n") {
		if len(line) < 4 {
			continue
		}
		changes = append(changes, change{
			Status: strings.TrimSpace(line[:2]),
			File:   strings.TrimSpace(line[3:]),
		})
	}
	recent, _, _ := runGit("log", "-5", "--pretty=format:%h %s (%an, %ar)")
	writeJSON(w, http.StatusOK, map[string]any{
		"isRepo":  true,
		"branch":  strings.TrimSpace(branch),
		"changes": changes,
		"recent":  recent,
	})
}

// GET /api/git/branches
func handleGitBranches(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	out, _, err := runGit("branch", "--format=%(refname:short)")
	if err != nil {
		out, _, _ = runGit("branch")
	}
	var list []string
	for _, b := range strings.Split(out, "\n") {
		b = strings.TrimSpace(b)
		b = strings.TrimPrefix(b, "* ")
		b = strings.TrimPrefix(b, "+ ")
		b = strings.TrimSpace(b)
		if b != "" {
			list = append(list, b)
		}
	}
	if list == nil {
		list = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"branches": list})
}

// POST /api/git/branch  {name, from, checkout}
func handleGitNewBranch(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Name     string `json:"name"`
		From     string `json:"from"`
		Checkout bool   `json:"checkout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !safeBranchName(req.Name) {
		writeErr(w, http.StatusBadRequest, "分支名不合法（允许 中英文/数字/_-/. ，不能含空格或 ..）")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.From != "" {
		if !safeBranchName(req.From) {
			writeErr(w, http.StatusBadRequest, "基点分支名不合法")
			return
		}
		req.From = strings.TrimSpace(req.From)
	}
	args := []string{"branch", req.Name}
	if req.From != "" {
		args = append(args, req.From)
	}
	if _, eerr, err := runGit(args...); err != nil {
		writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
		return
	}
	if req.Checkout {
		if _, eerr, err := runGit("checkout", req.Name); err != nil {
			writeErr(w, http.StatusInternalServerError, "分支已创建，但切换失败: "+strings.TrimSpace(eerr))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "branch": req.Name})
}

// POST /api/git/checkout  {name}
func handleGitCheckout(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !safeBranchName(req.Name) {
		writeErr(w, http.StatusBadRequest, "分支名不合法")
		return
	}
	out, eerr, err := runGit("checkout", req.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": strings.TrimSpace(out + eerr)})
}

// POST /api/git/commit  {message, files, all}
func handleGitCommit(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Message string   `json:"message"`
		Files   []string `json:"files"`
		All     bool     `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Message = strings.TrimSpace(req.Message)
	if req.Message == "" {
		writeErr(w, http.StatusBadRequest, "提交信息不能为空")
		return
	}
	if req.All || len(req.Files) == 0 {
		if _, eerr, err := runGit("add", "-A"); err != nil {
			writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
			return
		}
	} else {
		addArgs := append([]string{"add", "--"}, req.Files...)
		if _, eerr, err := runGit(addArgs...); err != nil {
			writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
			return
		}
	}
	out, eerr, err := runGit("commit", "-m", req.Message)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, strings.TrimSpace(eerr))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": strings.TrimSpace(out)})
}

// ---------------- 启动 ----------------

func main() {
	var addr string
	flag.StringVar(&rootDir, "root", ".", "稿件根目录：只允许读写该目录下的文件")
	flag.StringVar(&addr, "addr", ":8080", "监听地址，如 :8080 或 0.0.0.0:8080")
	flag.Parse()

	abs, err := filepath.Abs(rootDir)
	if err != nil {
		log.Fatal(err)
	}
	rootDir = abs
	if err := os.MkdirAll(filepath.Join(rootDir, ".just-edit"), 0o755); err != nil {
		log.Fatal(err)
	}

	if _, e := exec.LookPath("git"); e == nil {
		if out, _, err := runGit("rev-parse", "--is-inside-work-tree"); err == nil {
			isGitRepo = strings.TrimSpace(out) == "true"
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealth)
	mux.HandleFunc("/api/files", handleListFiles)
	mux.HandleFunc("/api/file", handleFile)
	mux.HandleFunc("/api/annotations", handleAnnotations)
	mux.HandleFunc("/api/annotations/add", handleAnnotationAdd)
	mux.HandleFunc("/api/annotations/update", handleAnnotationUpdate)
	mux.HandleFunc("/api/annotations/delete", handleAnnotationDelete)
	mux.HandleFunc("/api/export/json", handleExportJSON)
	mux.HandleFunc("/api/export/md", handleExportMD)
	mux.HandleFunc("/api/upload", handleUpload)
	mux.HandleFunc("/api/git/status", handleGitStatus)
	mux.HandleFunc("/api/git/branches", handleGitBranches)
	mux.HandleFunc("/api/git/branch", handleGitNewBranch)
	mux.HandleFunc("/api/git/checkout", handleGitCheckout)
	mux.HandleFunc("/api/git/commit", handleGitCommit)

	staticDir := "static"
	if _, err := os.Stat(staticDir); err != nil {
		if exe, e := os.Executable(); e == nil {
			staticDir = filepath.Join(filepath.Dir(exe), "static")
		}
	}
	mux.Handle("/", http.FileServer(http.Dir(staticDir)))

	srv := &http.Server{
		Addr:              addr,
		Handler:           withCORS(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("just-edit v%s listening on http://localhost%s (root: %s, gitRepo: %v)", version, addr, rootDir, isGitRepo)
	log.Fatal(srv.ListenAndServe())
}

// withCORS 允许局域网内其它前端调试（远端在线编辑场景）。
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
