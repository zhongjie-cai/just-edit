package main

// auth.go 的测试：登录（HTTP Basic）的配置读取、凭据解析、比较、中间件与状态接口。
// 后半部分借用 api_test 那套「真路由表 + 真 HTTP」的壳子，锁住「所有 /api/* 都要登录」这条对外契约。
//
// 跑法（必须带 -gcflags=all=-l）：
//
//	go test -count=1 -gcflags=all=-l -run TestAuth ./...

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// withLogin 把包级登录配置临时换成给定值，用例结束自动还原。
// （环境变量用 t.Setenv，Go 自己保证不会与并行用例打架；本项目所有测试都不并行，因为打桩改的是机器码。）
func withLogin(t *testing.T, enabled bool, user, pass string) {
	t.Helper()
	oldEnabled, oldUser, oldPass := authEnabled, authUser, authPass
	authEnabled, authUser, authPass = enabled, user, pass
	t.Cleanup(func() { authEnabled, authUser, authPass = oldEnabled, oldUser, oldPass })
}

// basicHeaderFor 造一条 Authorization 值；用户名口令按 UTF-8 编码（前端 btoa 之前也是先转 UTF-8）。
func basicHeaderFor(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// ---------------- setupLogin：环境变量开关 ----------------

// 测：两个都非空 → 启用，并把用户名口令读进包级配置。
func TestSetupLogin_bothSetEnables(t *testing.T) {
	if !setupLogin("editor", "p@ss 词") {
		t.Fatal("用户名与口令都非空时应当启用登录")
	}
	if authUser != "editor" || authPass != "p@ss 词" {
		t.Fatalf("读进来的凭据不对: user=%q pass=%q", authUser, authPass)
	}
	if !authEnabled {
		t.Fatal("authEnabled 应为 true")
	}
}

// 测：用户名两侧空格会被清掉（复制粘贴常带空格）；口令**不**清（空格可能是口令的一部分）。
func TestSetupLogin_trimsUserOnly(t *testing.T) {
	if !setupLogin("  editor  ", " p@ss ") {
		t.Fatal("应当启用登录")
	}
	if authUser != "editor" {
		t.Fatalf("用户名应当 trim: %q", authUser)
	}
	if authPass != " p@ss " {
		t.Fatalf("口令不该被 trim: %q", authPass)
	}
}

// 表驱动：只给一个 / 两个都不给 → 一律不启用（半套配置等于谁也进不来，明确失败比静默锁死好）。
func TestSetupLogin_halfConfiguredStaysOff(t *testing.T) {
	cases := []struct {
		name string
		user string
		pass string
	}{
		{"只给用户名", "editor", ""},
		{"用户名只有空格", "   ", "secret"},
		{"只给口令", "", "secret"},
		{"两个都不给", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if setupLogin(c.user, c.pass) {
				t.Fatalf("半套配置不该启用登录: user=%q pass=%q", c.user, c.pass)
			}
			if authEnabled {
				t.Fatal("authEnabled 应为 false")
			}
		})
	}
}

// 测：来源优先级「命令行参数 > 环境变量」，用户名与口令各取各的；
// 环境变量里的空白按「未设置」处理（与 root / addr / frpc-config 同一条口径）。
// 需要「前后带空格的口令」就走 -password：参数值不会被裁边。
func TestLoginValues_precedence(t *testing.T) {
	t.Setenv(envLoginUser, "env-user")
	t.Setenv(envLoginPass, "env pass")

	if u, p := loginValues("", ""); u != "env-user" || p != "env pass" {
		t.Fatalf("参数留空时应当落到环境变量: user=%q pass=%q", u, p)
	}
	if u, p := loginValues("flag-user", "flag-pass"); u != "flag-user" || p != "flag-pass" {
		t.Fatalf("参数应当盖过环境变量: user=%q pass=%q", u, p)
	}
	// 一边给参数、一边只有环境变量：两项各自独立解析，不会出现「参数把另一项也清空」。
	if u, p := loginValues("flag-user", ""); u != "flag-user" || p != "env pass" {
		t.Fatalf("混合来源不对: user=%q pass=%q", u, p)
	}
	if u, p := loginValues("", "  spaced  "); u != "env-user" || p != "  spaced  " {
		t.Fatalf("参数给的口令不该被裁边: user=%q pass=%q", u, p)
	}

	t.Setenv(envLoginUser, "   ")
	t.Setenv(envLoginPass, "")
	if u, p := loginValues("", ""); u != "" || p != "" {
		t.Fatalf("环境变量只有空白时应视为未设置: user=%q pass=%q", u, p)
	}
}

// 锁一条安全性质：`-password` 这个 flag 的默认值必须写死成空串。
// 别的参数都把环境变量当默认值（于是 `-h` 会打印出当前生效值），口令要是也这么写，
// `just-edit -h` 就会把环境变量里的明文口令印出来 —— 这条一旦改动，测试必须红。
// 用户名不是秘密，`-login` 保留「默认值 = 环境变量」的写法，顺带钉住两个参数确实注册了。
func TestMain_passwordFlagDefaultNeverLeaksEnv(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("读 main.go 失败: %v", err)
	}
	code := string(src)
	if !regexp.MustCompile(`flag\.StringVar\(&loginPass,\s*flagLoginPass,\s*""`).MatchString(code) {
		t.Fatal(`-password 的 flag 默认值必须是空串（不能取环境变量），否则 -h 会打印出口令`)
	}
	if !regexp.MustCompile(`flag\.StringVar\(&loginUser,\s*flagLoginUser,\s*envOr\(envLoginUser, ""\)`).MatchString(code) {
		t.Fatal(`-login应当注册为「默认值取 JUST_EDIT_LOGIN_USER」，与其它参数同一套优先级写法`)
	}
	if !regexp.MustCompile(`setupLogin\(loginUser,\s*loginPass\)`).MatchString(code) {
		t.Fatal("main 里必须把合并好的用户名与口令交给 setupLogin")
	}
	// 日志里只允许出现 authUser，不能把 authPass 打进启动日志。
	if regexp.MustCompile(`log\.Printf\([^)]*authPass`).MatchString(code) {
		t.Fatal("启动日志里不允许出现口令")
	}
}

// ---------------- loginRequiredFor：保护范围 ----------------

// 表驱动：/api/* 要登录；/healthz 与 /api/auth-status 豁免；静态资源不保护。
func TestLoginRequiredFor_scope(t *testing.T) {
	cases := []struct {
		path string
		want bool
		why  string
	}{
		{"/healthz", false, "存活探针不含稿件数据"},
		{"/api/auth-status", false, "前端要先问要不要登录"},
		{"/api/files", true, "稿件列表是数据"},
		{"/api/file", true, "正文"},
		{"/api/annotations/add", true, "标注写入"},
		{"/api/export/json", true, "导出"},
		{"/api/upload", true, "上传"},
		{"/api/git/status", true, "git 信息"},
		{"/api/frp/status", true, "隧道状态"},
		{"/api/definitely-not-registered", true, "没注册的 /api/ 也要先过登录，不能白送探测面"},
		{"/", false, "登录框本身是前端的一部分"},
		{"/index.html", false, "静态资源"},
		{"/js/app.js", false, "静态资源"},
		{"/css/style.css", false, "静态资源"},
	}
	for _, c := range cases {
		if got := loginRequiredFor(c.path); got != c.want {
			t.Errorf("loginRequiredFor(%q) = %v, want %v（%s）", c.path, got, c.want, c.why)
		}
	}
}

// ---------------- basicCredentials：Authorization 解析 ----------------

// 测：合规写法都能取出来（scheme 大小写不敏感、UTF-8 凭据、口令里带冒号、头两侧带空格）。
func TestBasicCredentials_validShapes(t *testing.T) {
	cases := []struct {
		header   string
		wantUser string
		wantPass string
	}{
		{basicHeaderFor("editor", "secret"), "editor", "secret"},
		{"basic " + base64.StdEncoding.EncodeToString([]byte("a:b")), "a", "b"},
		{"BASIC " + base64.StdEncoding.EncodeToString([]byte("编辑:p@ss 词")), "编辑", "p@ss 词"},
		{basicHeaderFor("u", "a:b:c"), "u", "a:b:c"}, // 口令里的冒号原样保留
		{basicHeaderFor("u", ""), "u", ""},           // 空口令也是合规形状（能不能匹配是另一回事）
		{"  " + basicHeaderFor("u", "p") + "  ", "u", "p"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/api/files", nil)
		r.Header.Set("Authorization", c.header)
		user, pass, ok := basicCredentials(r)
		if !ok {
			t.Errorf("header=%q 应当解析成功", c.header)
			continue
		}
		if user != c.wantUser || pass != c.wantPass {
			t.Errorf("header=%q 解析成 user=%q pass=%q, want %q / %q", c.header, user, pass, c.wantUser, c.wantPass)
		}
	}
}

// 表驱动：不合规写法一律「没有凭据」，且绝不 panic。
func TestBasicCredentials_invalidShapes(t *testing.T) {
	cases := []struct {
		name   string
		header string
		ok     bool // 期望是否算「有凭据」
	}{
		{"没有头", "", false},
		{"只有 scheme 没有料", "Basic", false},
		{"scheme 不对", "Bearer abcdef", false},
		{"整个头里没有空格", "abcdef", false},
		{"base64 坏了", "Basic not!!base64", false},
		{"base64 里缺冒号", "Basic " + base64.StdEncoding.EncodeToString([]byte("nocolon")), false},
		{"空用户名空口令（形状合法）", "Basic " + base64.StdEncoding.EncodeToString([]byte(":")), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/files", nil)
			if c.header != "" {
				r.Header.Set("Authorization", c.header)
			}
			user, pass, ok := basicCredentials(r)
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v（user=%q pass=%q）", ok, c.ok, user, pass)
			}
		})
	}
}

// ---------------- credentialsMatch：定长时间比较 ----------------

func TestCredentialsMatch_matrix(t *testing.T) {
	withLogin(t, true, "editor", "s3cret")
	cases := []struct {
		user, pass string
		want       bool
		why        string
	}{
		{"editor", "s3cret", true, "对"},
		{"editor", "wrong", false, "口令错"},
		{"other", "s3cret", false, "用户名错"},
		{"", "", false, "两个都空（对应 Basic ：的合法形状，仍不能放行）"},
		{"", "s3cret", false, "用户名空"},
		{"editor", "", false, "口令空"},
		{"Editor", "s3cret", false, "用户名区分大小写"},
	}
	for _, c := range cases {
		if got := credentialsMatch(c.user, c.pass); got != c.want {
			t.Errorf("credentialsMatch(%q,%q) = %v, want %v（%s）", c.user, c.pass, got, c.want, c.why)
		}
	}
}

// ---------------- withAuth / requireLogin：中间件行为 ----------------

// 测：没启用登录时中间件直通（默认部署行为与加这个功能之前完全一致）。
func TestWithAuth_disabledIsPassthrough(t *testing.T) {
	withLogin(t, false, "", "")
	called := false
	h := withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/files", nil))
	if !called || rec.Code != http.StatusTeapot {
		t.Fatalf("未启用登录时应当直通: called=%v code=%d", called, rec.Code)
	}
}

// 测：启用后豁免路径直通；其它 /api/* 缺凭据或凭据不对都是 401 + Basic 挑战头 + 单一字段的 JSON 错误体。
func TestWithAuth_exemptAndRejections(t *testing.T) {
	withLogin(t, true, "editor", "s3cret")
	h := withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))

	for _, p := range []string{"/healthz", "/api/auth-status", "/", "/js/app.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("豁免路径 %s 不该被挡: code=%d", p, rec.Code)
		}
	}

	rejects := []struct {
		name   string
		header string
	}{
		{"缺 Authorization", ""},
		{"scheme 不对", "Bearer x"},
		{"base64 坏", "Basic %%%"},
		{"用户名对口令错", basicHeaderFor("editor", "nope")},
		{"用户名错口令对", basicHeaderFor("nope", "s3cret")},
	}
	for _, c := range rejects {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/files", nil)
			if c.header != "" {
				r.Header.Set("Authorization", c.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("code = %d, want 401", rec.Code)
			}
			// 这些是「页内 fetch」形状的请求（没有 Sec-Fetch-Mode: navigate，Accept 也不索要 text/html）：
			// 刻意不发 WWW-Authenticate 挑战，否则 Chrome 会去弹它自己的认证框，
			// fetch 的 Promise 不 settle，前端那句「用户名或口令不对」就写不出来。
			if got := rec.Header().Get("WWW-Authenticate"); got != "" {
				t.Errorf("页内请求形状的 401 不该带 Basic 挑战头，实际 %q", got)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("错误体不是 JSON: %v (%s)", err, rec.Body.String())
			}
			if body["error"] != "login required" || len(body) != 1 {
				t.Errorf("错误体形状不对: %v", body)
			}
		})
	}
}

// 测：Basic 挑战只给「导航」请求（人在地址栏直接打开 /api/…），页内 fetch / XHR / API 客户端只拿 401 + JSON。
// 这条不是讲究，是登录框能不能工作的关键：带 WWW-Authenticate 的 401 会让 Chrome 去弹它自己的认证对话框，
// 而对话框弹不出来时（无头、或页面不允许）fetch 的 Promise 永远不 settle ——
// 结果就是「用户名或口令不对」写不出来、api() 里 401 → 退回登录遮罩的兜底也进不去。
func TestRequireLogin_challengeOnlyForNavigations(t *testing.T) {
	withLogin(t, true, "editor", "s3cret")
	h := withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	cases := []struct {
		name          string
		fetchMode     string
		accept        string
		wantChallenge bool
	}{
		{"地址栏直接打开", "navigate", "text/html,application/xhtml+xml", true},
		{"只有 Accept 要 html 的老浏览器", "", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", true},
		{"Accept 里 TEXT/HTML 大写混着写", "", "Text/HTML;q=0.9,*/*", true},
		{"Sec-Fetch-Mode 大小写混着写", "Navigate", "*/*", true},
		{"页内 fetch（cors + */*）", "cors", "*/*", false},
		{"页内 fetch 不带 Accept", "cors", "", false},
		{"页内 no-cors 请求", "no-cors", "*/*", false},
		{"命令行 curl 默认 Accept", "", "*/*", false},
		{"什么头都不带", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/files", nil)
			if c.fetchMode != "" {
				r.Header.Set("Sec-Fetch-Mode", c.fetchMode)
			}
			if c.accept != "" {
				r.Header.Set("Accept", c.accept)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("code = %d, want 401", rec.Code)
			}
			got := rec.Header().Get("WWW-Authenticate")
			if c.wantChallenge && !strings.HasPrefix(got, `Basic realm="just-edit"`) {
				t.Errorf("%s：导航请求应当带 Basic 挑战，实际 %q", c.name, got)
			}
			if !c.wantChallenge && got != "" {
				t.Errorf("%s：非导航请求不该带挑战（会让页内 fetch 挂死），实际 %q", c.name, got)
			}
			if body := rec.Body.String(); !strings.Contains(body, "login required") {
				t.Errorf("401 响应体应当仍是 login required 那一句，实际 %s", body)
			}
		})
	}
}

// 测：凭据对（含中文用户名口令）就放行到下一个 handler。
func TestWithAuth_acceptsValidUTF8Credentials(t *testing.T) {
	withLogin(t, true, "编辑", "p@ss 词")
	h := withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	r := httptest.NewRequest(http.MethodGet, "/api/files", nil)
	r.Header.Set("Authorization", basicHeaderFor("编辑", "p@ss 词"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200；body=%s", rec.Code, rec.Body.String())
	}
}

// 测：handleAuthStatus 只回答要不要登录、字段只有一个，并且带 GET-only 守卫。
func TestHandleAuthStatus_shapeAndGuard(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		withLogin(t, enabled, "editor", "s3cret")
		rec := httptest.NewRecorder()
		handleAuthStatus(rec, httptest.NewRequest(http.MethodGet, "/api/auth-status", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("enabled=%v code=%d", enabled, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("Content-Type = %q", ct)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("响应不是 JSON: %v", err)
		}
		if body["required"] != enabled || len(body) != 1 {
			t.Errorf("enabled=%v 响应体 = %v，只该有一个 required 字段", enabled, body)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		handleAuthStatus(rec, httptest.NewRequest(method, "/api/auth-status", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s code=%d, want 405", method, rec.Code)
		}
	}
}

// ---------------- 契约：所有 /api/* 都要登录（真路由表 + 真 HTTP）----------------

// authedGet / authedSend：带 Authorization 的真 HTTP 请求（apiEnv 的 helper 不带凭据，这里要带）。
func authedSend(t *testing.T, env *apiEnv, method, target, body string) *apiResp {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r, err := http.NewRequest(method, env.srv.URL+target, rd)
	if err != nil {
		t.Fatalf("%s %s 请求构造失败: %v", method, target, err)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", basicHeaderFor("editor", "s3cret"))
	res, err := env.client.Do(r)
	if err != nil {
		t.Fatalf("%s %s 请求失败: %v", method, target, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("读 %s 响应失败: %v", target, err)
	}
	return &apiResp{method: method, target: target, status: res.StatusCode, header: res.Header, body: data}
}

// 锁契约：启用登录后，除 /healthz 与 /api/auth-status 之外，每条注册过的接口不带凭据一律 401，
// 且带 WWW-Authenticate 挑战与 {"error":"login required"}；带对凭据就绝不再是 401。
// 清单用的是 apiPathsWant，新增接口忘了被保护会被这条直接抓到。
func TestAuth_Contract_EveryAPIEndpointRequiresLogin(t *testing.T) {
	env := newAPIEnv(t)
	withLogin(t, true, "editor", "s3cret")
	env.writeManuscript("a.md", "# A\n\n正文。\n")

	for _, p := range apiPathsWant {
		target := p
		switch p {
		case "/api/file", "/api/annotations", "/api/export/json", "/api/export/md":
			target = p + "?" + apiQ(map[string]string{"path": "a.md"})
		}
		exempt := p == "/healthz" || p == "/api/auth-status"
		resp := env.get(target)
		if exempt {
			if resp.status == http.StatusUnauthorized {
				t.Errorf("%s 是豁免路径却回了 401: %s", p, resp.text())
			}
			continue
		}
		msg := resp.needError(t, http.StatusUnauthorized, "login required")
		if msg == "" {
			t.Errorf("%s 的 401 响应体形状不对: %s", p, resp.text())
		}
		// 客户端是 API 请求形状（不带 Sec-Fetch-Mode / Accept），所以这里刻意**不该**有挑战头：
		// 带上之后 Chrome 会去弹原生认证框，页内 fetch 就永远不返回（详见 TestRequireLogin_challengeOnlyForNavigations）。
		if got := resp.header.Get("WWW-Authenticate"); got != "" {
			t.Errorf("%s：API 请求形状的 401 不该带 Basic 挑战，实际 %q", p, got)
		}
		if got := authedSend(t, env, http.MethodGet, target, ""); got.status == http.StatusUnauthorized {
			t.Errorf("%s 带上正确凭据后仍然 401: %s", p, got.text())
		}
	}

	// 同一条链上，「地址栏直接打开」这种导航形状仍然拿到挑战：便利保留，但只限导航。
	// 直接打在 srv.Config.Handler 上，走的就是 main.go 那条 withCORS(withAuth(mux))。
	nav := httptest.NewRequest(http.MethodGet, "/api/files", nil)
	nav.Header.Set("Sec-Fetch-Mode", "navigate")
	nav.Header.Set("Accept", "text/html,application/xhtml+xml")
	navRec := httptest.NewRecorder()
	env.srv.Config.Handler.ServeHTTP(navRec, nav)
	if navRec.Code != http.StatusUnauthorized {
		t.Fatalf("导航请求 code = %d, want 401", navRec.Code)
	}
	if got := navRec.Header().Get("WWW-Authenticate"); !strings.HasPrefix(got, `Basic realm="just-edit"`) {
		t.Errorf("导航请求应当带 Basic 挑战，实际 %q", got)
	}
}

// 测：凭据正确时读写链路语义不变（列表、正文、标注写入、非法参数 400），CORS 三件套仍在。
func TestAuth_Contract_ValidCredentialsRestoreNormalSemantics(t *testing.T) {
	env := newAPIEnv(t)
	withLogin(t, true, "editor", "s3cret")
	env.writeManuscript("a.md", "# A\n\n正文。\n")

	resp := authedSend(t, env, http.MethodGet, "/api/files", "")
	resp.needStatus(t, http.StatusOK)
	resp.needJSON(t)
	resp.needCORS(t)

	authedSend(t, env, http.MethodGet, "/api/file?"+apiQ(map[string]string{"path": "a.md"}), "").
		needStatus(t, http.StatusOK)

	authedSend(t, env, http.MethodPost, "/api/annotations/add?"+apiQ(map[string]string{"path": "a.md"}),
		`{"type":"highlight","range":{"start":2,"end":4,"text":"正文"}}`).
		needStatus(t, http.StatusOK)

	// 登录中间件不改变既有错误语义：非法 type 仍是 400，不是 401 也不是 500。
	authedSend(t, env, http.MethodPost, "/api/annotations/add?"+apiQ(map[string]string{"path": "a.md"}),
		`{"type":"bogus","range":{"start":2,"end":4,"text":"正文"}}`).
		needError(t, http.StatusBadRequest, "invalid type")
}

// ---------------- logNameSafe：空占位 / 控制字符折叠 / 限长 ----------------

func TestLogNameSafe_EmptyControlCharsAndCap(t *testing.T) {
	if got := logNameSafe(""); got != "（空）" {
		t.Errorf("空用户名要用占位，实际 %q", got)
	}
	// 制表 / 换行 / DEL / SOH 全部折成空格：对端递来的长度与内容不许把一行日志变成两行。
	if got := logNameSafe("na\tme\nwith\x7fctl\x01"); got != "na me with ctl " {
		t.Errorf("控制字符要折成空格（防日志注入），实际 %q", got)
	}
	if got := logNameSafe(strings.Repeat("x", 100)); len(got) != 64 {
		t.Errorf("纯 ASCII 应封顶 64 字节，实际 %d", len(got))
	}
	// 多字节按整个 rune 写：63 B 时还不满 64，再写进一个整个 rune（66 B）才收口 —— 不许截半字。
	// 「很长的名字」5 字 × 3 B：4 组（60 B）+「很」「长」两字 = 66 B 收口。
	if got, want := logNameSafe(strings.Repeat("很长的名字", 50)), strings.Repeat("很长的名字", 4)+"很长"; got != want {
		t.Errorf("多字节截断要落在整个 rune 边界，实际 %q（%d B）", got, len(got))
	}
}
