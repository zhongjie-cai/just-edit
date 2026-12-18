// 通用工具：JSON 响应、稿件路径解析（防目录穿越）、环境变量读取、地址显示等。

package main

import (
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

// rfc5987AttrChar 是 RFC 5987 里可以直接出现、不用百分号编码的 ASCII 字符；
// 字母数字也在其中，所以「.json / .md」这类后缀在兜底名里也保得住。
const rfc5987AttrChar = "!#$%&'*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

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
