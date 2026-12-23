package main

// API 契约测试的公共设施（只被 api_test.go 用）。
//
// 思路：把「线上的整条链」原样挂起来 —— withCORS(withAuth(newMux(static))) 放进 httptest.Server，
// 然后用真 http.Client 发真请求，从客户端视角断言「方法 × 状态码 × 响应体形状 × 错误语义」。
// 中间件顺序与 main.go 一致；没配登录时 withAuth 是直通的，所以既有契约断言不受影响，
// 而 auth_test.go 里那两条契约用例正是把 authEnabled 打开来跑同一台服务器。
// handler 内部各分支已由 main_test.go / documents_test.go / annotations_test.go /
// git_http_test.go / frpc_test.go 逐个覆盖，这里刻意不重复那些断言。
//
// 状态隔离：稿件根目录、isGitRepo、gitCredStore、frpc 全部状态都在用例结束时还原
// （t.Cleanup，LIFO：先关服务器，再还原包级变量）。禁止 t.Parallel()
// —— gomocker 打的是进程级机器码。
//
// 跑法（必须带 -gcflags=all=-l，否则打桩不生效）：
//
//	go test -count=2 -gcflags=all=-l -coverprofile=coverage_api.out ./...

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// ---------------- 环境 ----------------

// apiEnv 一套完整的 API 契约测试环境：真临时稿件根 + 线上同款路由表 + 真 HTTP 客户端。
type apiEnv struct {
	t      *testing.T
	srv    *httptest.Server
	mux    *http.ServeMux // 仅用于路由表自省（mux.Handler(r) 查 pattern），不用它直连 handler
	root   string         // 稿件根目录（包级 rootDir 已指向这里）
	client *http.Client
}

// apiSnapshotGlobals 快照并复位 API 层会读到的包级状态：rootDir / isGitRepo / gitCredStore / frpc。
// 还原顺序：t.Cleanup 是 LIFO，所以这里先注册状态还原、最后注册服务器关闭（见 newAPIEnvWithStaticAt），
// 保证「服务器先关干净、状态后还原」。
func apiSnapshotGlobals(t *testing.T, root string) {
	t.Helper()
	oldRoot := rootDir
	rootDir = root
	t.Cleanup(func() { rootDir = oldRoot })
	// withGitRepo / withCredStore / setupFrpcGlobals 来自 git_test.go、frpc_test.go（同包复用，不改它们）。
	withGitRepo(t, false)
	withCredStore(t, nil)
	setupFrpcGlobals(t)
	// 登录默认关闭。auth_test.go 里的用例用 withLogin 自己开、自己还原；这里再兜一道，
	// 免得某个用例漏还原就把后面的契约测试全变成 401。
	withLogin(t, false, "", "")
}

// newAPIEnv 默认环境：静态目录为空目录（只为让 "/" 兜底成 404，方便区分「没路由到」）。
func newAPIEnv(t *testing.T) *apiEnv {
	t.Helper()
	return newAPIEnvWithStatic(t, os.DirFS(t.TempDir()))
}

// newAPIEnvWithStatic 用给定静态 FS 起服务（可传 fs.Sub(staticFolder, "static") 顺带验前端首页）。
func newAPIEnvWithStatic(t *testing.T, static fs.FS) *apiEnv {
	t.Helper()
	return newAPIEnvWithStaticAt(t, static, t.TempDir())
}

// newAPIEnvWithStaticAt 用调用方指定的稿件根起服务（需要「根外面的真文件」做穿越靶子时用）。
func newAPIEnvWithStaticAt(t *testing.T, static fs.FS, root string) *apiEnv {
	t.Helper()
	// 生产启动时会先 MkdirAll(rootDir/.just-edit)，契约测试保持一致的前置条件。
	if err := os.MkdirAll(filepath.Join(root, ".just-edit"), 0o755); err != nil {
		t.Fatalf("准备稿件根失败 %s: %v", root, err)
	}
	apiSnapshotGlobals(t, root)
	mux := newMux(static)
	srv := httptest.NewServer(withCORS(withAuth(mux)))
	t.Cleanup(srv.Close) // 最后注册 → 最先执行：服务器关掉后不会再有 handler 在跑
	return &apiEnv{t: t, srv: srv, mux: mux, root: root, client: srv.Client()}
}

// base 返回稿件根之外、但同一个测试负责清理的目录（路径穿越靶子放这里）。
func (e *apiEnv) base() string { return filepath.Dir(e.root) }

// abs 稿件根下相对路径 → 绝对路径。
func (e *apiEnv) abs(rel string) string { return filepath.Join(e.root, filepath.FromSlash(rel)) }

// writeManuscript 在稿件根下写一个真稿件文件（自动建父目录）。
func (e *apiEnv) writeManuscript(rel, content string) {
	e.t.Helper()
	p := e.abs(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatalf("建目录失败 %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatalf("写稿件失败 %s: %v", p, err)
	}
}

// readRoot 读稿件根下文件，用于「断言完读磁盘核对」。
func (e *apiEnv) readRoot(rel string) string {
	e.t.Helper()
	data, err := os.ReadFile(e.abs(rel))
	if err != nil {
		e.t.Fatalf("读根下文件失败 %s: %v", rel, err)
	}
	return string(data)
}

// annotationsDiskPath 按对外契约自己算出 .just-edit 下的标注文件名（刻意不调 annotationFilePath /
// annotationFileBase，否则等于用被测实现验证被测实现）。
//
// 现行契约（API.md / DESIGN.md 的标注落盘一节）：
//
//		<可读转义（超 64 字节则按字符边界截断）>.<hash8>.annotations.json
//
//	  - 身份串：fileRel 先按 resolve 的口径归一（`\` 等同 `/`）；
//	  - 转义：`/` → %2F；`< > : " \ | ? *`、`%`、空格与控制字符 → %XX；UTF-8 高位字节（中文稿件名）原样；
//	  - 第一段（到第一个 `.` 为止，忽略大小写）命中 Windows 保留名时转义首字节（CON.md → %43ON.md）；
//	  - hash8 = sha256(小写身份串) 前 4 字节的十六进制。
//
// 旧的 `/` → `__` 编码只用于读兜底与写盘迁移，见 legacyAnnotationsDiskPath。
func (e *apiEnv) annotationsDiskPath(fileRel string) string {
	return filepath.Join(e.root, ".just-edit", annotationNameContract(fileRel))
}

// annotationNameContract 是上面那份契约在测试侧的独立实现。
func annotationNameContract(fileRel string) string {
	key := strings.ReplaceAll(filepath.ToSlash(fileRel), "\\", "/")

	var enc strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c >= 0x80 || (c > 0x20 && c < 0x7f && c != '%' && strings.IndexByte(`<>:"\|?*/`, c) < 0) {
			enc.WriteByte(c)
			continue
		}
		enc.WriteString(fmt.Sprintf("%%%02X", c))
	}
	s := enc.String()

	stem := s
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	if isReservedStemContract(strings.ToLower(stem)) {
		s = fmt.Sprintf("%%%02X", s[0]) + s[1:]
	}
	if len(s) > 64 {
		cut := 64
		if s[cut-1] == '%' {
			cut--
		} else if s[cut-2] == '%' {
			cut -= 2
		}
		for cut > 0 && s[cut] >= 0x80 && s[cut] < 0xC0 {
			cut--
		}
		s = s[:cut]
	}
	sum := sha256.Sum256([]byte(strings.ToLower(key)))
	return s + "." + hex.EncodeToString(sum[:4]) + ".annotations.json"
}

func isReservedStemContract(lower string) bool {
	switch lower {
	case "con", "prn", "aux", "nul",
		"com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
		"lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9":
		return true
	}
	return false
}

// legacyAnnotationsDiskPath 是**旧**编码（`/` 换成 `__`）的落盘名：只用来给「存量读兜底 +
// 写盘自动迁移」那组用例播种子文件，别把它当现行契约。
func (e *apiEnv) legacyAnnotationsDiskPath(fileRel string) string {
	base := strings.ReplaceAll(filepath.ToSlash(fileRel), "/", "__")
	return filepath.Join(e.root, ".just-edit", base+".annotations.json")
}

// readAnnotationsDisk 读标注文件原文；文件不存在时返回 ok=false（不判失败）。
func (e *apiEnv) readAnnotationsDisk(fileRel string) (string, bool) {
	e.t.Helper()
	data, err := os.ReadFile(e.annotationsDiskPath(fileRel))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		e.t.Fatalf("读标注文件失败: %v", err)
	}
	return string(data), true
}

// mustReadAnnotationsDisk 标注文件必须存在，返回原文。
func (e *apiEnv) mustReadAnnotationsDisk(fileRel string) string {
	e.t.Helper()
	s, ok := e.readAnnotationsDisk(fileRel)
	if !ok {
		e.t.Fatalf("标注文件没落盘: %s", e.annotationsDiskPath(fileRel))
	}
	return s
}

// writeAnnotationsDisk 直接往 .just-edit 下的标注文件写原文。
// 「全修」批次 2 起 /api/file 再也碰不到保留目录，测试要造「外部（非本服务）写进来的标注存储」
// 就只能走磁盘这一条路 —— 这正好也更接近现实里的外部编辑者。
func (e *apiEnv) writeAnnotationsDisk(fileRel, content string) {
	e.t.Helper()
	p := e.annotationsDiskPath(fileRel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatalf("建 .just-edit 目录失败: %v", err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatalf("写标注文件失败 %s: %v", p, err)
	}
}

// rootHasFileWithText 在稿件根下递归找「内容里含指定子串」的文件，用于断言密钥不落盘。
func (e *apiEnv) rootHasFileWithText(needle string) string {
	e.t.Helper()
	var hit string
	err := filepath.Walk(e.root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(p)
		if rerr == nil && bytes.Contains(data, []byte(needle)) {
			hit = p
		}
		return nil
	})
	if err != nil {
		e.t.Fatalf("遍历稿件根失败: %v", err)
	}
	return hit
}

// rootFileNames 稿件根下全部文件（相对路径、正斜杠、排序），用于断言「没多出别的东西」。
func (e *apiEnv) rootFileNames() []string {
	e.t.Helper()
	var out []string
	err := filepath.Walk(e.root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(e.root, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		e.t.Fatalf("遍历稿件根失败: %v", err)
	}
	sort.Strings(out)
	return out
}

// routePatternFor 路由表自省：只问 ServeMux「这个请求会被派给哪条 pattern」，不执行 handler。
// 用它区分「路由到了自己的 handler」和「掉进 "/" 静态兜底」。
func (e *apiEnv) routePatternFor(method, target string) string {
	e.t.Helper()
	_, pattern := e.mux.Handler(httptest.NewRequest(method, target, nil))
	return pattern
}

// apiQ 按 URL 规则编码查询参数（路径穿越靶子里的 ../ 必须先编码，
// 否则可能被客户端/服务端提前规整，测的就不是后端那一层了）。
func apiQ(kv map[string]string) string {
	v := url.Values{}
	for k, val := range kv {
		v.Set(k, val)
	}
	return v.Encode()
}

// ---------------- 发请求 ----------------

// apiResp 一次真 HTTP 往返的结果。
type apiResp struct {
	method string
	target string
	status int
	header http.Header
	body   []byte
}

func (r *apiResp) text() string { return string(r.body) }

// send 用真 http.Client 发请求，并在这里就把契约 1 的 CORS 三件套断言掉：
// 本文件里每一个请求都自动锁「每个响应都带 Access-Control-Allow-Origin/Methods/Headers」。
func (e *apiEnv) send(method, target string, body io.Reader, contentType string) *apiResp {
	return e.sendWithHeader(method, target, body, contentType, nil)
}

// sendWithHeader 与 send 同一条链，只是可以多带几个请求头（正文水位 `If-Content-Hash` 这类）。
// 契约 1 的 CORS 三件套照样在这里统一断言，不带水位的老用例一行都不用改。
func (e *apiEnv) sendWithHeader(method, target string, body io.Reader, contentType string, extra http.Header) *apiResp {
	e.t.Helper()
	if !strings.HasPrefix(target, "/") {
		e.t.Fatalf("target 必须以 / 开头的站内路径, got %q", target)
	}
	req, err := http.NewRequest(method, e.srv.URL+target, body)
	if err != nil {
		e.t.Fatalf("构造请求失败 %s %s: %v", method, target, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, vs := range extra {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	res, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s 请求失败: %v", method, target, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		e.t.Fatalf("读取 %s %s 的响应体失败: %v", method, target, err)
	}
	resp := &apiResp{method: method, target: target, status: res.StatusCode, header: res.Header, body: data}
	resp.needCORS(e.t)
	return resp
}

func (e *apiEnv) get(target string) *apiResp     { return e.send(http.MethodGet, target, nil, "") }
func (e *apiEnv) options(target string) *apiResp { return e.send(http.MethodOptions, target, nil, "") }

// postJSON 以 application/json 发 POST（接口层的常态）。
func (e *apiEnv) postJSON(target, body string) *apiResp {
	return e.send(http.MethodPost, target, strings.NewReader(body), "application/json")
}

// postRaw 以任意 Content-Type 发 POST（保存稿件正文用 text/plain，制造非法 multipart 用别的）。
func (e *apiEnv) postRaw(target string, body io.Reader, contentType string) *apiResp {
	return e.send(http.MethodPost, target, body, contentType)
}

// upload 构造 multipart/form-data 上传请求。fileName 为 "" 表示不带 file 字段。
func (e *apiEnv) upload(target string, fields map[string]string, fileName string, content []byte) *apiResp {
	e.t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if fileName != "" || content != nil {
		fw, err := w.CreateFormFile("file", fileName)
		if err != nil {
			e.t.Fatalf("构造 multipart 失败: %v", err)
		}
		if _, err := fw.Write(content); err != nil {
			e.t.Fatalf("写 multipart 内容失败: %v", err)
		}
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			e.t.Fatalf("写 multipart 字段失败: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		e.t.Fatalf("收尾 multipart 失败: %v", err)
	}
	return e.send(http.MethodPost, target, &buf, w.FormDataContentType())
}

// ---------------- 断言 ----------------

// truncate 把响应体压成一行短文本，失败信息里好用。
func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", `\n`)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func apiKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// needCORS 契约 1：每个响应都必须带这四个 CORS 头，取值一字不差。
func (r *apiResp) needCORS(t *testing.T) {
	t.Helper()
	want := map[string]string{
		"Access-Control-Allow-Origin":   "*",
		"Access-Control-Allow-Methods":  "GET, POST, OPTIONS",
		"Access-Control-Allow-Headers":  "Content-Type, Authorization, If-Content-Hash",
		"Access-Control-Expose-Headers": "X-Content-Hash",
	}
	for k, v := range want {
		if got := r.header.Get(k); got != v {
			t.Errorf("%s %s: 响应头 %s = %q, want %q（withCORS 必须给每个响应都加上）", r.method, r.target, k, got, v)
		}
	}
}

func (r *apiResp) needStatus(t *testing.T, want int) *apiResp {
	t.Helper()
	if r.status != want {
		t.Fatalf("%s %s: 状态码 = %d, want %d；响应体 = %s", r.method, r.target, r.status, want, truncate(r.text(), 300))
	}
	return r
}

// needNoServerError 契约 2：方法/参数层面的误用在 HTTP 层绝不能变成 500。
func (r *apiResp) needNoServerError(t *testing.T) *apiResp {
	t.Helper()
	if r.status >= 500 {
		t.Errorf("%s %s: 出现 5xx（%d），响应体 = %s", r.method, r.target, r.status, truncate(r.text(), 300))
	}
	return r
}

// needJSON 断言 Content-Type 是 JSON，并把响应体解析成对象。
func (r *apiResp) needJSON(t *testing.T) map[string]any {
	t.Helper()
	ct := r.header.Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s %s: Content-Type = %q, want application/json…；响应体 = %s", r.method, r.target, ct, truncate(r.text(), 300))
	}
	var v map[string]any
	if err := json.Unmarshal(r.body, &v); err != nil {
		t.Fatalf("%s %s: 响应体不是 JSON 对象: %v (%s)", r.method, r.target, err, truncate(r.text(), 300))
	}
	return v
}

// needError 断言错误语义：状态码 + 响应体只有 {"error":"…"} 一个字段。
// wantContains 用于锁错误文案里的关键信息（可选）。返回 error 文案。
func (r *apiResp) needError(t *testing.T, wantStatus int, wantContains ...string) string {
	t.Helper()
	r.needStatus(t, wantStatus)
	obj := r.needJSON(t)
	if len(obj) != 1 {
		t.Fatalf("%s %s: 错误响应应只有 error 一个字段, 实际 %v", r.method, r.target, apiKeys(obj))
	}
	msg, ok := obj["error"].(string)
	if !ok || msg == "" {
		t.Fatalf("%s %s: 错误响应缺少非空字符串 error 字段: %s", r.method, r.target, truncate(r.text(), 300))
	}
	for _, s := range wantContains {
		if !strings.Contains(msg, s) {
			t.Errorf("%s %s: error 文案 %q 不含 %q", r.method, r.target, msg, s)
		}
	}
	return msg
}

// needKeys 断言 JSON 对象的字段集合「恰好」是 want（多一个少一个都算契约漂移）。
func needKeys(t *testing.T, obj map[string]any, want ...string) {
	t.Helper()
	got := apiKeys(obj)
	sort.Strings(want)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("字段集合 = %v, want 恰好 %v", got, want)
	}
}

// needGitError 断言 git 失败响应的契约（批次 3 起）：状态码 + 恰好 {error, category} 两个字段、
// category 是指望的那一档、error 文案含指定片段。返回 error 文案。
// 用它而不是 needError：git 的失败响应从「只有 error」变成「error + category」（字段只增不减）。
func (r *apiResp) needGitError(t *testing.T, wantStatus int, wantCategory string, wantContains ...string) string {
	t.Helper()
	r.needStatus(t, wantStatus)
	obj := r.needJSON(t)
	needKeys(t, obj, "error", "category")
	msg, ok := obj["error"].(string)
	if !ok || msg == "" {
		t.Fatalf("%s %s: git 失败响应缺少非空字符串 error 字段: %s", r.method, r.target, truncate(r.text(), 300))
	}
	if got, _ := obj["category"].(string); got != wantCategory {
		t.Errorf("%s %s: category = %q, want %q（响应体 %s）", r.method, r.target, got, wantCategory, truncate(r.text(), 300))
	}
	for _, s := range wantContains {
		if !strings.Contains(msg, s) {
			t.Errorf("%s %s: error 文案 %q 不含 %q", r.method, r.target, msg, s)
		}
	}
	return msg
}

// needNoKeys 断言某些字段根本不该出现（omitempty 语义也是契约的一部分）。
func needNoKeys(t *testing.T, obj map[string]any, banned ...string) {
	t.Helper()
	for _, k := range banned {
		if _, ok := obj[k]; ok {
			t.Errorf("字段 %q 不该出现在响应里（实际字段: %v）", k, apiKeys(obj))
		}
	}
}

// needSecretFree 断言响应文本里没有任何敏感串。
func (r *apiResp) needSecretFree(t *testing.T, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && bytes.Contains(r.body, []byte(s)) {
			t.Errorf("响应体泄漏了敏感串 %q: %s", s, truncate(r.text(), 400))
		}
	}
}

// needRFC3339Nano 断言字段是带小数秒的 RFC3339Nano 时间串并返回它。
// savedAt 这类并发水位必须是纳秒级：秒级精度下同一秒内的两次写入水位相同，
// 乐观并发检测就漏了。注意 time.Parse(time.RFC3339, …) 本身就容忍多余的小数秒，
// 所以光「能按 RFC3339 解析」证明不了精度，这里显式要求小数秒存在。
func needRFC3339Nano(t *testing.T, obj map[string]any, key string) string {
	t.Helper()
	v, ok := obj[key].(string)
	if !ok {
		t.Fatalf("字段 %q 不是字符串: %#v", key, obj[key])
	}
	if _, err := time.Parse(time.RFC3339Nano, v); err != nil {
		t.Fatalf("字段 %q = %q 不是合法 RFC3339Nano 时间: %v", key, v, err)
	}
	if !nanoFractionRe.MatchString(v) {
		t.Fatalf("字段 %q = %q 没有小数秒，水位精度退化成秒级了（want RFC3339Nano）", key, v)
	}
	return v
}

// nanoFractionRe 秒之后紧跟 ".数字" 才算带小数秒。
var nanoFractionRe = regexp.MustCompile(`:\d{2}\.\d+`)

// needSavedAtOnDisk 断言响应里的 savedAt 就是标注文件 mtime 的 RFC3339Nano（UTC），
// 也就是「客户端拿到的水位与磁盘真值一一对应」；顺带锁住小数秒精度。
func (e *apiEnv) needSavedAtOnDisk(obj map[string]any, fileRel string) string {
	e.t.Helper()
	got := needRFC3339Nano(e.t, obj, "savedAt")
	info, err := os.Stat(e.annotationsDiskPath(fileRel))
	if err != nil {
		e.t.Fatalf("stat 标注文件失败: %v", err)
	}
	want := info.ModTime().UTC().Format(time.RFC3339Nano)
	if got != want {
		e.t.Fatalf("savedAt = %q, want 磁盘 mtime %q", got, want)
	}
	return got
}

// needRFC3339 断言字段是 RFC3339 时间串并返回它。
func needRFC3339(t *testing.T, obj map[string]any, key string) string {
	t.Helper()
	v, ok := obj[key].(string)
	if !ok {
		t.Fatalf("字段 %q 不是字符串: %#v", key, obj[key])
	}
	if _, err := time.Parse(time.RFC3339, v); err != nil {
		t.Fatalf("字段 %q = %q 不是合法 RFC3339 时间: %v", key, v, err)
	}
	return v
}

// sameJSONText 深比较两个已解码的 JSON 值（map/slice 的 marshal 顺序是确定的）。
func sameJSONText(t *testing.T, a, b any, what string) bool {
	t.Helper()
	ta, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("序列化 %s 失败: %v", what, err)
	}
	tb, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("序列化 %s 失败: %v", what, err)
	}
	if string(ta) != string(tb) {
		t.Fatalf("%s 不一致:\n  实际 = %s\n  期望 = %s", what, ta, tb)
	}
	return true
}

// toStrList 把解码出来的 JSON 数组转成字符串切片（断言用）。
func toStrList(list []any) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		s, ok := v.(string)
		if !ok {
			return nil // 非字符串元素：让调用方的比较失败并打印原值
		}
		out = append(out, s)
	}
	return out
}

// apiRouteRe 从 main.go 源码里抓出全部注册的路由 pattern。
var apiRouteRe = regexp.MustCompile(`mux\.Handle(?:Func)?\("([^"]+)"`)

// routePatternsFromSource 读 main.go 源码取路由表，保证「测试里打的每一条，线上真的注册了」，
// 反过来线上新增路由时本测试会失败并提醒补上，不会静默漏测。
func routePatternsFromSource(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("读 main.go 取路由表失败: %v", err)
	}
	var out []string
	for _, m := range apiRouteRe.FindAllStringSubmatch(string(src), -1) {
		out = append(out, m[1])
	}
	if len(out) == 0 {
		t.Fatal("main.go 里没找到任何 mux.HandleFunc/Handle 注册，路由表抓取正则失效了")
	}
	return out
}

// wantDisposition 拼出导出接口应当发的下载头：ASCII 稿件名时兜底名与 filename* 内容一致，
// 但两条都必须在（filename*=UTF-8”… 才是真名，见 util.go 的 contentDisposition）。
func wantDisposition(name string) string {
	return `attachment; filename="` + name + `"; filename*=UTF-8''` + name
}
