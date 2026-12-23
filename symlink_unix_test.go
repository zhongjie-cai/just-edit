//go:build !windows

package main

// 真符号链接的端到端用例。Windows 上默认权限建不出符号链接，所以那一侧靠
// util_test.go / documents_test.go 里打桩（Stub filepath.EvalSymlinks / symlinkEscape）钉同一条分支；
// 这一侧不打桩，用真的链子证明守卫真的拦得住。两侧合起来才是完整证据。
//
// 跑法：go test -count=1 -gcflags=all=-l -run SymlinkEscape ./...
// （容器里跑：见 DEVELOP.md「平台分界」那条 docker run）

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 测：根里的符号链接（文件链 / 目录链）都不能把根外内容读出来或写进去，
// 也不能出现在 /api/files 里；根**内**的链子照常工作（不误伤正常用法）。
func TestSymlinkEscape_realSymlinksEndToEnd(t *testing.T) {
	root := t.TempDir()
	docRoot(t, root)

	// 根外的一份机密（另一个 TempDir，绝对不在 root 之下）。
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.md")
	mustWrite(t, secret, "根外机密，不该被读到")
	innerDir := filepath.Join(outside, "inner")
	if err := os.MkdirAll(innerDir, 0o755); err != nil {
		t.Fatalf("建根外目录失败: %v", err)
	}
	mustWrite(t, filepath.Join(innerDir, "deep.md"), "根外目录里的正文")

	mustWrite(t, filepath.Join(root, "real.md"), "根内的真稿件")
	if err := os.Symlink(secret, filepath.Join(root, "link.md")); err != nil {
		t.Fatalf("建文件符号链接失败: %v", err)
	}
	if err := os.Symlink(innerDir, filepath.Join(root, "links")); err != nil {
		t.Fatalf("建目录符号链接失败: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "real.md"), filepath.Join(root, "alias.md")); err != nil {
		t.Fatalf("建根内符号链接失败: %v", err)
	}

	// 1) 读：两种越界链子都必须 400，且响应里绝不出现根外内容。
	for _, p := range []string{"link.md", "links/deep.md"} {
		rec := httptest.NewRecorder()
		handleFile(rec, httptest.NewRequest(http.MethodGet, "/api/file?path="+p, nil))
		msg := decodeErrBody(t, rec)
		if rec.Code != http.StatusBadRequest || msg != "path escapes root" {
			t.Errorf("GET %q: 状态码 = %d, error = %q, want 400 + path escapes root", p, rec.Code, msg)
		}
		if strings.Contains(rec.Body.String(), "根外机密") || strings.Contains(rec.Body.String(), "根外目录里的正文") {
			t.Errorf("GET %q 泄漏了根外内容: %s", p, rec.Body.String())
		}

		// 2) 写：顺着同一根链子写，也必须被拦（不拦就等于往根外覆盖文件）。
		wRec := httptest.NewRecorder()
		handleFile(wRec, httptest.NewRequest(http.MethodPost, "/api/file?path="+p, strings.NewReader("覆盖你")))
		if msg2 := decodeErrBody(t, wRec); wRec.Code != http.StatusBadRequest || msg2 != "path escapes root" {
			t.Errorf("POST %q: 状态码 = %d, error = %q, want 400 + path escapes root", p, wRec.Code, msg2)
		}
	}

	// 3) 根外那两份内容一字未改。
	for _, p := range []string{secret, filepath.Join(innerDir, "deep.md")} {
		data, err := os.ReadFile(p)
		if err != nil || strings.HasPrefix(string(data), "覆盖你") {
			t.Errorf("根外文件被动过: %q (%v)", data, err)
		}
	}

	// 4) 上传同样拦得住。
	upRec := httptest.NewRecorder()
	handleUpload(upRec, multipartUploadRequest(t, "/api/upload", map[string]string{"dir": "links"}, "x.md", "x"))
	if msg := decodeErrBody(t, upRec); upRec.Code != http.StatusBadRequest || msg != "path escapes root" {
		t.Fatalf("上传经目录链: 状态码 = %d, error = %q, want 400 + path escapes root", upRec.Code, msg)
	}

	// 5) 列表里不出现越界链子（出现也读不到，只会让人以为「列表里有、点开报错」）。
	listRec := httptest.NewRecorder()
	handleListFiles(listRec, httptest.NewRequest(http.MethodGet, "/api/files", nil))
	var resp struct {
		Files []fileMeta `json:"files"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("列表响应不是合法 JSON: %v (%s)", err, listRec.Body.String())
	}
	got := make([]string, 0, len(resp.Files))
	for _, f := range resp.Files {
		got = append(got, f.Path)
	}
	if strings.Join(got, ",") != "alias.md,real.md" {
		t.Fatalf("文件列表 = %v, want alias.md,real.md（根内的链子保留，越界的两条剪掉）", got)
	}

	// 6) 根内的链子不误伤：写 real.md，读 alias.md 拿到同一份内容。
	saveRec := httptest.NewRecorder()
	handleFile(saveRec, httptest.NewRequest(http.MethodPost, "/api/file?path=real.md", strings.NewReader("改过的正文")))
	if saveRec.Code != http.StatusOK {
		t.Fatalf("写根内稿件: 状态码 = %d (body: %s)", saveRec.Code, saveRec.Body.String())
	}
	aliasRec := httptest.NewRecorder()
	handleFile(aliasRec, httptest.NewRequest(http.MethodGet, "/api/file?path=alias.md", nil))
	if aliasRec.Code != http.StatusOK || !strings.Contains(aliasRec.Body.String(), "改过的正文") {
		t.Fatalf("根内链子被误伤: 状态码 = %d, body = %s", aliasRec.Code, aliasRec.Body.String())
	}
}
