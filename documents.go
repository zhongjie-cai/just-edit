// 稿件文件本身：数据模型、目录列表、读 / 写 / 保存，以及上传（MD / JSON）。

package main

import (
	"crypto/sha256"
	"encoding/hex"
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

// gitDirName 是 Git 仓库内部目录的名字。它同样不进文件接口的读写范围：
// 稿件根就是个 git 仓库（克隆功能直接把它建在根上），而 `.git/config` 里可能存着
// 用户自己写进远端地址的 `user:token@`。Git 功能走的是 runGit，不经过 /api/file，
// 所以拦掉这一对读写不会削掉任何功能，只削掉一条把令牌读出来的路。
const gitDirName = ".git"

// reservedDirNames 是被文件接口一并拦掉的目录名。加名字要同步 API.md 的 "reserved path" 小节。
var reservedDirNames = []string{reservedDirName, gitDirName}

// inReservedDir 判断绝对路径 abs 是否落在 <rootDir>/.just-edit 或 <rootDir>/.git 之内（含该目录本身）。
// 走 filepath.Rel 逐段比较而不是字符串前缀拼接，避开 Windows 分隔符与大小写的坑；
// 首段还按大小写无关比较，这样在大小写不敏感的文件系统上 `.JUST-EDIT/x` 与 `.GIT/x` 同样被拦下。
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
	for _, name := range reservedDirNames {
		if strings.EqualFold(head, name) {
			return true
		}
	}
	return false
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
	// 以 . 开头的目录整棵剪掉（filepath.SkipDir）：稿件根上常见的是 `.git`、`.obsidian`、`.cache`，
	// 里面动辄上万个文件。以前只按「文件自己叫什么」过滤，目录照走 —— 实测在一个 6000 个
	// 松散对象文件的 `.git/objects` 前缀下，一次 /api/files 要 7.6 秒；剪掉之后回到毫秒级。
	// 顺带修掉一个真问题：隐藏目录**里面**的文件以前会照常进列表（`.obsidian/README.md` 就这么
	// 冒出来过），跟「隐藏的一律不露」这条口径本来就不一致。根目录自己名字带 . 时不能被剪。
	realRoot := realRootForWalk()
	err := filepath.Walk(rootDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if p != rootDir && strings.HasPrefix(info.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		name := strings.ToLower(info.Name())
		if !strings.HasSuffix(name, ".md") && !strings.HasSuffix(name, ".markdown") && !strings.HasSuffix(name, ".txt") {
			return nil
		}
		rel, rerr := filepath.Rel(rootDir, p)
		if rerr != nil {
			// 正常路径下比不了（rootDir 是相对路径之类的怪配置）：跳过这一条并留一行痕迹，
			// 免得「文件明明在盘上却不在列表里」变成一次无声的丢稿。
			logWarnf("[api] 稿件列表里跳过 %q：算相对路径失败：%v", p, rerr)
			return nil
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(filepath.Base(rel), ".") {
			return nil
		}
		// 指向根外的符号链接不进列表：列出来也读不到（文件接口同样的检查会拦），
		// 留着只会让人以为「列表里有、点开却报错」。只对过了上面筛选的稿件候选做，
		// 所以每次列目录多出来的系统调用数 = 稿件数，不是目录里所有文件数。
		if _, bad := symlinkEscapeWith(realRoot, p); bad {
			logWarnf("[api] 稿件列表里跳过 %q：解析符号链接后落在稿件根外", rel)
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
	// 字符串上没越界不等于物理上没越界：根里放一根指向根外的符号链接，
	// resolve 看一切都正常，读到的却是别人的文件（实测能把 /etc 边的内容原样读出来）。
	if target, bad := symlinkEscape(abs); bad {
		logWarnf("[api] 拒绝经符号链接越界访问 %q（解析到根外 %s，来自 %s）", redactCred(rel), target, clientIP(r))
		writeErr(w, http.StatusBadRequest, "path escapes root")
		return
	}
	if r.Method == http.MethodGet {
		data, err := os.ReadFile(abs)
		if err != nil {
			writeErr(w, http.StatusNotFound, "file not found: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		// X-Content-Hash：这篇稿件正文的并发水位（SHA-256，64 位小写十六进制）。
		// 前端打开稿件时带走，保存时经 If-Content-Hash 原样回传，服务端比对后才肯落盘。
		// 必须在写正文之前 Set：ResponseWriter 一旦写出 body，头就再也改不动了。
		w.Header().Set("X-Content-Hash", contentHashHex(data))
		_, _ = w.Write(data)
		return
	}

	// POST 保存：并发水位（乐观锁）。请求头 If-Content-Hash 可选，口径：
	//   不带 / 空串          → 行为与从前一字不差（向后兼容）；
	//   形状不是 64 位十六进制 → 400 invalid content hash，排在任何磁盘操作之前；
	//   稿件已存在且哈希不等  → 409，绝不写盘、绝不建临时文件（检查在 MkdirAll / CreateTemp 之前）；
	//   稿件不存在（新建）    → 忽略水位，照常保存。
	// 为什么不用 mtime 当水位：见 util.go contentHashHex 的注释（Windows 上 mtime 惰性，实测偶发漏判）。
	if ifHash := strings.TrimSpace(r.Header.Get("If-Content-Hash")); ifHash != "" {
		if !validContentHash(ifHash) {
			writeErr(w, http.StatusBadRequest, "invalid content hash")
			return
		}
		if code, msg := manuscriptWatermark(abs, ifHash); code != 0 {
			logWarnf("[api] 保存 %s 未通过并发水位（%d，来自 %s）：%s", rel, code, clientIP(r), msg)
			writeErr(w, code, msg)
			return
		}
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
	// 原子替换：在**同一个目录**里建一个不重名的临时文件（os.CreateTemp = O_CREATE|O_EXCL），
	// 写完 Sync + Close（Close 的错误必须看：磁盘满 / NFS 断开这类延迟错误到这一步才报），
	// 最后 Rename 覆盖正式文件。
	// 刻意不重名：以前固定用 `<目标>.tmp`，同一篇稿件被两个标签页同时保存时会争同一个临时文件
	// （后一个人的半成品会被前一个人的 Rename 盖上），而且谁预先放一根 `x.md.tmp` 符号链接
	// 就能把写入引到别处 —— O_EXCL 新建从根上断掉这两种走法。
	tmp, ferr := os.CreateTemp(filepath.Dir(abs), filepath.Base(abs)+".tmp-*")
	if ferr != nil {
		logErrorf("[api] 保存失败（建临时文件 %s）：%v", rel, ferr)
		writeErr(w, http.StatusInternalServerError, ferr.Error())
		return
	}
	tmpName := tmp.Name()
	// 任何一条失败路径都要收掉临时文件，否则稿件目录里会攒出一堆 `.md.tmp-*` 垃圾。
	abort := func(step string, err error) {
		_ = tmp.Close()
		if rmErr := os.Remove(tmpName); rmErr != nil {
			logWarnf("[api] 保存失败（%s）之后临时文件也没删掉 %s：%v", step, tmpName, rmErr)
		}
		logErrorf("[api] 保存失败（%s）%s：%v", step, rel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
	if _, werr := tmp.Write(body); werr != nil {
		abort("写临时文件", werr)
		return
	}
	if serr := tmp.Sync(); serr != nil {
		abort("落盘（fsync）", serr)
		return
	}
	// CreateTemp 建出来是 0600；稿件要跟以前一样按 0644 交给同步盘 / Samba 读。
	if cerr := tmp.Chmod(0o644); cerr != nil {
		abort("设权限", cerr)
		return
	}
	if cerr := tmp.Close(); cerr != nil {
		abort("关闭临时文件", cerr)
		return
	}
	if err := os.Rename(tmpName, abs); err != nil { // 原子替换，避免半截写入
		_ = os.Remove(tmpName)
		logErrorf("[api] 保存失败（替换）%s：%v", rel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 回给前端的字节数以「重新 stat 一次」为准；stat 失败（权限突变、杀软占着文件之类）
	// 就退回按请求体长度报告，并留一行警告 —— 而不是静默报 0 字节。
	sz := int64(len(body))
	// contentHash 是「写完之后**盘上**正文」的哈希。Rename 是原子替换，它一成功，
	// 盘上正文就是刚写完的这份 body，所以直接复用这次复核现场的数据哈希一遍，
	// 不为了算哈希再把文件读回来。
	// 复核这一步失败（stat 报错，或没拿到 FileInfo）时刻意留空串，而不是报
	// 请求体哈希或全零假哈希：那一刻我们对盘上正文到底长什么样没有把握，给一个
	// 「看起来很合法」的哈希等于给前端假保证——它会拿这个值当水位去存下一轮，
	// 把错误锁进乐观锁自己里。空串 = 明确说「不知道」，前端自然不会拿它当水位。
	contentHash := ""
	if info, serr := os.Stat(abs); serr != nil {
		logWarnf("[api] 已保存 %s，但复核失败：%v（按请求体 %d B 报告）", rel, serr, sz)
	} else if info != nil {
		sz = info.Size()
		contentHash = contentHashHex(body)
	} else {
		logWarnf("[api] 已保存 %s，但复核没拿到文件信息（按请求体 %d B 报告）", rel, sz)
	}
	logDebugf("[api] 已保存 %s（%d B）", rel, sz)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": rel, "saved_bytes": sz, "contentHash": contentHash})
}

// manuscriptWatermark 把客户端带来的水位（非空、且已通过形状校验）与 abs 当前的盘上内容比对。
// 返回 (0, "") 放行；否则返回要回给客户端的 HTTP 状态码与文案。
//   - abs 还不存在（新建稿件 / 新建上传）→ 放行：没有旧版本，就谈不上并发覆盖，水位自然忽略；
//   - 哈希相等（大小写不敏感）→ 放行；
//   - 哈希不等 → 409「请先重载」：别人（或另一个标签页）已经改过这篇稿件；
//   - 文件在却读不出内容（权限、杀软占用等）→ 500：水位没法核验时绝不盲写，
//     但也不回 409——「并发改过」是没有证据支撑的结论，硬说反而误导用户。
func manuscriptWatermark(abs, ifHash string) (int, string) {
	cur, err := os.ReadFile(abs)
	if errors.Is(err, os.ErrNotExist) {
		return 0, ""
	}
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	if !strings.EqualFold(contentHashHex(cur), ifHash) {
		return http.StatusConflict, "manuscript changed concurrently, reload first"
	}
	return 0, ""
}

// ---------------- 上传（MD/JSON 到指定目录，支持覆盖 / 重命名） ----------------

// POST /api/upload  multipart/form-data（整个请求体硬上限 32 MiB）
//
//	file          文件本体
//	dir           目标子目录（相对稿件根，可空）
//	rename        另存文件名（留空=用原始文件名）
//	overwrite     "true" 时覆盖同名文件，否则返回 409
//	ifContentHash 可选，并发水位（同 /api/file 的 If-Content-Hash 口径）：只在目标已存在时比对，
//	              不等 → 409 "manuscript changed concurrently, reload first"，不动目标、不留临时文件；
//	              目标不存在（新建）→ 忽略；空/不带 → 行为不变；形状不是 64 位十六进制 → 400。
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
	// 并发水位：形状校验排在一切落盘动作之前；空 / 不带 = 忽略（向后兼容）。
	ifHash := strings.TrimSpace(r.FormValue("ifContentHash"))
	if ifHash != "" && !validContentHash(ifHash) {
		writeErr(w, http.StatusBadRequest, "invalid content hash")
		return
	}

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
	// 同 /api/file：`dir` 里放一根指向根外的符号链接，字符串检查一切正常，落盘的却是别人的目录。
	if target, bad := symlinkEscape(abs); bad {
		logWarnf("[api] 拒绝经符号链接上传到 %q（解析到根外 %s，来自 %s）", targetRel, target, clientIP(r))
		writeErr(w, http.StatusBadRequest, "path escapes root")
		return
	}
	// 「同名已存在且未覆盖 → 409」的先后顺序原样保留：它排在符号链接守卫之后、水位判定之前，
	// 所以「已存在 + 未勾选覆盖」永远先吃老那条 409，水位判定轮不到它。
	_, statErr := os.Stat(abs)
	if statErr == nil && !overwrite {
		writeErr(w, http.StatusConflict, "文件已存在: "+targetRel+"（可勾选覆盖或改用其它文件名）")
		return
	}
	// 水位只在「目标已存在」时比对（stat 成功）；目标不存在（新建上传）一律忽略。
	// 检查排在 MkdirAll / CreateTemp 之前：拦下时既不动目标，也不会冒出临时文件。
	if ifHash != "" && statErr == nil {
		if code, msg := manuscriptWatermark(abs, ifHash); code != 0 {
			logWarnf("[api] 上传 %s 未通过并发水位（%d，来自 %s）：%s", targetRel, code, clientIP(r), msg)
			writeErr(w, code, msg)
			return
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		logErrorf("[api] 上传失败（建目录 %s）：%v", targetRel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 与 /api/file 同一套「临时文件 → Sync → Rename」：以前直接 os.Create(正式名) 再 Copy，
	// io.Copy 中途失败（磁盘满、multipart 被掐）会在稿件目录里留一个**半截的目标文件**，
	// 把原来那篇完整的稿件覆盖掉。改成先写同目录不重名的临时文件，出错就删临时文件，目标一字不动。
	dst, err := os.CreateTemp(filepath.Dir(abs), filepath.Base(abs)+".tmp-*")
	if err != nil {
		logErrorf("[api] 上传失败（建临时文件 %s）：%v", targetRel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpName := dst.Name()
	abortUpload := func(step string, e error) {
		_ = dst.Close()
		if rmErr := os.Remove(tmpName); rmErr != nil {
			logWarnf("[api] 上传失败（%s）之后临时文件也没删掉 %s：%v", step, tmpName, rmErr)
		}
		logErrorf("[api] 上传失败（%s %s）：%v", step, targetRel, e)
		writeErr(w, http.StatusInternalServerError, e.Error())
	}
	// Close 的错误必须看：磁盘满、NFS/SMB 断开这类延迟写入错误往往到 Close 才报出来，
	// 挂在 defer 上就等于「接口回 ok，盘上却是个不完整甚至 0 字节的稿件」。
	// 顺手给「拷进临时文件的那段字节」算哈希：io.MultiWriter 把每一块同时喂给 dst 与哈希器，
	// 不用在内存里另存一份正文，也不回读临时文件；Rename 原子成功之后盘上就是这段字节，
	// 哈希即盘上正文的哈希。
	uploadedHash := sha256.New()
	n, cpErr := io.Copy(io.MultiWriter(dst, uploadedHash), file)
	if cpErr != nil {
		abortUpload(fmt.Sprintf("写临时文件（已写 %d B）", n), cpErr)
		return
	}
	if serr := dst.Sync(); serr != nil {
		abortUpload("落盘（fsync）", serr)
		return
	}
	if cerr := dst.Chmod(0o644); cerr != nil {
		abortUpload("设权限", cerr)
		return
	}
	if clErr := dst.Close(); clErr != nil {
		// 这条单独出文案：「写入未落盘」是用户能看懂的结论，光给一个 os 错误码没用。
		if rmErr := os.Remove(tmpName); rmErr != nil {
			logWarnf("[api] 上传关闭失败后临时文件也没删掉 %s：%v", tmpName, rmErr)
		}
		logErrorf("[api] 上传失败（关闭 %s，已写 %d B）：%v", targetRel, n, clErr)
		writeErr(w, http.StatusInternalServerError, "写入未落盘: "+clErr.Error())
		return
	}
	if err := os.Rename(tmpName, abs); err != nil {
		_ = os.Remove(tmpName)
		logErrorf("[api] 上传失败（替换 %s）：%v", targetRel, err)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 上传次数少、影响大（会盖掉稿件），所以记 info 级：谁、多大、是否覆盖。
	logInfof("[api] 已上传 %s（%d B，覆盖=%v，来自 %s）", targetRel, n, overwrite, clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": targetRel, "size": n,
		// 拷进临时文件的字节就是盘上最终正文（Rename 原子），哈希不回读、不造假。
		"contentHash": hex.EncodeToString(uploadedHash.Sum(nil)),
	})
}
