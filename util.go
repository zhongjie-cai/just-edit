// 通用工具：JSON 响应、稿件路径解析（防目录穿越）、环境变量读取、地址显示等。

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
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

// ---------------- 稿件并发水位（内容哈希） ----------------

// contentHashHex 返回稿件正文**字节**的 SHA-256（64 位小写十六进制）。
// 它是「稿件正文」的并发水位：GET /api/file 用 X-Content-Hash 发出去，
// POST /api/file 用 If-Content-Hash（上传表单是 ifContentHash）带回来核对（乐观锁）。
//
// 为什么用内容哈希而不是 mtime：Windows 上的 mtime 是**惰性**的——它按系统时钟的粒度
// 落盘，不是每次 WriteFile 都保证前进。本项目实测连续 3000 次 WriteFile+Stat，
// 其中 1303 次 Stat 读到的 mtime 与上一次**完全相同**：拿 mtime 当水位，
// 「短时间内外部改了再保存」就会偶发漏判，覆盖是静默的、丢稿无痕迹。
// 内容哈希对「外部编辑器改过一个字节」则一定敏感：任何一个字节变了哈希就整个变样，
// 没有粒度问题，也没有时钟回拨问题。
func contentHashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// validContentHash 判断 s 是不是合法的水位形状：恰好 64 个十六进制字符。
// 形状与随后的相等比较都大小写不敏感——有的客户端习惯输出大写哈希，没必要为了显示差异把人拒掉。
func validContentHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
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

// realWithin 在 pathcase_unix.go / pathcase_windows.go 里按平台分别实现：
// Windows 上 EvalSymlinks 出来的大小写与用户 -root 写的不一定一致（盘符、长名短名），
// 大小写无关比较才不会误拦；Linux 上大小写是文件名的一部分，必须原样比。
// 写成运行期 if 的话两侧都会留下一条永不执行的语句（本包要求 100% 语句覆盖），
// 所以按仓库既有惯例走 build tag 分文件。

// realRootForWalk 返回解析过符号链接的稿件根（根自己解析不动时就按原样用）。
// 列目录这类要逐条判断的场合先算一次，别把 EvalSymlinks 挂在每个文件上。
func realRootForWalk() string {
	if rp, err := filepath.EvalSymlinks(rootDir); err == nil {
		return rp
	}
	return rootDir
}

// symlinkEscape 是 symlinkEscapeWith 的常用入口：自己算一次物理根。
func symlinkEscape(abs string) (string, bool) {
	return symlinkEscapeWith(realRootForWalk(), abs)
}

// symlinkEscapeWith 检查 abs 在把符号链接解析完之后是否落到了稿件根之外（realRoot 是物理根）。
//
// resolve 只看路径字符串，Clean 得再干净也挡不住「根里放一个指向 /etc 的符号链接」这种走法：
// 文件真在根内，读它的却是根外的内容（实测修之前 `?path=link.md` 能把根外文件原样读出来）。
// 所以这里补一层物理路径检查：abs 本身往往还不存在（新建 / 保存稿件时就是这样），
// 于是从它往上找**最近一段能解析的路径**再 EvalSymlinks —— 不存在的中间段不可能真是符号链接，
// 存在的段会被这一次解析全带出来（`linkdir/x.md` 里 linkdir 是链子时，解析 linkdir 就露馅）。
//
// 只有「确实解析出来了、结果在根外」才算证据；解析失败（名字本身不合法、权限读不动）时不抢先定罪，
// 继续往上找能解析的一段 —— 后面真去打开文件时该 404 就 404、该 500 就 500，守卫不抢戏。
// 这样 `path=C:/Windows/win.ini` 这种「被拼进根内的怪写法」仍是 404（API.md 钉着的契约），
// 而真符号链接越界一律 400。
//
// 返回 (解析到的真实路径, 是否越界)；abs 整条链都在根内时第二值为 false。
func symlinkEscapeWith(realRoot, abs string) (string, bool) {
	cur := abs
	for {
		real, e := filepath.EvalSymlinks(cur)
		if e == nil {
			if real != realRoot && !realWithin(realRoot, real) {
				return real, true
			}
			return real, false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false // 一路到顶都没一段能解析：没有证据，按不越界处理
		}
		cur = parent
	}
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

// containsStr 小工具：判断字符串是否在切片里。
func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ---------------- 下载文件名（导出的 Content-Disposition） ----------------

// rfc5987AttrChar 是 RFC 5987 里可以直接出现、不用百分号编码的 ASCII 字符（attr-char）。
// 字母数字也在其中，所以「.json / .md」这类后缀在兜底名里也保得住。
// 注意这份表**不含 `%`，也不含 `'`**：`%` 是百分号编码自己的引导字符，留在原样字符集里，
// 稿件名带 `%20` 就会被浏览器解成一个空格（文件名从 `a%20b.md` 变成 `a b.md`）；
// RFC 5987 的 attr-char 本身也不列 `'`。两个都必须编成 %25 / %27。
const rfc5987AttrChar = "!#$&*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// filenameASCII 生成给「不认 filename* 的老浏览器」看的兜底名：
// 非 ASCII、空格，以及 HTTP quoted-string 里敏感的字符（引号 / 分号 / 反斜杠等）一律换成下划线。
func filenameASCII(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r < 0x80 && strings.IndexByte(rfc5987AttrChar, byte(r)) >= 0 {
			b.WriteRune(r)
			continue
		}
		b.WriteRune('_')
	}
	if b.Len() == 0 {
		return "download"
	}
	return b.String()
}

// filenameRFC5987 按 RFC 5987 的 charset 规则做百分号编码：attr-char 之外的每个字节都编成 %XX。
func filenameRFC5987(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if strings.IndexByte(rfc5987AttrChar, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// contentDisposition 生成导出接口的下载头，两个名字都给：filename= 是 ASCII 兜底，
// filename*=UTF-8”… 才是真名。以前只发 quoted-string 的 filename=，于是：
// 中文稿件名被浏览器按 latin1 解成乱码；名字里带分号时还会在分号处被截断（`a;b.md` → `a`）。
func contentDisposition(name string) string {
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`,
		filenameASCII(name), filenameRFC5987(name))
}
