// 稿件文件本身：数据模型、目录列表、读 / 写 / 保存，以及上传（MD / JSON）。

package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------------- 请求体硬上限与保留目录 ----------------

const (
	// maxFileBodyBytes 是 POST /api/file 正文的硬上限：超过一律 413，绝不静默截断后回 ok。
	maxFileBodyBytes = 64 << 20
	// maxUploadBytes 是 POST /api/upload 整个 multipart 请求体的硬上限（http.MaxBytesReader）。
	maxUploadBytes = 32 << 20
)

// reservedDirName 是标注存储目录的名字。文件接口（/api/file、/api/upload）对它一律不读写，
// 免得有人绕过标注接口的校验 / 并发语义，直接改写 *.annotations.json。
const reservedDirName = ".just-edit"

// inReservedDir 判断绝对路径 abs 是否落在 <rootDir>/.just-edit 之内（含该目录本身）。
// 走 filepath.Rel 逐段比较而不是字符串前缀拼接，避开 Windows 分隔符与大小写的坑；
// 首段还按大小写无关比较，这样在大小写不敏感的文件系统上 `.JUST-EDIT/x` 同样被拦下。
// Rel 比不了（例如 rootDir 不是绝对路径）时一律按「保留目录内」处理：宁可误拒也不误放行。
func inReservedDir(abs string) bool {
	rel, err := filepath.Rel(rootDir, abs)
	if err != nil {
		return true
	}
	head := filepath.ToSlash(rel)
	if i := strings.IndexByte(head, '/'); i >= 0 {
		head = head[:i]
	}
	return strings.EqualFold(head, reservedDirName)
}

// tooLargeText 生成超限文案，数字直接取自上限常量，避免文案和真实上限各说各话。
func tooLargeText(what string, limit int64) string {
	return fmt.Sprintf("%s too large (limit %d MiB)", what, limit>>20)
}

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

// ---------------- HTTP 处理器 ----------------

func handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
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
// POST /api/file?path=  保存稿件原文（请求体为原始 markdown 文本，硬上限 64 MiB）
//
// 守卫顺序固定：方法（405）→ path 参数 / 越界（400）→ 保留目录（400 "reserved path"），
// 这样同一个误用方法在任何参数状态下都是同一个结论。
func handleFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "GET/POST only")
		return
	}
	rel := r.URL.Query().Get("path")
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "missing ?path=")
		return
	}
	abs, err := resolve(rel)
	if err != nil {
		// 目录穿越尝试：值得一定留痕（不带凭据，只带路径与来源）。
		logWarnf("[api] 拒绝越界路径 %q（来自 %s）：%v", redactCred(rel), clientIP(r), err)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if inReservedDir(abs) {
		logWarnf("[api] 拒绝写入保留目录 %q（来自 %s）", rel, clientIP(r))
		writeErr(w, http.StatusBadRequest, "reserved path")
		return
	}
	if r.Method == http.MethodGet {
		data, err := os.ReadFile(abs)
		if err != nil {
			writeErr(w, http.StatusNotFound, "file not found: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write(data)
		return
	}

	// POST 保存：多读 1 字节用来判断「是不是还有更多」，超限就 413 且不写盘（不静默截断）。
	body, err := io.ReadAll(io.LimitReader(r.Body, maxFileBodyBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	if int64(len(body)) > maxFileBodyBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, tooLargeText("body", maxFileBodyBytes))
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmp := abs + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		logErrorf("[api] 保存失败（写临时文件）%s：%v", rel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Rename(tmp, abs); err != nil { // 原子替换，避免半截写入
		logErrorf("[api] 保存失败（替换）%s：%v", rel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	info, _ := os.Stat(abs)
	var sz int64
	if info != nil {
		sz = info.Size()
	}
	logDebugf("[api] 已保存 %s（%d B）", rel, sz)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": rel, "saved_bytes": sz})
}

// ---------------- 上传（MD/JSON 到指定目录，支持覆盖 / 重命名） ----------------

// POST /api/upload  multipart/form-data（整个请求体硬上限 32 MiB）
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
	// MaxBytesReader 把「内存阈值」变成「请求体硬上限」：读到 32 MiB 之外还有字节就直接报错。
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, tooLargeText("upload", maxUploadBytes))
			return
		}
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
	if inReservedDir(abs) {
		writeErr(w, http.StatusBadRequest, "reserved path")
		return
	}
	if _, err := os.Stat(abs); err == nil && !overwrite {
		writeErr(w, http.StatusConflict, "文件已存在: "+targetRel+"（可勾选覆盖或改用其它文件名）")
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		logErrorf("[api] 上传失败（建目录 %s）：%v", targetRel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	dst, err := os.Create(abs)
	if err != nil {
		logErrorf("[api] 上传失败（打开 %s）：%v", targetRel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer dst.Close()
	n, err := io.Copy(dst, file)
	if err != nil {
		logErrorf("[api] 上传失败（写 %s，已写 %d B）：%v", targetRel, n, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 上传次数少、影响大（会盖掉稿件），所以记 info 级：谁、多大、是否覆盖。
	logInfof("[api] 已上传 %s（%d B，覆盖=%v，来自 %s）", targetRel, n, overwrite, clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": targetRel, "size": n})
}
