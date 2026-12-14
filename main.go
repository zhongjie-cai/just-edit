// just-edit: 面向长篇书稿的 Web 在线编辑与审阅工具。
// 单二进制 HTTP 服务：托管静态前端 + 提供文件读写与审阅标注 REST 接口。
package main

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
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

// 启动参数的环境变量名。优先级：命令行参数 > 环境变量 > 默认值。
const (
	envRoot = "JUST_EDIT_ROOT" // 等价于 -root
	envAddr = "JUST_EDIT_ADDR" // 等价于 -addr
)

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
	rel = strings.TrimPrefix(rel, "/")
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

// envOr 读环境变量，未设置或只有空白时退回 fallback。
func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// configSource 说明某个配置项最终是从哪里来的，方便启动日志排查。
func configSource(flagSet bool, envKey, envVal string) string {
	switch {
	case flagSet:
		return "flag"
	case strings.TrimSpace(envVal) != "":
		return "env " + envKey
	default:
		return "default"
	}
}

// displayAddr 把 ":8080" 这种只带端口的地址显示成 localhost:8080。
func displayAddr(a string) string {
	if strings.HasPrefix(a, ":") {
		return "localhost" + a
	}
	return a
}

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

// ---------------- 上传（MD/JSON 到指定目录，支持覆盖 / 重命名） ----------------

// POST /api/upload  multipart/form-data
//
//	file      文件本体
//	dir       目标子目录（相对稿件根，可空）
//	rename    另存文件名（留空=用原始文件名）
//	overwrite "true" 时覆盖同名文件，否则返回 409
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

// gitCred 是一份 HTTPS 凭据（用户名 + 密码 / Personal Access Token）。
// 只保存在服务进程内存里：不写任何文件、不写 .git/config，进程重启即失效。
type gitCred struct {
	Username string
	Password string
	Host     string // 可空：留空表示对所有 host 生效
	SetAt    time.Time
	FromEnv  bool // 由环境变量 JUST_EDIT_GIT_USER / JUST_EDIT_GIT_PASS 预置
}

var (
	credMu       sync.Mutex
	gitCredStore *gitCred
)

// helperEnvUser / helperEnvPass / helperEnvHost 是本程序与它自身（作为 git
// credential helper 被再次拉起）之间传递凭据的通道：环境变量只存在于子进程环境块里，
// 不出现在命令行参数、也不落盘。
const (
	helperEnvUser = "JUST_EDIT_GIT_USER"
	helperEnvPass = "JUST_EDIT_GIT_PASS"
	helperEnvHost = "JUST_EDIT_GIT_HOST"
)

var (
	helperOnce sync.Once
	helperPath string
	helperErr  error
)

// isCredentialHelperCall 判断本次启动是不是被 git 当作凭据助手拉起：
// git 调用助手时固定传 get / store / erase，正好与普通启动参数（以 - 开头）不冲突。
func isCredentialHelperCall(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	switch argv[1] {
	case "get", "store", "erase":
		return true
	}
	return false
}

// runCredentialHelper 让本程序充当一次性 git credential helper。
// git 通过 stdin 送 protocol / host / path 等键值；我们只在 get 时把内存里的凭据交回 git，
// store / erase 一律静默忽略，所以凭据永远不会被持久化到磁盘。
func runCredentialHelper(argv []string) int {
	mode := "get"
	if len(argv) >= 2 {
		mode = argv[1]
	}
	fields := map[string]string{}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	// Scan 退出可能是因为出错，而不是正常读到结尾（管道提前关闭、行超过 64 KiB 等）。
	// 必须查这一次 sc.Err()：读坏了就意味着 fields 可能不完整（比如 host 没读全），
	// 这时凭据照发出去有外泄风险，所以宁可不作答、非零退出，让 git 报错，
	// 错误会经 runGitAuth 的 stderr 回传到前端弹窗。
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "just-edit credential helper: 读取 git 输入失败: %v\n", err)
		return 1
	}
	if mode != "get" {
		return 0 // 不持久化、不擦除：内存态凭据由本服务自己管理
	}
	user, pass := os.Getenv(helperEnvUser), os.Getenv(helperEnvPass)
	if user == "" || pass == "" {
		return 0 // 没有可用凭据，交给 git 自行处理（GIT_TERMINAL_PROMPT=0 会使其直接失败）
	}
	if want := os.Getenv(helperEnvHost); want != "" {
		if got := fields["host"]; got != "" && !strings.EqualFold(got, want) {
			return 0 // 限定了 host，避免把令牌发去别的站点
		}
	}
	fmt.Printf("username=%s\npassword=%s\n", user, pass)
	return 0
}

// selfHelperPath 返回本可执行文件路径，供 git -c credential.helper==<path> 使用。
func selfHelperPath() (string, error) {
	helperOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			helperErr = err
			return
		}
		if exe == "" {
			helperErr = fmt.Errorf("cannot locate own executable")
			return
		}
		helperPath = filepath.ToSlash(exe)
	})
	return helperPath, helperErr
}

// credPublic 只暴露可公开的信息，绝不回传密码 / 令牌。
func credPublic() map[string]any {
	credMu.Lock()
	defer credMu.Unlock()
	if gitCredStore == nil {
		return map[string]any{"configured": false, "isRepo": isGitRepo}
	}
	src := "memory"
	if gitCredStore.FromEnv {
		src = "env"
	}
	return map[string]any{
		"configured": true,
		"isRepo":     isGitRepo,
		"username":   gitCredStore.Username,
		"host":       gitCredStore.Host,
		"source":     src,
		"set_at":     gitCredStore.SetAt.Format(time.RFC3339),
	}
}

var credURLRe = regexp.MustCompile(`(?i)://[^/@\s]+@`)

// redactCred 抹掉 git 输出里可能出现的 https://user:token@host 形式，避免令牌流到前端或日志。
func redactCred(s string) string {
	return credURLRe.ReplaceAllString(s, "://***@")
}

// capGitOut 截断过长的 git 输出，保留尾部（结论与报错通常在最后）。
func capGitOut(s string) string {
	s = strings.TrimSpace(redactCred(s))
	const max = 6000
	if len(s) <= max {
		return s
	}
	return "…(前段输出已截断)…\n" + s[len(s)-max:]
}

func runGit(args ...string) (string, string, error) {
	return runGitAuth(false, args...)
}

// runGitAuth 执行 git 命令；useAuth=true 时挂上一次性凭据助手，把内存里的登录信息喂给 git。
// 所有 git 调用都设 GIT_TERMINAL_PROMPT=0，避免 git 卡在服务器终端的账号/密码提示上。
func runGitAuth(useAuth bool, args ...string) (string, string, error) {
	full := args
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if useAuth {
		credMu.Lock()
		c := gitCredStore
		credMu.Unlock()
		if c != nil {
			if helper, err := selfHelperPath(); err == nil {
				// 两条 -c：先用空值 credential.helper= 清空机器上已配好的助手（如 Git Credential
				// Manager），否则它会抢先应答，用户在网页里填的凭据就被绕过；再把助手设成本
				// 可执行文件的路径（正斜杠形式：含 / 的值 git 直接当路径执行，不查 git-credential-*）。
				full = append([]string{"-c", "credential.helper=", "-c", "credential.helper=" + helper}, args...)
				env = append(env,
					helperEnvUser+"="+c.Username,
					helperEnvPass+"="+c.Password,
					helperEnvHost+"="+c.Host,
				)
			}
		}
	}
	cmd := exec.Command("git", full...)
	cmd.Dir = rootDir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// safeRemoteName 校验 git 远端名（origin / upstream 之类），拒绝任何可能被当成参数的路径或选项。
func safeRemoteName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 100 {
		return false
	}
	if strings.HasPrefix(s, "-") || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		switch r {
		case '_', '-', '.':
			continue
		}
		return false
	}
	return true
}

// respondGitResult 统一返回远端操作（fetch / pull / push）的输出。
func respondGitResult(w http.ResponseWriter, out, eerr string, err error) {
	if err != nil {
		writeErr(w, http.StatusInternalServerError, capGitOut(eerr+"\n"+out))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": capGitOut(out + "\n" + eerr)})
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

// GET /api/git/cred-status  当前是否已加载凭据（只回显用户名 / host，绝不回显密码）
func handleGitCredStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	writeJSON(w, http.StatusOK, credPublic())
}

// POST /api/git/cred  {username,password,host}  手动登录：凭据只存内存，不落盘
func handleGitCredSet(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Host     string `json:"host"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.Host = strings.TrimSpace(req.Host)
	if req.Username == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "用户名与密码 / Token 均不能为空")
		return
	}
	if len(req.Password) > 8192 {
		writeErr(w, http.StatusBadRequest, "密码 / Token 过长（上限 8192 字节）")
		return
	}
	credMu.Lock()
	gitCredStore = &gitCred{Username: req.Username, Password: req.Password, Host: req.Host, SetAt: now()}
	credMu.Unlock()
	log.Printf("git credentials loaded in memory (user=%s host=%s)", req.Username, req.Host)
	writeJSON(w, http.StatusOK, credPublic())
}

// POST /api/git/cred-clear  清除内存中的凭据
func handleGitCredClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	credMu.Lock()
	fromEnv := gitCredStore != nil && gitCredStore.FromEnv
	gitCredStore = nil
	credMu.Unlock()
	msg := "已清除（凭据本就只在内存中，不涉磁盘）"
	if fromEnv {
		msg = "已在本次运行中清除；若要彻底移除，请取消环境变量 " + helperEnvUser + " / " + helperEnvPass
	}
	log.Printf("git credentials cleared from memory")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": msg})
}

// GET /api/git/remotes  远端列表（URL 里的账号 / 令牌一律脱敏）
func handleGitRemotes(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeJSON(w, http.StatusOK, map[string]any{"remotes": []map[string]string{}})
		return
	}
	out, _, _ := runGit("remote", "-v")
	list := []map[string]string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, "(push)") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || seen[fields[0]] {
			continue
		}
		seen[fields[0]] = true
		list = append(list, map[string]string{"name": fields[0], "url": redactCred(fields[1])})
	}
	writeJSON(w, http.StatusOK, map[string]any{"remotes": list})
}

// POST /api/git/fetch  {remote, prune}
func handleGitFetch(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Remote string `json:"remote"`
		Prune  bool   `json:"prune"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	args := []string{"fetch"}
	if req.Prune {
		args = append(args, "--prune")
	}
	if remote := strings.TrimSpace(req.Remote); remote != "" {
		if !safeRemoteName(remote) {
			writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
			return
		}
		args = append(args, remote)
	}
	out, eerr, err := runGitAuth(true, args...)
	respondGitResult(w, out, eerr, err)
}

// POST /api/git/pull  {remote, branch, rebase}
func handleGitPull(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Remote string `json:"remote"`
		Branch string `json:"branch"`
		Rebase bool   `json:"rebase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	remote := strings.TrimSpace(req.Remote)
	if !safeRemoteName(remote) {
		writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
		return
	}
	args := []string{"pull"}
	if req.Rebase {
		args = append(args, "--rebase")
	}
	args = append(args, remote)
	if branch := strings.TrimSpace(req.Branch); branch != "" {
		if !safeBranchName(branch) {
			writeErr(w, http.StatusBadRequest, "分支名不合法")
			return
		}
		args = append(args, branch)
	}
	out, eerr, err := runGitAuth(true, args...)
	respondGitResult(w, out, eerr, err)
}

// POST /api/git/push  {remote, branch, setUpstream}
func handleGitPush(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Remote      string `json:"remote"`
		Branch      string `json:"branch"`
		SetUpstream bool   `json:"setUpstream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	remote := strings.TrimSpace(req.Remote)
	if !safeRemoteName(remote) {
		writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
		return
	}
	args := []string{"push"}
	if req.SetUpstream {
		args = append(args, "--set-upstream")
	}
	args = append(args, remote)
	if branch := strings.TrimSpace(req.Branch); branch != "" {
		if !safeBranchName(branch) {
			writeErr(w, http.StatusBadRequest, "分支名不合法")
			return
		}
		args = append(args, branch)
	}
	out, eerr, err := runGitAuth(true, args...)
	respondGitResult(w, out, eerr, err)
}

// POST /api/git/ls-remote  {remote}  验证凭据是否可用（相当于一次"登录测试"）
func handleGitLsRemote(w http.ResponseWriter, r *http.Request) {
	if !isGitRepo {
		writeErr(w, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Remote string `json:"remote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	remote := strings.TrimSpace(req.Remote)
	if !safeRemoteName(remote) {
		writeErr(w, http.StatusBadRequest, "远端名不合法（允许 中英文/数字/_-.）")
		return
	}
	out, eerr, err := runGitAuth(true, "ls-remote", "--heads", remote)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, capGitOut(eerr))
		return
	}
	branches := []string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 {
			branches = append(branches, strings.TrimPrefix(parts[1], "refs/heads/"))
		}
		if len(branches) >= 200 {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "remote": remote, "branches": branches})
}

// ---------------- 启动 ----------------

//go:embed static
var staticFolder embed.FS

func main() {
	// 被 git 当作凭据助手拉起时（<本程序> get|store|erase）：只吐凭据，不起服务。
	if isCredentialHelperCall(os.Args) {
		os.Exit(runCredentialHelper(os.Args))
	}

	// 配置优先级：命令行参数 > 环境变量 > 默认值（root "."、addr ":8080"）。
	// 做法是把环境变量当作 flag 的默认值，显式给出的参数自然盖过它。
	envRootVal, envAddrVal := os.Getenv(envRoot), os.Getenv(envAddr)
	var addr string
	flag.StringVar(&rootDir, "root", envOr(envRoot, "."), "稿件根目录：只允许读写该目录下的文件（也可用环境变量 "+envRoot+"）")
	flag.StringVar(&addr, "addr", envOr(envAddr, ":8080"), "监听地址，如 :8080 或 0.0.0.0:8080（也可用环境变量 "+envAddr+"）")
	flag.Parse()

	explicit := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	abs, err := filepath.Abs(rootDir)
	if err != nil {
		log.Fatal(err)
	}
	rootDir = abs
	log.Printf("config: root=%s (%s), addr=%s (%s)",
		rootDir, configSource(explicit["root"], envRoot, envRootVal),
		addr, configSource(explicit["addr"], envAddr, envAddrVal))
	if err := os.MkdirAll(filepath.Join(rootDir, ".just-edit"), 0o755); err != nil {
		log.Fatal(err)
	}

	if _, e := exec.LookPath("git"); e == nil {
		if out, _, err := runGit("rev-parse", "--is-inside-work-tree"); err == nil {
			isGitRepo = strings.TrimSpace(out) == "true"
		}
	}
	// 允许用环境变量预置凭据（容器场景常用），同样只在内存里，不写盘。
	if u, p := os.Getenv(helperEnvUser), os.Getenv(helperEnvPass); u != "" && p != "" {
		credMu.Lock()
		gitCredStore = &gitCred{Username: u, Password: p, Host: os.Getenv(helperEnvHost), SetAt: now(), FromEnv: true}
		credMu.Unlock()
		log.Printf("preloaded git credentials from environment (user=%s host=%s)", u, os.Getenv(helperEnvHost))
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
	mux.HandleFunc("/api/git/cred-status", handleGitCredStatus)
	mux.HandleFunc("/api/git/cred", handleGitCredSet)
	mux.HandleFunc("/api/git/cred-clear", handleGitCredClear)
	mux.HandleFunc("/api/git/remotes", handleGitRemotes)
	mux.HandleFunc("/api/git/fetch", handleGitFetch)
	mux.HandleFunc("/api/git/pull", handleGitPull)
	mux.HandleFunc("/api/git/push", handleGitPush)
	mux.HandleFunc("/api/git/ls-remote", handleGitLsRemote)

	static, err := fs.Sub(staticFolder, "static")
	if err != nil {
		log.Fatal(err)
	}
	mux.Handle("/", http.FileServer(http.FS(static)))

	srv := &http.Server{
		Addr:              addr,
		Handler:           withCORS(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("just-edit v%s listening on http://%s (root: %s, gitRepo: %v)", version, displayAddr(addr), rootDir, isGitRepo)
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
