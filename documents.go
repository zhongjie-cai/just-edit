// 稿件文件本身：数据模型、目录列表、读 / 写 / 保存，以及上传（MD / JSON）。

package main

import (
	"io"
	"net/http"
	"os"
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
