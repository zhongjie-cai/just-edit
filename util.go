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
