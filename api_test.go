package main

// API 契约测试（不是 handler 单元测试）。
//
// 这里做的事只有一件：把线上那张路由表 withCORS(newMux(static)) 起成真的 httptest.Server，
// 用真 http.Client 把每一条接口打一遍，然后从「客户端视角」锁定对外契约：
//
//	1) 路由表完整性 + 每个响应的 CORS 头 + OPTIONS 预检一律 204 且绝不进 handler；
//	2) 方法矩阵：GET 型接口收 POST、POST 型接口收 GET 的状态码与错误体形状，任何误用都不许出 500；
//	3) 每个接口成功响应的 JSON 形状（字段名/类型/空数组 vs null/时间格式）与错误响应的 {error} 形状；
//	4) 边界与错误语义：缺参数、路径穿越、稿件不存在、后缀不合法、非法 JSON、缺字段、同名 409、
//	   标注 id 不存在、range 形状非法、标注文件不存在不凭空创建……全部用真临时目录 + 真请求触发，不用桩伪造；
//	   「批次 1b」再加上整表覆盖（POST /api/annotations，前端 app.js 唯一使用的标注写路径）的
//	   逐条校验：非法 type/status/range、同批重复 id → 400 带 annotations[i] 下标且不写盘，
//	   缺省 status / 空 id 由服务端规范化后落盘；
//	5) 一条跨接口场景（写稿 → 两类标注 → 列表/落盘核对 → update → delete → 再读 → 两种导出）；
//	6) git / frp 只测契约形状与守卫，真跑 git 的部分一律打桩 runGit / runGitAuth，
//	   绝不真的执行 git、联网或起 frpc。
//
// 「全修」批次 3 改写过的旧契约断言（都在本文件里，按新契约重锁，没有删用例）：
//   - git 失败不再一律 500：状态码按 gitFailure 分类 + 新增 category 字段（见 …GitRemoteFailureMapsTo…）；
//   - git 接口守卫顺序统一为「方法 → 是否仓库 → 参数」，非仓库态误用方法也从 400 变 405
//     （TestAPI_MethodMatrix_MethodGuardWinsOverNonRepoGitCheck）；
//   - 凭据三接口不带仓库守卫（非仓库也能设 / 看 / 清）；
//   - /api/frp/status 的 405 文案改成英文 "GET only"，包级初值 phase=off / note=未启用，
//     admin 段键集合恒定；
//   - /api/export/md 补 GET-only 守卫，读标注失败从「降级 200」变 500 且不写导出内容。
//
// handler 内部分支（含各条错误分支）已由 documents_test.go / annotations_test.go /
// git_http_test.go / frpc_test.go / main_test.go 逐个覆盖，本文件刻意不重复那些断言。
//
// 跑法（gomocker 打的是机器码，必须禁内联；且本文件所有用例禁止 t.Parallel）：
//
//	go test -count=2 -gcflags=all=-l -coverprofile=coverage_api.out ./...

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zhongjie-cai/gomocker/v2"
)

// ---------------- 契约 1：路由表完整性 + CORS + 预检 ----------------

// apiPathsWant：main.go 里注册的 31 个 API 路径（不含 "/" 静态兜底与 "/api/" 兜底）。
// 这份清单会和 main.go 源码双向核对（见 TestAPI_RouteTable_EveryRegisteredPath…），
// 线上少注册 / 多注册 / 清单漏一条都会失败。
var apiPathsWant = []string{
	"/healthz",
	"/api/auth-status",
	"/api/files",
	"/api/file",
	"/api/annotations",
	"/api/annotations/add",
	"/api/annotations/update",
	"/api/annotations/delete",
	"/api/export/json",
	"/api/export/md",
	"/api/upload",
	"/api/git/status",
	"/api/git/diff",
	"/api/git/branches",
	"/api/git/branch",
	"/api/git/checkout",
	"/api/git/commit",
	"/api/git/cred-status",
	"/api/git/cred",
	"/api/git/cred-clear",
	"/api/git/ident",
	"/api/git/remotes",
	"/api/git/fetch",
	"/api/git/pull",
	"/api/git/push",
	"/api/git/ls-remote",
	"/api/git/clone",
	"/api/git/clone-status",
	"/api/git/op-status",
	"/api/logs",
	"/api/frp/status",
}

// apiBogusPath 一个确定没注册的路径，用来验证「/api/ 兜底长什么样」，从而和「路由到了 handler」区分开。
const apiBogusPath = "/api/definitely-not-registered"

// apiFallbackPattern：main.go 里 /api/ 子树的兜底 pattern（未注册 API 路径的归宿）。
const apiFallbackPattern = "/api/"

// 锁契约 1：
// a) main.go 注册的路由集合 == 清单里的 31 个 API 路径 + "/"（静态兜底）+ "/api/"（API 兜底，双向核对）；
// b) 每条 API 路径都被路由到"自己"（mux 自省 pattern 等于路径本身，而不是兜底 pattern），
// 并且响应是 application/json —— 静态兜底只会给 text/plain 的 "404 page not found"；
// c) 未注册的路径落到 "/api/" 兜底 → 404 + JSON {"error":"unknown api endpoint"}（不再是静态兜底的 text/plain）；
//
//	非 /api/ 的未注册路径仍然归 "/" 静态兜底（见下一个用例）；
//
// d) 每个响应都带 CORS 三件套（apiEnv.send 里对每个请求统一断言）。
func TestAPI_RouteTable_EveryRegisteredPathIsRoutedAndCarriesCORS(t *testing.T) {
	if len(apiPathsWant) != 31 {
		t.Fatalf("清单里的 API 路径数 = %d, want 31", len(apiPathsWant))
	}
	registered := routePatternsFromSource(t)
	count := map[string]int{}
	for _, p := range registered {
		count[p]++
	}
	inWant := map[string]bool{"/": true, apiFallbackPattern: true}
	for _, p := range apiPathsWant {
		inWant[p] = true
		if count[p] != 1 {
			t.Fatalf("main.go 里 %s 注册了 %d 次, want 恰好 1 次", p, count[p])
		}
	}
	if count[apiFallbackPattern] != 1 {
		t.Fatalf("main.go 里 %s 注册了 %d 次, want 恰好 1 次（未注册 /api/* 的 JSON 404 兜底）", apiFallbackPattern, count[apiFallbackPattern])
	}
	var extra []string
	for _, p := range registered {
		if !inWant[p] {
			extra = append(extra, p)
		}
	}
	if len(extra) > 0 {
		t.Fatalf("main.go 注册了但契约清单没有的路径（路由表漂移，需要补测）: %v", extra)
	}

	env := newAPIEnv(t)
	// 空稿件根 + 非仓库 + frpc 未启动时，每条 GET 请求的「可达性状态码」。
	// 这里锁的是「有没有被路由到」+ 守卫语义，不是 handler 内部分支。
	probes := []struct {
		path       string
		wantStatus int
	}{
		{"/healthz", http.StatusOK},
		{"/api/auth-status", http.StatusOK}, // 免登录：只回答 required=true/false
		{"/api/files", http.StatusOK},
		{"/api/file", http.StatusBadRequest},                     // 缺 ?path=
		{"/api/annotations", http.StatusBadRequest},              // 缺 ?path=
		{"/api/annotations/add", http.StatusMethodNotAllowed},    // GET 打 POST-only
		{"/api/annotations/update", http.StatusMethodNotAllowed}, // GET 打 POST-only
		{"/api/annotations/delete", http.StatusMethodNotAllowed}, // GET 打 POST-only
		{"/api/export/json", http.StatusBadRequest},              // 只允许 GET；GET 缺 ?path= → 400（统一 path 守卫）
		{"/api/export/md", http.StatusBadRequest},                // resolve("") → empty path
		{"/api/upload", http.StatusMethodNotAllowed},             // GET 打 POST-only
		{"/api/git/status", http.StatusOK},                       // 只允许 GET；非仓库 → {"isRepo":false}
		{"/api/git/diff", http.StatusBadRequest},                 // GET-only；非仓库守卫先赢 → 400（缺 ?path= 也在参数那一步 400）
		{"/api/git/branches", http.StatusBadRequest},             // 无方法守卫；非仓库守卫 → 400
		{"/api/git/branch", http.StatusMethodNotAllowed},
		{"/api/git/checkout", http.StatusMethodNotAllowed},
		{"/api/git/commit", http.StatusMethodNotAllowed},
		{"/api/git/cred-status", http.StatusOK},
		{"/api/git/cred", http.StatusMethodNotAllowed}, // 没有仓库守卫了（凭据是内存态），GET 直接 405
		{"/api/git/cred-clear", http.StatusMethodNotAllowed},
		{"/api/git/ident", http.StatusMethodNotAllowed}, // POST-only（设 / 清提交身份）
		{"/api/git/remotes", http.StatusOK},             // 无方法守卫；非仓库 → {"remotes":[]}
		{"/api/git/fetch", http.StatusMethodNotAllowed},
		{"/api/git/pull", http.StatusMethodNotAllowed},
		{"/api/git/push", http.StatusMethodNotAllowed},
		{"/api/git/ls-remote", http.StatusMethodNotAllowed},
		{"/api/git/clone", http.StatusMethodNotAllowed}, // POST-only；GET 先撞方法守卫（不是「不是仓库」的 409）
		{"/api/git/clone-status", http.StatusOK},        // GET-only 的克隆进度：非仓库也照样 200（{"active":false,…}）
		{"/api/git/op-status", http.StatusOK},           // GET-only 的远端操作现场：没跑过也照样 200（{"active":null,"recent":[]}）
		{"/api/logs", http.StatusOK},                    // GET-only 的最近日志：空缓冲也照样 200（{"lines":[],…}）
		{"/api/frp/status", http.StatusOK},
	}
	if len(probes) != len(apiPathsWant) {
		t.Fatalf("探针数量 %d 与 API 路径数 %d 不一致", len(probes), len(apiPathsWant))
	}
	for _, p := range probes {
		resp := env.get(p.path)
		resp.needStatus(t, p.wantStatus)
		resp.needNoServerError(t)
		resp.needJSON(t) // 能解析成 JSON 对象 ⇒ 不是静态兜底
		if pattern := env.routePatternFor(http.MethodGet, p.path); pattern != p.path {
			t.Errorf("%s 被路由到 pattern %q, want %q（没注册到自己名下，会掉进静态兜底）", p.path, pattern, p.path)
		}
	}

	// 未注册的 /api/*：必须被 "/api/" 兜底接走，给 JSON 404（新契约；旧行为是掉进 "/" 拿到 text/plain）。
	for _, target := range []string{apiBogusPath, "/api/", "/api/git/", "/api/git/nope", "/api/annotations/nope"} {
		resp := env.get(target)
		msg := resp.needError(t, http.StatusNotFound, "unknown api endpoint")
		if msg != "unknown api endpoint" {
			t.Errorf("GET %s: 404 文案 = %q, want 恰好 unknown api endpoint", target, msg)
		}
		if ct := resp.header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("GET %s: Content-Type = %q, want application/json; charset=utf-8", target, ct)
		}
		if strings.Contains(resp.text(), "404 page not found") {
			t.Errorf("GET %s: 不该是静态兜底的 404 文案: %q", target, truncate(resp.text(), 200))
		}
		if pattern := env.routePatternFor(http.MethodGet, target); pattern != apiFallbackPattern {
			t.Errorf("GET %s: 路由 pattern = %q, want %q", target, pattern, apiFallbackPattern)
		}
		resp.needNoServerError(t)
	}
	// 兜底不认方法：任何方法打到未注册的 /api/* 上都是同一个 JSON 404（先路由、再谈方法）。
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		resp := env.send(method, apiBogusPath, strings.NewReader(`{}`), "application/json")
		resp.needError(t, http.StatusNotFound, "unknown api endpoint")
		resp.needNoServerError(t)
	}
	// 已注册接口没有被兜底抢走：pattern 仍是精确那一条（上面每条都验过），
	// 这里额外钉住「精确 pattern 优先于 "/api/"」这一条最关键的顺序。
	env.get("/api/file").needError(t, http.StatusBadRequest, "missing ?path=")
	env.get("/api/frp/status").needStatus(t, http.StatusOK)
}

// 锁契约 1：OPTIONS 预检一律 204、响应体空，且绝不进 handler。
// 「不进 handler」怎么证明？把 isGitRepo 打开后，一旦 handler 被叫到，handleGitStatus /
// handleGitBranches / handleGitRemotes 必然调 runGit（其余 git 写接口调 runGitAuth），
// 用 NotCalled 钉死；其它 handler 都有方法守卫（OPTIONS 进去就是 405）或直接写 JSON 200，
// 204 + 空体本身即说明没进。
func TestAPI_RouteTable_OptionsAlways204AndNeverEnterHandler(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()

	targets := append(append([]string{}, apiPathsWant...), "/", apiBogusPath)
	for _, path := range targets {
		resp := env.options(path)
		resp.needStatus(t, http.StatusNoContent)
		if len(resp.body) != 0 {
			t.Errorf("OPTIONS %s: 响应体应为空, got %q", path, truncate(resp.text(), 120))
		}
		if ct := resp.header.Get("Content-Type"); ct != "" {
			t.Errorf("OPTIONS %s: 204 不该带 Content-Type, got %q", path, ct)
		}
	}
}

// 锁契约 1 的另一半："/" 兜底确实是内嵌前端，不是空目录列表；
// 顺带证明 API 没有通配 pattern（前端路由不会被后端吞，后端也不会被前端兜底盖住）。
func TestAPI_StaticFallback_ServesEmbeddedFrontendAndDoesNotShadowAPI(t *testing.T) {
	static, err := fs.Sub(staticFolder, "static")
	if err != nil {
		t.Fatalf("解内嵌静态资源失败: %v", err)
	}
	env := newAPIEnvWithStatic(t, static)

	home := env.get("/").needStatus(t, http.StatusOK)
	if ct := home.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET /: Content-Type = %q, want text/html…", ct)
	}
	if !strings.Contains(home.text(), "<!doctype html>") || !strings.Contains(home.text(), "Just Edit") {
		t.Errorf("GET /: 响应体不像内嵌前端首页（前 120 字: %s）", truncate(home.text(), 120))
	}
	if env.routePatternFor(http.MethodGet, "/") != "/" {
		t.Errorf(`GET / 的路由 pattern 应为 "/"`)
	}
	// 子资源也能取到（FileServer 挂的是整棵 static 树）。
	asset := env.get("/css/style.css").needStatus(t, http.StatusOK)
	if ct := asset.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("GET /css/style.css: Content-Type = %q, want text/css…", ct)
	}
	// 前端里某个具体路径不是后端路由 → 兜底 404，而不是被 "/api/…" 抢走。
	miss := env.get("/js/does-not-exist.js").needStatus(t, http.StatusNotFound)
	if !strings.Contains(miss.text(), "404 page not found") {
		t.Errorf("GET /js/does-not-exist.js: 应返回兜底 404 文案, got %q", truncate(miss.text(), 120))
	}
	if strings.HasPrefix(miss.header.Get("Content-Type"), "application/json") {
		t.Errorf("GET /js/does-not-exist.js: 静态路径不该被 API 兜底吞掉, Content-Type = %q", miss.header.Get("Content-Type"))
	}
	// "/api/" 兜底只管 /api/ 子树：静态路径的 pattern 仍是 "/"，未注册 API 路径的 pattern 才是 "/api/"。
	if p := env.routePatternFor(http.MethodGet, "/js/does-not-exist.js"); p != "/" {
		t.Errorf(`GET /js/does-not-exist.js: 路由 pattern = %q, want "/"`, p)
	}
	if p := env.routePatternFor(http.MethodGet, apiBogusPath); p != apiFallbackPattern {
		t.Errorf("GET %s: 路由 pattern = %q, want %q", apiBogusPath, p, apiFallbackPattern)
	}
}

// ---------------- 契约 2：方法矩阵 ----------------

// 锁契约 2：GET 型接口收到写方法 → 405 + {"error":"…"}，绝不能 500。
// 「全修」批次 2 起 /healthz 也补上了 GET-only 守卫（文案统一成英文 "GET only"）；
// 「全修」批次 3 再补三处：/api/frp/status 的文案从中文「只支持 GET」统一成 "GET only"，
// /api/git/status 与 /api/export/md 也都有了 GET-only 守卫。
func TestAPI_MethodMatrix_ReadEndpointsRejectWriteMethods(t *testing.T) {
	env := newAPIEnv(t)
	cases := []struct {
		method   string
		target   string
		wantBody string // 错误文案里的关键片段
	}{
		{http.MethodPost, "/healthz", "GET only"},
		{http.MethodPut, "/healthz", "GET only"},
		{http.MethodDelete, "/healthz", "GET only"},
		{http.MethodPost, "/api/files", "GET only"},
		{http.MethodPut, "/api/files", "GET only"},
		{http.MethodDelete, "/api/files", "GET only"},
		{http.MethodPost, "/api/export/json", "GET only"},
		{http.MethodPut, "/api/export/json", "GET only"},
		{http.MethodDelete, "/api/export/json", "GET only"},
		{http.MethodPost, "/api/export/md?path=m.md", "GET only"},
		{http.MethodPut, "/api/export/md?path=m.md", "GET only"},
		{http.MethodDelete, "/api/export/md", "GET only"},
		{http.MethodPost, "/api/git/status", "GET only"},
		{http.MethodPut, "/api/git/status", "GET only"},
		{http.MethodDelete, "/api/git/status", "GET only"},
		{http.MethodPost, "/api/git/cred-status", "GET only"},
		{http.MethodDelete, "/api/git/cred-status", "GET only"},
		{http.MethodPost, "/api/git/clone-status", "GET only"},
		{http.MethodPut, "/api/git/clone-status", "GET only"},
		{http.MethodDelete, "/api/git/clone-status", "GET only"},
		{http.MethodPost, "/api/git/op-status", "GET only"},
		{http.MethodPut, "/api/git/op-status", "GET only"},
		{http.MethodDelete, "/api/git/op-status", "GET only"},
		{http.MethodPost, "/api/logs", "GET only"},
		{http.MethodPut, "/api/logs", "GET only"},
		{http.MethodDelete, "/api/logs", "GET only"},
		{http.MethodGet, "/api/git/ident", "POST only"},
		{http.MethodPut, "/api/git/ident", "POST only"},
		{http.MethodDelete, "/api/git/ident", "POST only"},
		{http.MethodPut, "/api/frp/status", "GET only"}, // 批次 3：文案与全站一致
		{http.MethodDelete, "/api/frp/status", "GET only"},
		{http.MethodGet, "/api/upload", "POST only"},
		{http.MethodPut, "/api/upload", "POST only"},
		{http.MethodDelete, "/api/upload", "POST only"},
	}
	for _, c := range cases {
		var resp *apiResp
		if c.method == http.MethodPost {
			resp = env.postJSON(c.target, `{"annotations":[]}`)
		} else {
			resp = env.send(c.method, c.target, nil, "")
		}
		resp.needError(t, http.StatusMethodNotAllowed, c.wantBody)
		resp.needNoServerError(t)
	}
}

// 锁契约 2：POST 型接口收到 GET（以及其它写方法）→ 405 + {"error":"…"}，绝不能 500。
// 「全修」批次 2 起 /api/file 的守卫顺序固定为「方法 → path 参数 → 越界 → 保留目录」：
// 误用方法时它一律 405，不再因为参数对不对而漂到 400（下面几组带坏参数的用例锁的就是这个顺序）。
// 「全修」批次 3 起 git 接口也是同一口径：方法守卫在最前（见下一个用例）。
// 标注接口里只有集合接口 /api/annotations 仍是「path 守卫在前」（批次 1 的既有契约，本批不动）。
func TestAPI_MethodMatrix_WriteEndpointsRejectGET(t *testing.T) {
	env := newAPIEnv(t)
	cases := []struct {
		method   string
		target   string
		wantBody string
	}{
		{http.MethodGet, "/api/annotations/add", "POST only"},
		{http.MethodGet, "/api/annotations/update?id=x", "POST only"},
		{http.MethodGet, "/api/annotations/delete?id=x", "POST only"},
		{http.MethodPut, "/api/annotations/add", "POST only"},
		{http.MethodDelete, "/api/annotations/update", "POST only"},
		{http.MethodPut, "/api/file?path=a.md", "GET/POST only"},
		{http.MethodDelete, "/api/file?path=a.md", "GET/POST only"},
		{http.MethodPatch, "/api/file?path=a.md", "GET/POST only"},
		{http.MethodPut, "/api/annotations?path=a.md", "GET/POST only"},
		{http.MethodDelete, "/api/annotations?path=a.md", "GET/POST only"},
		{http.MethodPatch, "/api/annotations?path=a.md", "GET/POST only"},
		// 方法不对 + 参数也不对：仍然是 405，不是 400（顺序统一，结论不漂移）。
		{http.MethodPut, "/api/file", "GET/POST only"},
		{http.MethodDelete, "/api/file?" + apiQ(map[string]string{"path": "../escape.md"}), "GET/POST only"},
		{http.MethodDelete, "/api/file?" + apiQ(map[string]string{"path": ".just-edit/x.md.annotations.json"}), "GET/POST only"},
	}
	for _, c := range cases {
		resp := env.send(c.method, c.target, strings.NewReader(`{"annotations":[]}`), "application/json")
		resp.needError(t, http.StatusMethodNotAllowed, c.wantBody)
		resp.needNoServerError(t)
	}

	// 仓库态下同样看得到 git 写接口的 405 守卫（批次 3 起非仓库态也是 405，见下一个用例）；
	// 守卫之前不会执行任何 git。
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()
	for _, p := range []string{
		"/api/git/branch", "/api/git/checkout", "/api/git/commit", "/api/git/cred",
		"/api/git/fetch", "/api/git/pull", "/api/git/push", "/api/git/ls-remote",
		// clone 的「是否仓库」守卫是反的（仓库里才 409），但方法守卫仍在最前：GET 一律 405。
		"/api/git/clone", "/api/git/ident",
	} {
		resp := env.get(p)
		resp.needError(t, http.StatusMethodNotAllowed, "POST only")
		resp.needNoServerError(t)
	}
}

// 锁契约 2/6（批次 3 的统一顺序）：git 接口的守卫一律「方法 → 是否仓库 → 参数校验」。
// 非仓库态误用方法现在也是 405（旧契约：先撞 !isGitRepo 守卫，一律 400，
// 与仓库态的 405 对不上）；方法用对了才轮到「当前稿件目录不是 Git 仓库」的 400。
// 凭据三接口则完全没有仓库守卫（凭据是本进程内存态）。全程一次 git 都不执行。
func TestAPI_MethodMatrix_MethodGuardWinsOverNonRepoGitCheck(t *testing.T) {
	env := newAPIEnv(t)
	m := gomocker.NewMocker(t)
	// 非仓库态下 GET /api/git/status 会做一次轻量重探（rev-parse --is-inside-work-tree，
	// 见 main.go 的 reprobeGitRepo，它自己在 main_test.go 里逐条钉）。这里要钉的是
	// 「守卫之后没有任何 handler 级 git 工作」，所以把 PATH 里的 git 抹掉，让重探在 LookPath 处就返回。
	m.Stub(exec.LookPath).Returns("", exec.ErrNotFound).Once()
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()

	// POST 型 git 接口（仓库守卫仍在）：误用方法 → 405，方法正确 → 400 仓库守卫。
	for _, p := range []string{
		"/api/git/branch", "/api/git/checkout", "/api/git/commit",
		"/api/git/fetch", "/api/git/pull", "/api/git/push", "/api/git/ls-remote",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			resp := env.send(method, p, strings.NewReader(`{"name":"x","message":"m","remote":"origin"}`), "application/json")
			resp.needError(t, http.StatusMethodNotAllowed, "POST only")
			resp.needNoServerError(t)
		}
		resp := env.postJSON(p, `{"name":"x","message":"m","remote":"origin"}`)
		resp.needError(t, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
		resp.needNoServerError(t)
	}

	// GET 型 /api/git/status：批次 3 补上了 GET-only 守卫（旧实现没有，非仓库也照样 200）。
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		resp := env.send(method, "/api/git/status", strings.NewReader(`{}`), "application/json")
		resp.needError(t, http.StatusMethodNotAllowed, "GET only")
		resp.needNoServerError(t)
	}
	env.get("/api/git/status").needStatus(t, http.StatusOK)

	// 收尾批次：/api/git/branches 与 /api/git/remotes 也补上了 GET-only 守卫，
	// 登录功能新增的 /api/auth-status 同样是 GET-only，
	// 至此 25 条接口全部有方法守卫 —— 非仓库态下误用方法一律 405，方法用对才轮到仓库判定。
	for _, p := range []string{"/api/git/branches", "/api/git/remotes", "/api/auth-status"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			resp := env.send(method, p, strings.NewReader(`{}`), "application/json")
			resp.needError(t, http.StatusMethodNotAllowed, "GET only")
			resp.needNoServerError(t)
		}
	}
	env.get("/api/git/branches").needError(t, http.StatusBadRequest, "当前稿件目录不是 Git 仓库")
	remotesObj := env.get("/api/git/remotes").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, remotesObj, "remotes")

	// 凭据三接口（批次 3 C）：仓库守卫已经拿掉，非仓库态方法用对就是成功语义；
	// 参数校验仍在最后，所以「非仓库 + 方法对 + 参数坏」给的是参数文案，不是仓库文案。
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		resp := env.send(method, "/api/git/cred", nil, "")
		resp.needError(t, http.StatusMethodNotAllowed, "POST only")
		resp.needNoServerError(t)
	}
	env.postJSON("/api/git/cred", `{}`).needError(t, http.StatusBadRequest, "用户名与密码 / Token 均不能为空")
	env.postJSON("/api/git/cred", "not json").needError(t, http.StatusBadRequest)

	const nonRepoSecret = "ghp_NONREPOSECRET"
	set := env.postJSON("/api/git/cred", `{"username":"caizh","password":"`+nonRepoSecret+`","host":"github.com"}`).
		needStatus(t, http.StatusOK)
	setObj := set.needJSON(t)
	needKeys(t, setObj, "configured", "isRepo", "username", "host", "source", "set_at", "name", "email", "identitySet", "nameSource")
	if setObj["configured"] != true || setObj["isRepo"] != false || setObj["source"] != "memory" {
		t.Errorf("非仓库设置凭据的响应 = %#v, want configured:true isRepo:false source:memory", setObj)
	}
	needRFC3339(t, setObj, "set_at")
	set.needSecretFree(t, nonRepoSecret)

	st := env.get("/api/git/cred-status").needStatus(t, http.StatusOK)
	stObj := st.needJSON(t)
	needKeys(t, stObj, "configured", "isRepo", "username", "host", "source", "set_at", "name", "email", "identitySet", "nameSource")
	if stObj["isRepo"] != false || stObj["configured"] != true {
		t.Errorf("非仓库 cred-status = %#v", stObj)
	}
	st.needSecretFree(t, nonRepoSecret)

	cleared := env.postJSON("/api/git/cred-clear", "").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, cleared, "ok", "note")
	if after := env.get("/api/git/cred-status").needStatus(t, http.StatusOK).needJSON(t); after["configured"] != false {
		t.Errorf("非仓库 clear 之后 configured = %#v, want false", after["configured"])
	}
	if names := env.rootFileNames(); len(names) != 0 {
		t.Errorf("非仓库凭据流程在稿件根里写了文件: %v", names)
	}
}

// 锁契约 2 的另一半：守卫补齐之后，已经**不存在**「任意方法都按成功语义执行」的接口了。
// 这里锁最容易漏的三处：/api/export/md（405 之后连下载头都不设）、
// /api/git/status、以及收尾批次补上的 /api/git/branches 与 /api/git/remotes。
// 曾属此列、先后补上守卫的：/api/export/json（批次 2）、/healthz（批次 2）、
// /api/export/md 与 /api/git/status（批次 3）、/api/git/branches 与 /api/git/remotes（收尾批次）。
func TestAPI_MethodMatrix_EveryEndpointHasMethodGuard(t *testing.T) {
	env := newAPIEnv(t)
	env.writeManuscript("m.md", "# 标题\n\n正文一段。\n")

	// 批次 3 的新契约：export/md 只允许 GET，其它方法一律 405，且 405 之后不带任何导出内容。
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		resp := env.send(method, "/api/export/md?path=m.md", strings.NewReader(`{}`), "application/json")
		resp.needError(t, http.StatusMethodNotAllowed, "GET only")
		if strings.Contains(resp.text(), "just-edit export") || strings.Contains(resp.text(), "Review Annotations") {
			t.Errorf("%s /api/export/md: 405 的响应里混进了导出内容: %s", method, truncate(resp.text(), 200))
		}
		if ct := resp.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s /api/export/md: Content-Type = %q, want application/json（方法守卫在最前，连下载头都不该设）", method, ct)
		}
	}
	// 同一 path 的 GET 正常导出：405 只由方法决定。
	env.get("/api/export/md?path=m.md").needStatus(t, http.StatusOK)

	// /api/git/status 现在也是 GET-only（旧实现任意方法都按成功语义返回 isRepo）。
	env.postJSON("/api/git/status", `{}`).needError(t, http.StatusMethodNotAllowed, "GET only")

	// 收尾批次：这两个读接口也不再「任意方法都按成功语义返回」了。
	env.postJSON("/api/git/remotes", `{}`).needError(t, http.StatusMethodNotAllowed, "GET only")
	env.postJSON("/api/git/branches", `{}`).needError(t, http.StatusMethodNotAllowed, "GET only")
	env.get("/api/git/remotes").needStatus(t, http.StatusOK)

	// cred 三兄弟的方法守卫口径现在也一致：cred / cred-clear 只认 POST，cred-status 只认 GET。
	env.get("/api/git/cred-clear").needError(t, http.StatusMethodNotAllowed, "POST only")
	env.get("/api/git/cred-status").needStatus(t, http.StatusOK)
}

// ---------------- 契约 3：逐接口成功响应形状 ----------------

// 锁契约 3：GET /healthz → 200 + application/json; charset=utf-8 + 恰好 {status,version}。
func TestAPI_Health_ResponseShapeIsStatusAndVersion(t *testing.T) {
	env := newAPIEnv(t)
	resp := env.get("/healthz").needStatus(t, http.StatusOK)
	if ct := resp.header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", ct)
	}
	obj := resp.needJSON(t)
	needKeys(t, obj, "status", "version")
	if obj["status"] != "ok" {
		t.Errorf("status = %#v, want ok", obj["status"])
	}
	if obj["version"] != version {
		t.Errorf("version = %#v, want 包级 version %q", obj["version"], version)
	}
	if !strings.HasSuffix(resp.text(), "\n") {
		t.Errorf("JSON 响应体应以单个换行收尾（json.Encoder 的形状），got %q", truncate(resp.text(), 80))
	}
}

// 锁契约 3：空稿件根的列表返回 "files":[]，不是 null，也没有 warning 字段。
func TestAPI_ListFiles_EmptyRootIsEmptyArrayNotNull(t *testing.T) {
	env := newAPIEnv(t)
	resp := env.get("/api/files").needStatus(t, http.StatusOK)
	obj := resp.needJSON(t)
	needKeys(t, obj, "files") // 走通时不该多出 warning
	list, ok := obj["files"].([]any)
	if !ok {
		t.Fatalf("files 必须是数组（不能是 null）: %#v", obj["files"])
	}
	if len(list) != 0 {
		t.Fatalf("空目录应返回空数组, got %d 项", len(list))
	}
	if !strings.Contains(resp.text(), `"files":[]`) {
		t.Errorf(`空列表必须序列化成 "files":[]，got %s`, truncate(resp.text(), 200))
	}
}

// 锁契约 3：列表的筛选规则（后缀白名单大小写不敏感、点开头文件与 .just-edit 不外泄）、
// 排序键（path 字典序）、每项字段与 mod_time 的 RFC3339/UTC 形状。
func TestAPI_ListFiles_FiltersSortsAndUsesRFC3339(t *testing.T) {
	env := newAPIEnv(t)
	env.writeManuscript("a.md", "正文 A")
	env.writeManuscript("B.MD", "大写后缀也算稿件")
	env.writeManuscript("c.markdown", "正文 C")
	env.writeManuscript("d.txt", "正文 D")
	env.writeManuscript("skip.exe", "二进制不该出现")
	env.writeManuscript("data.json", "导出件不该出现")
	env.writeManuscript(".hidden.md", "点开头不该出现")
	env.writeManuscript("sub/deep.md", "子目录稿件")
	// .just-edit 下的标注文件绝不能进列表（它是内部实现）
	env.writeManuscript(".just-edit/sub__deep.md.annotations.json", `{"file":"sub/deep.md","annotations":[]}`)

	list := env.get("/api/files").needStatus(t, http.StatusOK).needJSON(t)["files"].([]any)
	var gotPaths []string
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("files 项不是对象: %#v", item)
		}
		needKeys(t, entry, "name", "path", "size", "mod_time")
		if entry["name"] != filepath.Base(entry["path"].(string)) {
			t.Errorf("name = %#v 应等于 path 的 basename", entry["name"])
		}
		if _, isStr := entry["size"].(float64); !isStr {
			t.Errorf("size 必须是数字: %#v", entry["size"])
		}
		mt := needRFC3339(t, entry, "mod_time")
		if !strings.HasSuffix(mt, "Z") {
			t.Errorf("mod_time = %q, want UTC（Z 结尾）", mt)
		}
		gotPaths = append(gotPaths, entry["path"].(string))
	}
	want := []string{"B.MD", "a.md", "c.markdown", "d.txt", "sub/deep.md"} // path 字典序：大写在前
	if strings.Join(gotPaths, "|") != strings.Join(want, "|") {
		t.Fatalf("files 列表 = %v, want %v（后缀白名单 / 隐藏文件 / .just-edit 过滤或排序不对）", gotPaths, want)
	}
	for _, banned := range []string{"skip.exe", "data.json", ".hidden.md", ".just-edit/sub__deep.md.annotations.json"} {
		for _, g := range gotPaths {
			if g == banned {
				t.Errorf("%q 不该出现在列表里", banned)
			}
		}
	}
}

// 锁契约 3：/api/file 的读写往返形状 —— POST 返回 {ok,path,saved_bytes} 且原子替换不留 .tmp，
// GET 返回 text/markdown 且字节级原样（CRLF、BOM、中文都不改写），保存是覆盖语义（不是 409）。
func TestAPI_File_SaveThenReadRoundTripShapeAndByteFidelity(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "章节/第一章.md"
	url := "/api/file?" + apiQ(map[string]string{"path": rel})
	body := "\ufeff" + "# 第一章\r\n\r\n主角推开门。\r\n第二段。\r\n" // 带 BOM + CRLF，客户端拿到必须一模一样

	saved := env.postRaw(url, strings.NewReader(body), "text/plain; charset=utf-8").needStatus(t, http.StatusOK)
	obj := saved.needJSON(t)
	needKeys(t, obj, "ok", "path", "saved_bytes", "contentHash")
	if obj["ok"] != true {
		t.Errorf("ok = %#v, want true", obj["ok"])
	}
	if obj["path"] != rel {
		t.Errorf("path 应原样回显请求参数 = %#v, want %q", obj["path"], rel)
	}
	if obj["saved_bytes"] != float64(len(body)) {
		t.Errorf("saved_bytes = %#v, want %d", obj["saved_bytes"], len(body))
	}
	if env.readRoot(rel) != body {
		t.Errorf("落盘正文与请求体不一致")
	}
	for _, name := range env.rootFileNames() {
		if strings.HasSuffix(name, ".tmp") {
			t.Errorf("原子替换后不该留下临时文件: %s", name)
		}
	}

	got := env.get(url).needStatus(t, http.StatusOK)
	if ct := got.header.Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("GET Content-Type = %q, want text/markdown; charset=utf-8", ct)
	}
	if got.text() != body {
		t.Errorf("GET 回来的正文不是字节级原样:\n  got  = %q\n  want = %q", truncate(got.text(), 120), truncate(body, 120))
	}

	// 再保存一次 = 覆盖（与 /api/upload 的 409 语义不同，这是两条接口的关键差异）。
	env.postRaw(url, strings.NewReader("改过的正文"), "text/plain; charset=utf-8").needStatus(t, http.StatusOK)
	if env.readRoot(rel) != "改过的正文" {
		t.Errorf("第二次保存没有覆盖旧内容")
	}

	// 空正文也是合法保存（0 字节），不是错误。
	empty := env.postJSON("/api/file?"+apiQ(map[string]string{"path": "empty.md"}), "").needStatus(t, http.StatusOK).needJSON(t)
	if empty["saved_bytes"] != float64(0) {
		t.Errorf("空正文 saved_bytes = %#v, want 0", empty["saved_bytes"])
	}

	// 保存路径可以带不存在的子目录（服务端自动 MkdirAll）。
	nested := "/api/file?" + apiQ(map[string]string{"path": "new/deep/dir/x.md"})
	env.postRaw(nested, strings.NewReader("深层目录"), "text/plain").needStatus(t, http.StatusOK)
	if env.readRoot("new/deep/dir/x.md") != "深层目录" {
		t.Errorf("保存没有自动建父目录")
	}
}

// 锁契约 3：/api/annotations 的 GET 空列表是 []、savedAt 是空串；GET 不会顺手创建标注文件；
// file 字段原样回显 path 参数。
// 锁契约：稿件正文的并发水位（内容哈希乐观锁）。
// 测试侧自己用 crypto/sha256 算哈希，**不**调 contentHashHex —— 否则实现一漂移测试跟着漂，等于没锁。
func TestAPI_Contract_ManuscriptContentHashWatermark(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "章节/第一章.md"
	fileURL := "/api/file?" + apiQ(map[string]string{"path": rel})
	hashOf := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	withWatermark := func(body, watermark string) *apiResp {
		h := http.Header{}
		if watermark != "" {
			h.Set("If-Content-Hash", watermark)
		}
		return env.sendWithHeader(http.MethodPost, fileURL, strings.NewReader(body), "text/plain", h)
	}

	// 1) 新建稿件时带一个「对不上」的水位也要放行：盘上本来没有这篇，谈不上冲突。
	first := withWatermark("第一版", hashOf("别的版本")).needStatus(t, http.StatusOK).needJSON(t)
	if first["contentHash"] != hashOf("第一版") {
		t.Errorf("新建成功的 contentHash = %#v, want %s", first["contentHash"], hashOf("第一版"))
	}

	// 2) GET 带出 X-Content-Hash，值与保存响应里那个一致（前端就是靠它记住水位的）。
	got := env.get(fileURL).needStatus(t, http.StatusOK)
	if h := got.header.Get("X-Content-Hash"); h != hashOf("第一版") {
		t.Errorf("GET 的 X-Content-Hash = %q, want %s", h, hashOf("第一版"))
	}
	// 不存在的稿件没有这个头（没有内容可哈希）。
	ghost := env.get("/api/file?"+apiQ(map[string]string{"path": "没有这篇.md"})).needStatus(t, http.StatusNotFound)
	if h := ghost.header.Get("X-Content-Hash"); h != "" {
		t.Errorf("404 不该带 X-Content-Hash, got %q", h)
	}

	// 3) 带着正确水位再存 → 200，响应给出新水位。
	second := withWatermark("第二版", hashOf("第一版")).needStatus(t, http.StatusOK).needJSON(t)
	if second["contentHash"] != hashOf("第二版") {
		t.Errorf("再存一次的 contentHash = %#v", second["contentHash"])
	}
	// 4) 水位比较大小写不敏感（客户端可能把 hex 转成大写）。
	third := withWatermark("第三版", strings.ToUpper(hashOf("第二版"))).needStatus(t, http.StatusOK).needJSON(t)
	if third["contentHash"] != hashOf("第三版") {
		t.Errorf("大写水位没被认下来: %#v", third)
	}

	// 5) 稿件在别处（Obsidian / 另一个标签页）被改过 → 旧水位 409，而且**一个字都不写**。
	env.writeManuscript(rel, "外部编辑器改过的版本")
	msg := withWatermark("我这边的版本", hashOf("第三版")).needError(t, http.StatusConflict, "manuscript changed concurrently")
	if msg != "manuscript changed concurrently, reload first" {
		t.Errorf("409 文案 = %q, want 与标注侧同风格的固定句", msg)
	}
	if env.readRoot(rel) != "外部编辑器改过的版本" {
		t.Errorf("被拦下之后盘上内容被改掉了: %q", env.readRoot(rel))
	}
	if leftovers := tmpLeftovers(t, env.root); len(leftovers) != 0 {
		t.Errorf("409 之前不该建临时文件: %v", leftovers)
	}

	// 6) 不带水位 = 强制覆盖（旧客户端语义一字不变）。
	withWatermark("我这边的版本", "").needStatus(t, http.StatusOK)
	if env.readRoot(rel) != "我这边的版本" {
		t.Errorf("不带水位应当照旧覆盖, got %q", env.readRoot(rel))
	}

	// 7) 水位形状非法 → 400，且不写盘。
	before := env.readRoot(rel)
	for _, bad := range []string{hashOf("x")[:63], hashOf("x") + "0", strings.Repeat("z", 64), "不是哈希"} {
		m := withWatermark("不该被写进去", bad).needError(t, http.StatusBadRequest, "invalid content hash")
		if m != "invalid content hash" {
			t.Errorf("非法水位 %q 的文案 = %q", bad, m)
		}
	}
	if env.readRoot(rel) != before {
		t.Errorf("非法水位的 400 竟然动了盘: %q", env.readRoot(rel))
	}

	// 8) 上传口径：先「同名已存在且未覆盖」的 409，再水位 409（顺序是既有契约，不能被新判定插队）。
	env.upload("/api/upload", map[string]string{"dir": "章节"}, "第一章.md", []byte("撞上已有文件")).
		needError(t, http.StatusConflict, "文件已存在")
	env.upload("/api/upload", map[string]string{"dir": "章节", "overwrite": "true", "ifContentHash": hashOf("错的水位")},
		"第一章.md", []byte("覆盖版")).needError(t, http.StatusConflict, "manuscript changed concurrently")
	if env.readRoot(rel) != before {
		t.Errorf("上传的水位 409 动了目标文件: %q", env.readRoot(rel))
	}
	// 带对的水位覆盖 → 200 + 新水位；表单里水位形状非法 → 400。
	up := env.upload("/api/upload", map[string]string{"dir": "章节", "overwrite": "true", "ifContentHash": hashOf(before)},
		"第一章.md", []byte("覆盖版")).needStatus(t, http.StatusOK).needJSON(t)
	if up["contentHash"] != hashOf("覆盖版") {
		t.Errorf("上传响应的 contentHash = %#v", up["contentHash"])
	}
	env.upload("/api/upload", map[string]string{"dir": "章节", "overwrite": "true", "ifContentHash": "zz"},
		"第一章.md", []byte("又不该写")).needError(t, http.StatusBadRequest, "invalid content hash")
	if env.readRoot(rel) != "覆盖版" {
		t.Errorf("非法水位的上传动了盘: %q", env.readRoot(rel))
	}
	// 目标不存在时带过期水位也放行（与 /api/file 同口径）。
	env.upload("/api/upload", map[string]string{"dir": "章节", "ifContentHash": hashOf("无意义")},
		"新稿.md", []byte("新建")).needStatus(t, http.StatusOK)
}

func TestAPI_Annotations_GetIsEmptyArrayAndCreatesNothing(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "ch/a.md"
	resp := env.get("/api/annotations?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK)
	obj := resp.needJSON(t)
	needKeys(t, obj, "file", "annotations", "savedAt") // 「全修」第一批新增 savedAt 水位键
	if obj["file"] != rel {
		t.Errorf("file = %#v, want 原样回显 %q", obj["file"], rel)
	}
	if !strings.Contains(resp.text(), `"annotations":[]`) {
		t.Errorf(`空标注必须序列化成 "annotations":[]，got %s`, truncate(resp.text(), 200))
	}
	if obj["savedAt"] != "" {
		t.Errorf("标注文件不存在时 savedAt = %#v, want 空串", obj["savedAt"])
	}
	if _, exists := env.readAnnotationsDisk(rel); exists {
		t.Errorf("只读不该创建 %s", env.annotationsDiskPath(rel))
	}
}

// 锁契约 3/4：POST /api/annotations 整体覆盖 → {ok,count,savedAt}；覆盖后的字段集合、
// 标注时间格式（RFC3339 原样保留）、savedAt 水位（RFC3339Nano，与磁盘 mtime 一致）、
// 落盘文件与 GET 三方一致。
// 「全修」第一批改写：null / 缺 annotations 字段不再「静默清表」而是 400；
// 可选 ifSavedAt 与当前 savedAt 对不上 → 409 且落盘一字未改，一致则照常覆盖。
func TestAPI_Annotations_OverwriteShapeAndDiskAgreement(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "ch/a.md"
	getURL := "/api/annotations?" + apiQ(map[string]string{"path": rel})
	postURL := getURL

	const annA = `{"id":"ann_1","type":"comment","author":"李四","note":"第二段太平","range":{"start":3,"end":6,"text":"他回头"},"status":"open","created_at":"2024-05-01T10:00:00Z","updated_at":"2024-05-01T10:05:00Z"}`
	resp := env.postJSON(postURL, `{"annotations":[`+annA+`]}`).needStatus(t, http.StatusOK)
	obj := resp.needJSON(t)
	needKeys(t, obj, "ok", "count", "savedAt")
	if obj["ok"] != true || obj["count"] != float64(1) {
		t.Fatalf("覆盖保存返回 %#v, want {ok:true,count:1,savedAt:…}", obj)
	}
	savedAt := env.needSavedAtOnDisk(obj, rel) // 「全修」批次 2：水位改成 RFC3339Nano

	got := env.get(getURL).needStatus(t, http.StatusOK).needJSON(t)["annotations"].([]any)
	if len(got) != 1 {
		t.Fatalf("覆盖后条数 = %d, want 1", len(got))
	}
	a := got[0].(map[string]any)
	needKeys(t, a, "id", "type", "author", "note", "range", "status", "created_at", "updated_at")
	needKeys(t, a["range"].(map[string]any), "start", "end", "text")
	if a["created_at"] != "2024-05-01T10:00:00Z" || a["updated_at"] != "2024-05-01T10:05:00Z" {
		t.Errorf("时间字段被改写了: created_at=%#v updated_at=%#v", a["created_at"], a["updated_at"])
	}

	// 落盘核对：文件名 = path 里的 / 换成 __，内容结构 = {file,annotations}
	disk := env.mustReadAnnotationsDisk(rel)
	var onDisk map[string]any
	if err := json.Unmarshal([]byte(disk), &onDisk); err != nil {
		t.Fatalf("落盘的标注文件不是合法 JSON: %v (%s)", err, truncate(disk, 200))
	}
	needKeys(t, onDisk, "file", "annotations")
	if onDisk["file"] != rel {
		t.Errorf("落盘 file 字段 = %#v, want %q", onDisk["file"], rel)
	}
	sameJSONText(t, onDisk["annotations"], got, "落盘 annotations vs GET annotations")

	// GET 回传的 savedAt 就是标注文件 mtime 水位，与写响应里那个一致（文件没人再动过）。
	if fromGet := env.get(getURL).needJSON(t)["savedAt"]; fromGet != savedAt {
		t.Errorf("GET savedAt = %#v 与写响应 savedAt = %#v 不一致", fromGet, savedAt)
	}

	// null 与「缺 annotations 字段」都 → 400 "missing annotations field"，原表原样保留。
	//（旧契约把 null / 缺省当「清成 []」，属数据丢失路径，本用例按新契约改写。）
	for _, body := range []string{`{"annotations":null}`, `{}`} {
		env.postJSON(postURL, body).needError(t, http.StatusBadRequest, "missing annotations field")
		if v := env.get(getURL).needJSON(t)["annotations"]; len(v.([]any)) != 1 {
			t.Errorf("body %s 被拒后列表应仍是 1 条, got %#v", body, v)
		}
	}

	// ifSavedAt 乐观并发：对不上 → 409 且落盘一字未改；对得上 → 200 照常覆盖。
	before := env.mustReadAnnotationsDisk(rel)
	conflict := env.postJSON(postURL, `{"annotations":[{"id":"stale"}],"ifSavedAt":"2000-01-01T00:00:00Z"}`)
	conflict.needError(t, http.StatusConflict, "annotations changed concurrently, reload first")
	if env.mustReadAnnotationsDisk(rel) != before {
		t.Errorf("409 之后落盘标注文件被改动了")
	}
	okResp := env.postJSON(postURL, `{"annotations":[{"id":"fresh","type":"comment","range":{"start":0,"end":2,"text":"正文"}}],"ifSavedAt":"`+savedAt+`"}`).
		needStatus(t, http.StatusOK).needJSON(t)
	if okResp["count"] != float64(1) {
		t.Errorf("ifSavedAt 一致时应正常覆盖, got %#v", okResp)
	}
	if v := env.get(getURL).needJSON(t)["annotations"]; len(v.([]any)) != 1 ||
		v.([]any)[0].(map[string]any)["id"] != "fresh" {
		t.Errorf("覆盖结果不对: %#v", v)
	}
}

// 锁契约 3/4（批次 1b）：POST /api/annotations 的整表覆盖对**每一条**按 add 同口径校验：
// type / status 枚举、range 形状（只做形状）、同一批 id 查重 —— 任一条非法 → 400，
// 文案带条目下标 annotations[i]，落盘文件与 GET 列表都不受影响；
// 合法列表里的缺省 status 补成 open、空 id 生成 ann_ 前缀，落盘的就是规范化后的那一份。
// 校验排在 ifSavedAt 水位与「读不动 500」之后：水位对不上时先给 409。
// 这条接口是前端 app.js 唯一使用的标注写路径（persistAnnotations），add 上的校验够不到它。
func TestAPI_Annotations_OverwriteValidatesEachEntryAndNormalizesDefaults(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "ch/a.md"
	env.writeManuscript(rel, "正文一段。\n")
	getURL := "/api/annotations?" + apiQ(map[string]string{"path": rel})
	postURL := getURL

	// 基准：先落一条合法标注，被拒的请求之后它必须一字不动。
	const keep = `{"id":"ann_keep","type":"comment","author":"张三","note":"留着","range":{"start":0,"end":2,"text":"正文"},` +
		`"status":"open","created_at":"2024-05-01T10:00:00Z","updated_at":"2024-05-01T10:05:00Z"}`
	baseSavedAt := needRFC3339Nano(t, env.postJSON(postURL, `{"annotations":[`+keep+`]}`).needStatus(t, http.StatusOK).needJSON(t), "savedAt")
	before := env.mustReadAnnotationsDisk(rel)

	for _, c := range []struct{ what, body, want string }{
		{"未知 type", `[{"id":"x","type":"完全没见过的类型","range":{"start":0,"end":1}}]`, "annotations[0]: invalid type: 完全没见过的类型"},
		{"缺 type", `[{"id":"x","note":"没有 type","range":{"start":0,"end":1}}]`, "annotations[0]: invalid type: "},
		{"非法 status", `[{"id":"x","type":"comment","status":"closed","range":{"start":0,"end":1}}]`, "annotations[0]: invalid status: closed"},
		{"range 起点为负", `[{"id":"x","type":"comment","range":{"start":-1,"end":1}}]`, "annotations[0]: invalid range"},
		{"第 2 条缺 range（零宽）", `[{"id":"a","type":"comment","range":{"start":0,"end":1}},{"id":"b","type":"comment"}]`, "annotations[1]: invalid range"},
		{"第 2 条 id 重复", `[{"id":"d","type":"comment","range":{"start":0,"end":1}},{"id":"d","type":"highlight","range":{"start":0,"end":2}}]`, "annotations[1]: duplicate id: d"},
	} {
		env.postJSON(postURL, `{"annotations":`+c.body+`}`).needError(t, http.StatusBadRequest, c.want)
		if env.mustReadAnnotationsDisk(rel) != before {
			t.Errorf("%s 被拒之后落盘标注文件被改动了", c.what)
		}
		obj := env.get(getURL).needStatus(t, http.StatusOK).needJSON(t)
		if l := obj["annotations"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != "ann_keep" {
			t.Errorf("%s 被拒之后列表 = %v, want 仍只有 ann_keep", c.what, l)
		}
		if obj["savedAt"] != baseSavedAt {
			t.Errorf("%s 被拒之后 savedAt 水位从 %q 变成了 %q（说明文件被写过）", c.what, baseSavedAt, obj["savedAt"])
		}
	}

	// 校验排在 ifSavedAt 之后：水位过期 + 内容非法 → 仍是 409，不给 400。
	env.postJSON(postURL, `{"annotations":[{"id":"x","type":"完全没见过的类型","range":{"start":0,"end":1}}],"ifSavedAt":"2000-01-01T00:00:00Z"}`).
		needError(t, http.StatusConflict, "annotations changed concurrently, reload first")

	// 合法但带缺省值：空 status → open、空 id → ann_ 前缀；GET 与磁盘都是规范化后的那一份。
	norm := env.postJSON(postURL, `{"annotations":[`+
		`{"id":"ann_open","type":"highlight","range":{"start":1,"end":3,"text":"文一"}},`+
		`{"type":"comment","note":"空 id 空 status","range":{"start":999999,"end":1000000,"text":"越界也无所谓"}}]}`).
		needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, norm, "ok", "count", "savedAt")
	if norm["ok"] != true || norm["count"] != float64(2) {
		t.Fatalf("规范化保存的响应 = %#v, want {ok:true,count:2,savedAt:…}", norm)
	}
	newSavedAt := needRFC3339Nano(t, norm, "savedAt")
	list := env.get(getURL).needStatus(t, http.StatusOK).needJSON(t)["annotations"].([]any)
	if len(list) != 2 {
		t.Fatalf("规范化后列表长度 = %d, want 2", len(list))
	}
	first, _ := list[0].(map[string]any)
	second, _ := list[1].(map[string]any)
	if first["id"] != "ann_open" || first["status"] != "open" {
		t.Errorf("显式 id 那条 = %#v, want id 保留、status 补成 open", first)
	}
	if sid, _ := second["id"].(string); !strings.HasPrefix(sid, "ann_") || sid == "" {
		t.Errorf("空 id 没生成 ann_ 前缀: %#v", second["id"])
	}
	if second["status"] != "open" {
		t.Errorf("空 status 没补成 open: %#v", second)
	}
	if second["range"].(map[string]any)["end"] != float64(1000000) {
		t.Errorf("形状合法的越界 range 不该被服务端校正: %#v", second["range"])
	}
	var onDisk map[string]any
	if err := json.Unmarshal([]byte(env.mustReadAnnotationsDisk(rel)), &onDisk); err != nil {
		t.Fatalf("落盘标注文件不是合法 JSON: %v", err)
	}
	sameJSONText(t, onDisk["annotations"], list, "落盘 annotations vs GET（规范化后的列表才是落盘的那一份）")

	// 前端乐观并发往返：拿写响应里的 savedAt 再保存 → 200（app.js 成功后刷新 state.annSavedAt 的就是它）。
	annNextObj := env.postJSON(postURL, `{"annotations":[{"id":"ann_next","type":"comment","range":{"start":0,"end":1,"text":"正"}}],"ifSavedAt":"`+newSavedAt+`"}`).
		needStatus(t, http.StatusOK).needJSON(t)
	annNextSavedAt := needRFC3339Nano(t, annNextObj, "savedAt")
	// 「全修」批次 2 起 savedAt 是 RFC3339Nano：同一秒内的连续两次写入水位也必须不同，
	// 否则「两次改动落在同一秒」这种并发就检测不出来。
	if annNextSavedAt == newSavedAt {
		t.Fatalf("连续两次写入的 savedAt 水位相同（%q）：Nano 精度没生效", newSavedAt)
	}
	// 模拟「别处又改过一次」：现在只要一次自然写入就够了，不必再把 mtime 推后 2 分钟；
	// 手里那份 annNextSavedAt 就此过期 → 409，错误文案正是 app.js 判定 409 的依据。
	elsewhereObj := env.postJSON(postURL, `{"annotations":[{"id":"ann_elsewhere","type":"comment","range":{"start":0,"end":1,"text":"正"}}],"ifSavedAt":"`+annNextSavedAt+`"}`).
		needStatus(t, http.StatusOK).needJSON(t)
	elsewhereSavedAt := needRFC3339Nano(t, elsewhereObj, "savedAt")
	env.postJSON(postURL, `{"annotations":[{"id":"ann_stale","type":"comment","range":{"start":0,"end":1,"text":"正"}}],"ifSavedAt":"`+annNextSavedAt+`"}`).
		needError(t, http.StatusConflict, "annotations changed concurrently, reload first")
	// 再钉一个带纳秒的确定 mtime：水位必须按 RFC3339Nano 原样回带（小数秒在、尾零按 Go 规则消掉），
	// 用与磁盘真值相等把精度钉死，不靠「勉强能解析」蒙混过关。
	pushed := time.Date(2030, 1, 1, 0, 0, 0, 123456700, time.UTC)
	if err := os.Chtimes(env.annotationsDiskPath(rel), pushed, pushed); err != nil {
		t.Fatalf("改动标注文件 mtime 失败: %v", err)
	}
	if s := env.get(getURL).needStatus(t, http.StatusOK).needJSON(t)["savedAt"]; s != pushed.Format(time.RFC3339Nano) {
		t.Fatalf("savedAt 水位没跟上 mtime: %#v, want %q", s, pushed.Format(time.RFC3339Nano))
	}
	env.postJSON(postURL, `{"annotations":[{"id":"ann_stale2","type":"comment","range":{"start":0,"end":1,"text":"正"}}],"ifSavedAt":"`+elsewhereSavedAt+`"}`).
		needError(t, http.StatusConflict, "annotations changed concurrently, reload first")
	if l := env.get(getURL).needJSON(t)["annotations"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != "ann_elsewhere" {
		t.Errorf("409 之后列表 = %v, want 只有上一次成功的 ann_elsewhere", l)
	}

	// 空串 ifSavedAt 与「还没有标注文件」的场景一致：首次保存 200，文件出来后同样的空串就 409。
	const freshRel = "ch/fresh.md"
	freshURL := "/api/annotations?" + apiQ(map[string]string{"path": freshRel})
	if s := env.get(freshURL).needStatus(t, http.StatusOK).needJSON(t)["savedAt"]; s != "" {
		t.Errorf("还没有标注文件时 savedAt = %#v, want 空串（前端 state.annSavedAt 的初始值就是这个）", s)
	}
	env.postJSON(freshURL, `{"annotations":[{"id":"ann_first","type":"comment","range":{"start":0,"end":1}}],"ifSavedAt":""}`).
		needStatus(t, http.StatusOK)
	env.postJSON(freshURL, `{"annotations":[{"id":"ann_second","type":"comment","range":{"start":0,"end":1}}],"ifSavedAt":""}`).
		needError(t, http.StatusConflict, "annotations changed concurrently, reload first")
}

// 锁契约 3/4：POST /api/annotations/add 的响应就是那条标注本身（不是 {ok:…} 包装，摊平带 savedAt），
// 缺省字段由服务端补：id 前缀 ann_、status open、created_at/updated_at 为 RFC3339；
// range 永远是有三个字段的对象，不会是 null。
// 「全修」第一批改写：type 必须属于五类枚举（缺省/未知 → 400 "invalid type"）、
// range 必须形状合法（start>=0 且 end>start，否则 400 "invalid range"）、稿件本体必须存在（404）。
func TestAPI_AnnotationsAdd_ResponseShapeAndServerSideDefaults(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "ch/a.md"
	env.writeManuscript(rel, "# 第一章\n\n主角推开门，屋里很安静。\n")
	url := "/api/annotations/add?" + apiQ(map[string]string{"path": rel})

	resp := env.postJSON(url, `{"type":"highlight","author":"张三","note":"时序有点跳","range":{"start":10,"end":15,"text":"推开门"}}`).
		needStatus(t, http.StatusOK)
	obj := resp.needJSON(t)
	needKeys(t, obj, "id", "type", "author", "note", "range", "status", "created_at", "updated_at", "savedAt")
	id, _ := obj["id"].(string)
	if !strings.HasPrefix(id, "ann_") {
		t.Errorf("自动生成的 id = %q, want ann_ 前缀", id)
	}
	if obj["type"] != "highlight" || obj["author"] != "张三" || obj["note"] != "时序有点跳" {
		t.Errorf("原样字段被改写: %#v", obj)
	}
	if obj["status"] != "open" {
		t.Errorf("缺省 status = %#v, want open", obj["status"])
	}
	needKeys(t, obj["range"].(map[string]any), "start", "end", "text")
	needRFC3339Nano(t, obj, "savedAt") // 写操作成功后水位必须带上，而且是纳秒级
	created := needRFC3339(t, obj, "created_at")
	updated := needRFC3339(t, obj, "updated_at")
	if ct, err := time.Parse(time.RFC3339, created); err != nil {
		t.Errorf("created_at 解析失败: %v", err)
	} else if ut, err := time.Parse(time.RFC3339, updated); err == nil && ut.Before(ct) {
		t.Errorf("updated_at(%s) 早于 created_at(%s)", updated, created)
	}

	// 只有 note、没给 range → 400 "invalid range"（旧契约收 {0,0,""}，新契约按形状校验改写）。
	env.postJSON(url, `{"type":"comment","note":"没选中文本"}`).needError(t, http.StatusBadRequest, "invalid range")
	// 缺 type → 400 "invalid type: "；未知 type → 400 "invalid type: 完全没见过的类型"。
	env.postJSON(url, `{"note":"没有 type","range":{"start":0,"end":1}}`).needError(t, http.StatusBadRequest, "invalid type")
	env.postJSON(url, `{"type":"完全没见过的类型","note":"x","range":{"start":0,"end":1}}`).
		needError(t, http.StatusBadRequest, "invalid type: 完全没见过的类型")
	// 非法 status → 400；但 status 缺省仍默认 open（见上面的成功用例）。
	env.postJSON(url, `{"type":"comment","status":"wip","range":{"start":0,"end":1}}`).
		needError(t, http.StatusBadRequest, "invalid status: wip")
	// 形状合法、但指向正文里根本没有的位置 → 仍 200（服务端不按字节比对正文，偏移是前端 UTF-16 语义）。
	env.postJSON(url, `{"type":"comment","note":"没比对正文","range":{"start":999999,"end":1000000,"text":"无中生有"}}`).
		needStatus(t, http.StatusOK)

	// 显式给的 id / status / created_at 会被保留，updated_at 由服务端刷新。
	const fixedCreated = "2020-01-02T03:04:05Z"
	kept := env.postJSON(url, `{"id":"ann_mine","type":"comment","status":"resolved","created_at":"`+fixedCreated+
		`","note":"复核过","range":{"start":0,"end":2,"text":"第一章"}}`).needStatus(t, http.StatusOK).needJSON(t)
	if kept["id"] != "ann_mine" || kept["status"] != "resolved" || kept["created_at"] != fixedCreated {
		t.Errorf("显式字段没保留: %#v", kept)
	}
	if kept["updated_at"] == fixedCreated {
		t.Errorf("updated_at 应由服务端刷新, got %v", kept["updated_at"])
	}
	needRFC3339(t, kept, "updated_at")

	// 列表顺序 = 追加顺序，且都是同一份落盘数据（被 400 拒掉的三条不在其中）。
	list := env.get("/api/annotations?" + apiQ(map[string]string{"path": rel})).needJSON(t)["annotations"].([]any)
	if len(list) != 3 {
		t.Fatalf("三条成功 add 之后列表长度 = %d, want 3", len(list))
	}
	if first, ok := list[0].(map[string]any); !ok || first["id"] != id {
		t.Errorf("第 1 项 id = %#v, want %q（列表顺序必须是追加顺序）", list[0], id)
	}
	if second, ok := list[1].(map[string]any); !ok || second["note"] != "没比对正文" {
		t.Errorf("第 2 项应是形状合法但越界的那条: %#v", list[1])
	}
	if last, ok := list[2].(map[string]any); !ok || last["id"] != "ann_mine" {
		t.Errorf("第 3 项 id = %#v, want ann_mine", list[2])
	}
}

// 锁契约 3/4：update / delete 的响应形状与「找不到就 404」语义。
// 「全修」第一批改写：update 响应回传改后的整条 {ok,annotation,savedAt}；
// delete 响应 {ok,removed,count,savedAt}、只删第一条，没删到 → 404；
// 两者对「本来不存在标注文件」的 path 都返回 404 且**不再**凭空落盘（旧契约会落空文件/200）。
func TestAPI_AnnotationsUpdateAndDeleteShapesAndMissingIDSemantics(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "ch/a.md"
	env.writeManuscript(rel, "正文一段。\n")
	addURL := "/api/annotations/add?" + apiQ(map[string]string{"path": rel})
	getURL := "/api/annotations?" + apiQ(map[string]string{"path": rel})
	ann := env.postJSON(addURL, `{"id":"ann_x","type":"comment","author":"张三","note":"原文","range":{"start":0,"end":2,"text":"正文"}}`).
		needStatus(t, http.StatusOK).needJSON(t)
	if ann["id"] != "ann_x" {
		t.Fatalf("预置标注失败: %#v", ann)
	}

	// update 成功：响应 {ok,annotation(改后整条),savedAt}，前端不必再 GET。
	upURL := "/api/annotations/update?" + apiQ(map[string]string{"path": rel, "id": "ann_x"})
	up := env.postJSON(upURL, `{"note":"改过的批注","status":"resolved"}`).needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, up, "ok", "annotation", "savedAt")
	if up["ok"] != true {
		t.Errorf("update 响应 = %#v, want ok:true", up)
	}
	echo, _ := up["annotation"].(map[string]any)
	if echo == nil || echo["id"] != "ann_x" || echo["note"] != "改过的批注" || echo["status"] != "resolved" {
		t.Errorf("update 应回传改后的整条标注: %#v", up["annotation"])
	}
	if echo != nil && (echo["author"] != "张三" || echo["type"] != "comment") {
		t.Errorf("update 把没 patch 的字段改掉了: %#v", echo)
	}
	needRFC3339Nano(t, up, "savedAt")
	got := env.get(getURL).needJSON(t)["annotations"].([]any)[0].(map[string]any)
	if got["note"] != "改过的批注" || got["status"] != "resolved" {
		t.Errorf("update 没落到列表里: %#v", got)
	}
	// 空 patch 也算成功：只刷新 updated_at，note / status 原样保留。
	env.postJSON(upURL, `{}`).needStatus(t, http.StatusOK)
	if after := env.get(getURL).needJSON(t)["annotations"].([]any)[0].(map[string]any); after["note"] != "改过的批注" || after["status"] != "resolved" {
		t.Errorf("空 patch 改动了字段: %#v", after)
	}
	// id 不存在 → 404 + {error}，且落盘文件一字未改。
	beforeMiss := env.mustReadAnnotationsDisk(rel)
	missURL := "/api/annotations/update?" + apiQ(map[string]string{"path": rel, "id": "ann_ghost"})
	env.postJSON(missURL, `{"status":"resolved"}`).needError(t, http.StatusNotFound, "annotation not found")
	if env.mustReadAnnotationsDisk(rel) != beforeMiss {
		t.Errorf("update 未命中时不该改动落盘文件")
	}
	// 非法枚举 patch → 400，且不写盘。
	env.postJSON(upURL, `{"status":"wip"}`).needError(t, http.StatusBadRequest, "invalid status: wip")
	if env.mustReadAnnotationsDisk(rel) != beforeMiss {
		t.Errorf("非法枚举的 update 不该写盘")
	}

	// delete 成功：{ok,removed:1,count,savedAt}；再删同一个 id → 404（旧契约的「重复删仍 200」已废除）。
	delURL := "/api/annotations/delete?" + apiQ(map[string]string{"path": rel, "id": "ann_x"})
	del := env.postJSON(delURL, "").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, del, "ok", "removed", "count", "savedAt")
	if del["ok"] != true || del["removed"] != float64(1) || del["count"] != float64(0) {
		t.Errorf("delete 响应 = %#v, want {ok:true,removed:1,count:0,savedAt:…}", del)
	}
	env.postJSON(delURL, "").needError(t, http.StatusNotFound, "annotation not found")
	if after := env.get(getURL).needJSON(t)["annotations"]; len(after.([]any)) != 0 {
		t.Errorf("delete 后列表应空, got %#v", after)
	}

	// 对「从来没有标注文件的 path」update / delete 都 404，且不再落一个空标注文件。
	const ghostRel = "ch/never.md"
	env.postJSON("/api/annotations/update?"+apiQ(map[string]string{"path": ghostRel, "id": "x"}), `{"note":"x"}`).
		needError(t, http.StatusNotFound, "annotation not found")
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": ghostRel, "id": "x"}), "").
		needError(t, http.StatusNotFound, "annotation not found")
	if _, exists := env.readAnnotationsDisk(ghostRel); exists {
		t.Errorf("update / delete 不该凭空创建 %s（旧契约会落空文件，按新契约改写）", env.annotationsDiskPath(ghostRel))
	}
}

// 锁契约 3：/api/export/json 的响应头（下载语义）与响应体形状，
// 并和 /api/annotations 的列表、磁盘文件三方对齐。
func TestAPI_ExportJSON_HeadersAndBodyShapeMatchListAndDisk(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "chapters/notes.md"
	env.writeManuscript(rel, "# 标题\n")
	addURL := "/api/annotations/add?" + apiQ(map[string]string{"path": rel})
	env.postJSON(addURL, `{"id":"ann_1","type":"highlight","author":"张三","note":"n1","range":{"start":1,"end":2,"text":"t"}}`)
	env.postJSON(addURL, `{"id":"ann_2","type":"comment","author":"李四","note":"n2","range":{"start":0,"end":1,"text":""}}`)

	resp := env.get("/api/export/json?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK)
	if ct := resp.header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", ct)
	}
	if cd := resp.header.Get("Content-Disposition"); cd != wantDisposition("notes.annotations.json") {
		t.Errorf("Content-Disposition = %q, want %s（只取 basename 去后缀；ASCII 兜底名与 filename* 都要在）", cd, wantDisposition("notes.annotations.json"))
	}
	obj := resp.needJSON(t)
	needKeys(t, obj, "file", "annotations")
	if obj["file"] != rel {
		t.Errorf("file = %#v, want 原样回显 %q", obj["file"], rel)
	}
	list := env.get("/api/annotations?" + apiQ(map[string]string{"path": rel})).needJSON(t)["annotations"]
	sameJSONText(t, obj["annotations"], list, "export/json 的 annotations vs /api/annotations 的列表")
	var onDisk map[string]any
	if err := json.Unmarshal([]byte(env.mustReadAnnotationsDisk(rel)), &onDisk); err != nil {
		t.Fatalf("落盘标注文件解析失败: %v", err)
	}
	sameJSONText(t, obj["annotations"], onDisk["annotations"], "export/json vs 落盘文件")
}

// 锁契约 3：/api/export/md 的导出头注释、正文原样、批注索引段的编号与类型标签，
// 以及「空 quoted / 空 note 不输出对应行」。
func TestAPI_ExportMD_HeaderCommentBodyAndAnnotationIndex(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "chapters/notes.md"
	manuscript := "# 标题\n\n主角推开门，屋里很安静。\n\n他回头看了一眼。\n"
	env.writeManuscript(rel, manuscript)
	addURL := "/api/annotations/add?" + apiQ(map[string]string{"path": rel})
	env.postJSON(addURL, `{"id":"a1","type":"highlight","author":"张三","note":"时序有点跳","range":{"start":3,"end":8,"text":"主角推开门"}}`)
	env.postJSON(addURL, `{"id":"a2","type":"insert","author":"李四","note":"建议补一句环境描写","range":{"start":0,"end":1,"text":""}}`)
	env.postJSON(addURL, `{"id":"a3","type":"delete","author":"王五","range":{"start":2,"end":9,"text":"他回头看了一眼"}}`)
	env.postJSON(addURL, `{"id":"a4","type":"comment","author":"赵六","range":{"start":0,"end":1,"text":""}}`)
	env.postJSON("/api/annotations/update?"+apiQ(map[string]string{"path": rel, "id": "a1"}), `{"status":"resolved"}`).
		needStatus(t, http.StatusOK)

	resp := env.get("/api/export/md?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK)
	if ct := resp.header.Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/markdown; charset=utf-8", ct)
	}
	if cd := resp.header.Get("Content-Disposition"); cd != wantDisposition("notes.reviewed.md") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	body := resp.text()
	if !strings.HasPrefix(body, "<!-- just-edit export | file: "+rel+" | time: ") {
		t.Errorf("导出头注释不对，开头是: %q", truncate(body, 90))
	}
	m := exportHeaderRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("导出头注释里的 time 不是 RFC3339: %q", truncate(body, 160))
	}
	if _, err := time.Parse(time.RFC3339, m[1]); err != nil {
		t.Errorf("导出头 time = %q 解析失败: %v", m[1], err)
	}
	if !strings.Contains(body, "\n\n"+manuscript) {
		t.Errorf("导出正文没有原样包含稿件全文")
	}
	if !strings.Contains(body, "## Review Annotations (4)") {
		t.Errorf("没有批注索引标题（或条数不对）:\n%s", truncate(body, 600))
	}
	for _, want := range []string{
		"### [1] highlight - 张三 (resolved)",
		"> quoted: 主角推开门",
		"note: 时序有点跳",
		"### [2] insert-suggest - 李四 (open)",
		"note: 建议补一句环境描写",
		"### [3] delete-mark - 王五 (open)",
		"> quoted: 他回头看了一眼",
		"### [4] comment - 赵六 (open)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("导出正文缺少 %q:\n%s", want, truncate(body, 800))
		}
	}
	// 没给 note 的标注不应输出 "note:" 行；没给 range.text 的不应输出 "> quoted:" 行。
	if strings.Contains(body, "### [4] comment - 赵六 (open)\n\nnote:") {
		t.Errorf("空 note 也输出了 note 行")
	}
	if strings.Contains(body, "### [2] insert-suggest - 李四 (open)\n\n> quoted:") {
		t.Errorf("空 range.text 也输出了 quoted 行")
	}
}

// exportHeaderRe 抓导出头注释里的时间戳。
var exportHeaderRe = regexp.MustCompile(`(?m)^<!-- just-edit export \| file: \S+ \| time: (\S+) -->$`)

// 锁契约 3/4：/api/upload 成功形状 {ok,path,size}；rename 与 dir 的落点；
// 文件名里的目录成分被剥离（防穿越）；.json 也允许上传。
func TestAPI_Upload_SuccessShapeDirRenameAndBaseNameStripping(t *testing.T) {
	env := newAPIEnv(t)

	resp := env.upload("/api/upload", map[string]string{"dir": "ch"}, "笔记.md", []byte("正文 N")).needStatus(t, http.StatusOK)
	obj := resp.needJSON(t)
	needKeys(t, obj, "ok", "path", "size", "contentHash")
	if obj["ok"] != true || obj["path"] != "ch/笔记.md" || obj["size"] != float64(len("正文 N")) {
		t.Fatalf("上传响应 = %#v, want {ok:true,path:\"ch/笔记.md\",size:%d}", obj, len("正文 N"))
	}
	if env.readRoot("ch/笔记.md") != "正文 N" {
		t.Errorf("上传内容没落盘")
	}

	// rename 覆盖原始文件名；不带 dir 就落在根上。
	rn := env.upload("/api/upload", map[string]string{"rename": "final.md"}, "orig.md", []byte("R")).needStatus(t, http.StatusOK).needJSON(t)
	if rn["path"] != "final.md" {
		t.Errorf("rename 后的 path = %#v, want final.md", rn["path"])
	}
	// 恶意文件名：目录成分必须被剥掉，最终落在根内。
	evil := env.upload("/api/upload", nil, "../../evil.md", []byte("E")).needStatus(t, http.StatusOK).needJSON(t)
	if evil["path"] != "evil.md" {
		t.Errorf("上传文件名里的 .. 没被剥掉: %#v", evil["path"])
	}
	if _, err := os.Stat(filepath.Join(env.base(), "evil.md")); !os.IsNotExist(err) {
		t.Errorf("上传把文件写到了稿件根之外")
	}
	// .json / .txt / .markdown 都在白名单里。
	for _, name := range []string{"a.json", "b.txt", "c.markdown"} {
		env.upload("/api/upload", nil, name, []byte("x")).needStatus(t, http.StatusOK)
	}
}

// 锁契约 4：上传同名不覆盖 → 409，且原文件内容一个字节都没变；overwrite=true 才替换。
func TestAPI_Upload_Conflict409DoesNotOverwriteThenOverwriteWorks(t *testing.T) {
	env := newAPIEnv(t)
	first := env.upload("/api/upload", nil, "dup.md", []byte("第一版")).needStatus(t, http.StatusOK)
	_ = first

	conflict := env.upload("/api/upload", nil, "dup.md", []byte("第二版")).needError(t, http.StatusConflict, "文件已存在", "dup.md")
	if conflict == "" {
		t.Errorf("409 的错误文案不该为空")
	}
	if env.readRoot("dup.md") != "第一版" {
		t.Errorf("409 之后原文件被改了（同名上传必须不覆盖）")
	}
	forced := env.upload("/api/upload", map[string]string{"overwrite": "true"}, "dup.md", []byte("第二版")).
		needStatus(t, http.StatusOK).needJSON(t)
	if forced["size"] != float64(len("第二版")) {
		t.Errorf("覆盖上传响应 = %#v", forced)
	}
	if env.readRoot("dup.md") != "第二版" {
		t.Errorf("overwrite=true 没真的覆盖")
	}
	// overwrite 只有字面 "true" 才算覆盖，其它值一律按不覆盖处理（409）。
	env.upload("/api/upload", map[string]string{"overwrite": "1"}, "dup.md", []byte("第三版")).
		needStatus(t, http.StatusConflict)
	if env.readRoot("dup.md") != "第二版" {
		t.Errorf("overwrite=1 不该覆盖")
	}
}

// 锁契约 4：上传侧的各种非法输入都是 400/405 + {error}，绝不 500。
func TestAPI_Upload_GuardsRejectMalformedRequestsAndBadNames(t *testing.T) {
	env := newAPIEnv(t)

	env.get("/api/upload").needError(t, http.StatusMethodNotAllowed, "POST only")
	// 根本不是 multipart
	guardCases := []struct {
		what     string
		resp     *apiResp
		wantText string
	}{
		{"非 multipart 请求体", env.postRaw("/api/upload", strings.NewReader("不是 multipart"), "application/json"), "解析上传失败"},
		{"multipart 缺 file 字段", env.upload("/api/upload", map[string]string{"dir": "."}, "", nil), "缺少表单字段 file"},
		{"后缀不在白名单", env.upload("/api/upload", nil, "tool.exe", []byte("MZ")), "仅支持 .md/.markdown/.txt/.json"},
		{"rename 把文件名变成 .", env.upload("/api/upload", map[string]string{"rename": "."}, "ok.md", []byte("x")), "非法文件名"},
		{"dir 想穿越出根", env.upload("/api/upload", map[string]string{"dir": "../evil"}, "ok.md", []byte("x")), "path escapes root"},
	}
	for _, c := range guardCases {
		c.resp.needError(t, http.StatusBadRequest, c.wantText)
		c.resp.needNoServerError(t)
	}
	if _, err := os.Stat(filepath.Join(env.base(), "evil", "ok.md")); !os.IsNotExist(err) {
		t.Errorf("dir=../evil 竟然写到了根外")
	}
}

// ---------------- 契约 4：边界与错误语义（全部真临时目录 + 真请求触发） ----------------

// 锁契约 4：缺 path 参数时**全部**文件类 / 标注类接口一致 400 "missing ?path="（export/md 走
// resolve 给 400 "empty path"，也算同结论的 400）。「全修」第一批把 add / update / delete /
// export/json 的 path 守卫补齐了：旧契约「不校验 path、空 path 往 .just-edit/.annotations.json
// 写隐藏文件」已废除，并且这些 400 之后磁盘上不该多出任何文件。
func TestAPI_Boundary_MissingPathParamVariesByEndpoint(t *testing.T) {
	env := newAPIEnv(t)
	env.writeManuscript("m.md", "正文一段")

	env.get("/api/file").needError(t, http.StatusBadRequest, "missing ?path=")
	env.postJSON("/api/file", "正文").needError(t, http.StatusBadRequest, "missing ?path=")
	env.get("/api/annotations").needError(t, http.StatusBadRequest, "missing ?path=")
	env.postJSON("/api/annotations", `{"annotations":[]}`).needError(t, http.StatusBadRequest, "missing ?path=")
	empty := env.get("/api/file?" + apiQ(map[string]string{"path": ""}))
	empty.needError(t, http.StatusBadRequest, "missing ?path=")

	env.postJSON("/api/annotations/add", `{"id":"ann_no_path","type":"comment","note":"没有 path 也收","range":{"start":0,"end":1}}`).
		needError(t, http.StatusBadRequest, "missing ?path=")
	env.postJSON("/api/annotations/update?id=x", `{"note":"x"}`).needError(t, http.StatusBadRequest, "missing ?path=")
	env.postJSON("/api/annotations/delete?id=x", "").needError(t, http.StatusBadRequest, "missing ?path=")
	env.get("/api/export/json").needError(t, http.StatusBadRequest, "missing ?path=")
	env.get("/api/export/md").needError(t, http.StatusBadRequest, "empty path")

	// update / delete 给了 path 但标注文件本来不存在 → 404 "annotation not found"，不落盘
	// （旧契约「update 缺 id 404 / delete 缺 id 200+count」按新语义改写：没标注文件就都是 404）。
	env.postJSON("/api/annotations/update?"+apiQ(map[string]string{"path": "m.md"}), `{"note":"x"}`).
		needError(t, http.StatusNotFound, "annotation not found")
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": "m.md", "id": "ghost"}), "").
		needError(t, http.StatusNotFound, "annotation not found")

	// 上面所有被拒的请求都没在稿件根里留下任何新文件（只有 m.md 一个）。
	if names := env.rootFileNames(); strings.Join(names, "|") != "m.md" {
		t.Errorf("缺 path / 缺标注文件的写请求不该在磁盘上留下东西, 实际: %v", names)
	}
}

// 锁契约 4：路径穿越的各种写法都不能读出 / 写进稿件根之外的文件。
// 顺带锁定「绝对路径不报 400，而是被拼接进根内 → 400/404」这一当前行为（见发现清单）。
func TestAPI_Boundary_PathTraversalVariantsNeverEscapeRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("建稿件根失败: %v", err)
	}
	const outsideSecret = "根外的正文，绝不该被读到"
	outside := filepath.Join(base, "outside-secret.md")
	if err := os.WriteFile(outside, []byte(outsideSecret), 0o644); err != nil {
		t.Fatalf("写根外靶文件失败: %v", err)
	}
	env := newAPIEnvWithStaticAt(t, os.DirFS(t.TempDir()), root)

	// 这些写法必须在 resolve 那一层就被拦掉（400），且响应里不带根外内容。
	// 注意：apiQ 会做 URL 编码，所以 "../" 上线就是 "..%2F"，服务端解码后仍然被拦 ——
	// 正是「URL 编码的 ..%2f」这一类攻击面。
	blocked := []string{
		"../outside-secret.md",
		"..//outside-secret.md",
		"./../outside-secret.md",
		`..\outside-secret.md`,
		`..\..\outside-secret.md`,
		"a/b/../../../outside-secret.md",
		"/../outside-secret.md",
	}
	for _, v := range blocked {
		resp := env.get("/api/file?" + apiQ(map[string]string{"path": v}))
		msg := resp.needError(t, http.StatusBadRequest, "path escapes root")
		if strings.Contains(msg, outsideSecret) || strings.Contains(msg, "outside-secret") {
			t.Errorf("path=%q 的错误文案泄漏了根外文件名或内容: %q", v, msg)
		}
		resp.needNoServerError(t)
	}

	// 双重编码（wire 上真的出现 ..%252F）不会被解码成穿越，落到根内 → 404，同样读不到根外内容。
	for _, wire := range []string{"/api/file?path=..%252Foutside-secret.md", "/api/file?path=..%255coutside-secret.md"} {
		resp := env.get(wire)
		resp.needStatus(t, http.StatusNotFound)
		if strings.Contains(resp.text(), outsideSecret) {
			t.Errorf("%s 读到了根外内容", wire)
		}
	}

	// 绝对路径 / 前导斜杠：不报 400，而是被拼到根内变成不存在的文件 → 404（既不泄漏也不误放行）。
	// 同理 "a/b/../../x" 只在「还在根内」时放行 —— resolve 拦的是越界，不是 .. 本身。
	for _, v := range []string{"/outside-secret.md", `C:/Windows/win.ini`, `C:\Windows\win.ini`, "/etc/hosts", "a/b/../../outside-secret.md"} {
		resp := env.get("/api/file?" + apiQ(map[string]string{"path": v}))
		resp.needStatus(t, http.StatusNotFound)
		if strings.Contains(resp.text(), outsideSecret) {
			t.Errorf("path=%q 读到了根外内容", v)
		}
	}

	// 写入侧同样拦得住，而且真的没在根外落地。
	env.postRaw("/api/file?"+apiQ(map[string]string{"path": "../evil-write.md"}), strings.NewReader("坏"), "text/plain").
		needError(t, http.StatusBadRequest, "path escapes root")
	// 读一个不存在的稿件 → 404；但读取侧没有后缀白名单（.exe 也能读，见发现清单）
	env.writeManuscript("tool.exe", "MZ 二进制")
	env.get("/api/file?"+apiQ(map[string]string{"path": "tool.exe"})).needStatus(t, http.StatusOK)
	env.postRaw("/api/file?"+apiQ(map[string]string{"path": "evil.exe"}), strings.NewReader("MZ"), "text/plain").
		needStatus(t, http.StatusOK) // 保存同样不看后缀（发现清单）

	// 导出两侧现在给同一个结论：同一个非法 path，export/md 与 export/json 都是 400。
	env.get("/api/export/md?"+apiQ(map[string]string{"path": "../outside-secret.md"})).
		needError(t, http.StatusBadRequest, "path escapes root")
	env.get("/api/export/json?"+apiQ(map[string]string{"path": "../../etc/passwd"})).
		needError(t, http.StatusBadRequest, "path escapes root")

	// 标注读写接口现在也统一有 path 守卫：穿越 path → 400，不再把穿越片段转义成
	// .just-edit 里的一个普通文件名（旧契约如此，按新语义改写并断言没有多出转义文件）。
	env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": "../../etc/passwd"}),
		`{"id":"a","type":"comment","note":"n","range":{"start":0,"end":1}}`).
		needError(t, http.StatusBadRequest, "path escapes root")
	env.postJSON("/api/annotations/update?"+apiQ(map[string]string{"path": "../../etc/passwd", "id": "a"}), `{"note":"x"}`).
		needError(t, http.StatusBadRequest, "path escapes root")
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": "../../etc/passwd", "id": "a"}), "").
		needError(t, http.StatusBadRequest, "path escapes root")
	env.get("/api/annotations?"+apiQ(map[string]string{"path": "../../etc/passwd"})).
		needError(t, http.StatusBadRequest, "path escapes root")
	env.postJSON("/api/annotations?"+apiQ(map[string]string{"path": "../../etc/passwd"}), `{"annotations":[]}`).
		needError(t, http.StatusBadRequest, "path escapes root")
	if _, err := os.Stat(filepath.Join(env.root, ".just-edit", "..__..__etc__passwd.annotations.json")); !os.IsNotExist(err) {
		t.Errorf("穿越 path 应被 resolve 拦成 400，不该在 .just-edit 里落转义文件: %v", err)
	}
	absent := func(rels ...string) {
		for _, r := range rels {
			if _, err := os.Stat(filepath.Join(base, r)); !os.IsNotExist(err) {
				t.Errorf("稿件根之外出现了不该有的文件: %s", r)
			}
		}
	}
	absent("evil-write.md", "evil", "etc", "..__..__etc__passwd.annotations.json", "outside")

	// 最后核对：根外只剩我们自己种下的那个靶文件。
	names := []string{}
	err := filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || strings.HasPrefix(p, root) {
			return nil
		}
		rel, _ := filepath.Rel(base, p)
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("遍历失败: %v", err)
	}
	if strings.Join(names, "|") != "outside-secret.md" {
		t.Errorf("根外文件 = %v, want 只有 outside-secret.md", names)
	}
}

// 锁契约 4：不存在的稿件、非法 JSON、缺字段都必须是 4xx + {error}，绝不 500。
// git 类接口的所有守卫都要在调用 git 之前生效（runGit / runGitAuth 全程 NotCalled）。
func TestAPI_Boundary_InvalidBodiesAndMissingFieldsAreClientErrors(t *testing.T) {
	env := newAPIEnv(t)
	env.writeManuscript("m.md", "正文一段")
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()

	// 稿件不存在 → 404，文案带 file not found
	env.get("/api/file?"+apiQ(map[string]string{"path": "nope.md"})).needError(t, http.StatusNotFound, "file not found")
	// 标注不存在也能读（空列表），但导出 md 需要稿件本体存在
	env.get("/api/export/md?"+apiQ(map[string]string{"path": "nope.md"})).needStatus(t, http.StatusNotFound)

	type bad struct {
		target   string
		body     string
		contains []string
	}
	badBodies := []bad{
		{"/api/annotations?path=m.md", "not json", []string{"invalid json"}},
		{"/api/annotations?path=m.md", `{"annotations":[1,2]}`, []string{"invalid json"}},
		{"/api/annotations?path=m.md", `{"annotations":[{"created_at":"昨天"}]}`, []string{"invalid json"}},
		{"/api/annotations/add?path=m.md", "nope", nil},
		{"/api/annotations/add?path=m.md", "", nil},
		{"/api/annotations/add?path=m.md", `{"range":{`, nil},
		{"/api/annotations/update?path=m.md&id=x", `{"note":`, nil},
	}
	for _, c := range badBodies {
		resp := env.postJSON(c.target, c.body)
		msg := resp.needError(t, http.StatusBadRequest, c.contains...)
		if msg == "" {
			t.Errorf("%s 的 400 响应 error 文案为空", c.target)
		}
		resp.needNoServerError(t)
	}
	// 非法 JSON 绝不能顺手清空已有标注
	if n := len(env.get("/api/annotations?" + apiQ(map[string]string{"path": "m.md"})).needJSON(t)["annotations"].([]any)); n != 0 {
		t.Errorf("非法 body 之后标注列表被改动了: %d 条", n)
	}

	gitBodies := []bad{
		{"/api/git/branch", `{"name":"a b"}`, []string{"分支名不合法"}},
		{"/api/git/branch", `{"name":"--help"}`, []string{"分支名不合法"}},
		{"/api/git/branch", `{"name":"ok","from":"a..b"}`, []string{"基点分支名不合法"}},
		{"/api/git/branch", `{"name":"` + strings.Repeat("x", 201) + `"}`, []string{"分支名不合法"}},
		{"/api/git/branch", "not json", nil},
		{"/api/git/branch", "", nil},
		{"/api/git/checkout", `{}`, []string{"分支名不合法"}},
		{"/api/git/checkout", `{"name":"a\tb"}`, []string{"分支名不合法"}},
		{"/api/git/commit", `{}`, []string{"提交信息不能为空"}},
		{"/api/git/commit", `{"message":"   "}`, []string{"提交信息不能为空"}},
		{"/api/git/commit", `{"message":`, nil},
		{"/api/git/fetch", `{"remote":"--upload-pack=evil"}`, []string{"远端名不合法"}},
		{"/api/git/pull", `{}`, []string{"远端名不合法"}},
		{"/api/git/pull", `{"remote":"origin","branch":"a b"}`, []string{"分支名不合法"}},
		{"/api/git/push", `{"remote":"..origin"}`, []string{"远端名不合法"}},
		{"/api/git/ls-remote", `{"remote":"-x"}`, []string{"远端名不合法"}},
		{"/api/git/ls-remote", `{"remote":"中文 远端"}`, []string{"远端名不合法"}},
		{"/api/git/cred", `{}`, []string{"用户名与密码 / Token 均不能为空"}},
		{"/api/git/cred", `{"username":"u"}`, []string{"用户名与密码 / Token 均不能为空"}},
		{"/api/git/cred", `{"username":"u","password":"` + strings.Repeat("s", 8193) + `"}`, []string{"过长"}},
		{"/api/git/cred", "not json", nil},
		// 提交身份（/api/git/ident）：两个字段要么都填、要么都不填；字符集收紧是给 git 的 config 用的
		{"/api/git/ident", `{"name":"只有名字"}`, []string{"只有 name 不够"}},
		{"/api/git/ident", `{"name":"a<b","email":"x@y.com"}`, []string{"name 不合法"}},
		{"/api/git/ident", `{"name":"a\nb","email":"x@y.com"}`, []string{"name 不合法"}},
		{"/api/git/ident", `{"name":"` + strings.Repeat("长", 60) + `","email":"x@y.com"}`, []string{"name 不合法"}},
		{"/api/git/ident", `{"name":"n","email":"没有 at"}`, []string{"email 不合法"}},
		{"/api/git/ident", `{"name":"n","email":"a@b@c.com"}`, []string{"email 不合法"}},
		{"/api/git/ident", `{"name":"n","email":"a b@x.com"}`, []string{"email 不合法"}},
		{"/api/git/ident", "not json", nil},
	}
	for _, c := range gitBodies {
		resp := env.postJSON(c.target, c.body)
		resp.needError(t, http.StatusBadRequest, c.contains...)
		resp.needNoServerError(t)
	}
	// 守卫失败后内存里不该多出凭据，也不该在磁盘上留下任何文件
	if v := env.get("/api/git/cred-status").needJSON(t); v["configured"] != false {
		t.Errorf("一轮非法凭据请求后 configured = %#v, want false", v["configured"])
	}
	if names := env.rootFileNames(); strings.Join(names, "|") != "m.md" {
		t.Errorf("git 守卫请求不该在稿件根里写文件, 实际: %v", names)
	}
}

// 锁契约 4：range **只做形状校验**（start >= 0 且 end > start，否则 400 "invalid range"），
// 与稿件正文的一致性完全不校验——偏移是前端 JS 的 UTF-16 码元下标，与 Go 字节下标不等价，
// 按字节比对 CJK 必然错位，所以服务端刻意不比对正文（旧用例名 AnnotationRangeIsNeverValidated…，
// 新语义下「不比对正文」仍然成立，「完全不校验」不再成立）。
// type / status 按枚举校验；稿件不存在 → 404，不再允许凭空标注。
func TestAPI_Boundary_AnnotationRangeIsShapeOnlyNeverAgainstManuscript(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "m.md"
	env.writeManuscript(rel, "只有一句话。")
	addURL := "/api/annotations/add?" + apiQ(map[string]string{"path": rel})

	// 形状非法：end<=start（含负 end）与零宽 range → 400 "invalid range"。
	env.postJSON(addURL, `{"id":"ann_absurd","type":"highlight","author":"张三","note":"乱指","range":{"start":999999,"end":-5,"text":"正文里根本没有这段"}}`).
		needError(t, http.StatusBadRequest, "invalid range")
	env.postJSON(addURL, `{"id":"ann_zero","type":"comment","note":"零宽","range":{"start":2,"end":2}}`).
		needError(t, http.StatusBadRequest, "invalid range")
	// 枚举非法：未知 type / 非法 status → 400（旧契约照收，按新语义改写）。
	env.postJSON(addURL, `{"id":"ann_type","type":"完全没见过的类型","author":"李四","note":"x","range":{"start":0,"end":1}}`).
		needError(t, http.StatusBadRequest, "invalid type: 完全没见过的类型")
	env.postJSON(addURL, `{"id":"ann_status","type":"comment","status":"closed","range":{"start":0,"end":1}}`).
		needError(t, http.StatusBadRequest, "invalid status: closed")

	// 形状合法、但完全超出正文且引文对不上 → 仍 200（服务端刻意不按字节比对正文）。
	absurd := env.postJSON(addURL, `{"id":"ann_absurd","type":"highlight","author":"张三","note":"乱指","range":{"start":999999,"end":1000000,"text":"正文里根本没有这段"}}`).
		needStatus(t, http.StatusOK).needJSON(t)
	if absurd["range"].(map[string]any)["end"] != float64(1000000) {
		t.Errorf("服务端居然校正了形状合法的 range: %#v", absurd["range"])
	}
	// delete 的请求体：加了对并发水位之后才解析 body（只为读 ifSavedAt）。
	// 现行契约：空 body / 不带 body 照旧 200；body 是**非法 JSON**（这里给数组）→ 400。
	env.postJSON(addURL, `{"id":"ann_del","type":"comment","note":"待删","range":{"start":0,"end":1}}`).needStatus(t, http.StatusOK)
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "ann_del"}), `[] 这不是对象`).
		needError(t, http.StatusBadRequest, "cannot unmarshal array")
	// 水位对不上 → 409（与整表覆盖同一句文案）；带着正确水位才真删。
	stale := env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "ann_del"}), `{"ifSavedAt":"1999-01-01T00:00:00Z"}`)
	if msgDel := stale.needError(t, http.StatusConflict, "annotations changed concurrently"); msgDel != errAnnConcurrent {
		t.Errorf("delete 水位失败的文案 = %q, want 与整表覆盖同一句 %q", msgDel, errAnnConcurrent)
	}
	fresh := env.get("/api/annotations?" + apiQ(map[string]string{"path": rel})).needJSON(t)["savedAt"].(string)
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "ann_del"}),
		fmt.Sprintf(`{"ifSavedAt":%q}`, fresh)).needStatus(t, http.StatusOK)
	// 不存在的稿件 → 404 "manuscript not found"，且不创建标注文件（旧契约照样落盘，按新语义改写）。
	const ghost = "ch/never-written.md"
	env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": ghost}), `{"id":"ann_ghost","type":"comment","note":"n","range":{"start":0,"end":1}}`).
		needError(t, http.StatusNotFound, "manuscript not found")
	if _, exists := env.readAnnotationsDisk(ghost); exists {
		t.Errorf("给不存在的稿件添加标注不该落盘: %s", env.annotationsDiskPath(ghost))
	}
	// 形状合法但越界的标注会原样进导出 md（说明正文一致性只能在客户端做）。
	body := env.get("/api/export/md?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK).text()
	if !strings.Contains(body, "> quoted: 正文里根本没有这段") || !strings.Contains(body, "### [1] highlight - 张三 (open)") {
		t.Errorf("导出正文没按原样渲染越界标注:\n%s", truncate(body, 600))
	}
}

// ---------------- 契约 6：git / frp 只锁形状与守卫（真跑 git 的部分一律打桩） ----------------

// 锁契约 6：非仓库时 /api/git/status 只返回 {"isRepo":false}，不能出现 branch/changes/recent；
// /api/git/remotes 是空数组不是 null；/api/git/cred-status 只回 configured+isRepo 加三个提交身份字段（name/email/identitySet，都不是秘密）。全程零 git 调用。
func TestAPI_GitNonRepoGuardShapesRunNothing(t *testing.T) {
	env := newAPIEnv(t)
	m := gomocker.NewMocker(t)
	// 同上：让一次性的「非仓库重探」在 LookPath 处停下，这里只钉守卫不放行任何 handler git 工作。
	m.Stub(exec.LookPath).Returns("", exec.ErrNotFound).Once()
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()

	status := env.get("/api/git/status").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, status, "isRepo")
	needNoKeys(t, status, "branch", "changes", "recent")
	if status["isRepo"] != false {
		t.Errorf("isRepo = %#v, want false", status["isRepo"])
	}

	remotesResp := env.get("/api/git/remotes")
	remotes := remotesResp.needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, remotes, "remotes")
	if list, ok := remotes["remotes"].([]any); !ok || len(list) != 0 {
		t.Errorf("非仓库的 remotes 必须是空数组, got %#v", remotes["remotes"])
	}
	if !strings.Contains(remotesResp.text(), `"remotes":[]`) {
		t.Errorf(`非仓库的 remotes 必须序列化成 []，got %s`, truncate(remotesResp.text(), 120))
	}

	cred := env.get("/api/git/cred-status").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, cred, "configured", "isRepo", "name", "email", "identitySet", "nameSource")
	needNoKeys(t, cred, "username", "host", "source", "set_at", "password", "token")
	if cred["configured"] != false || cred["isRepo"] != false {
		t.Errorf("未配置凭据时 = %#v", cred)
	}
}

// 锁契约 6：仓库态 /api/git/status 的形状（isRepo/branch/changes/recent），
// changes 的每项只有 {status,file}，porcelain 的 XY 两列不能被错位解析。
func TestAPI_GitStatusRepoShapeUsesStubbedRunGit(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("rev-parse", "--abbrev-ref", "HEAD").Returns("main\n", "", nil).Once()
	m.Mock(runGit).Expects("status", "--porcelain").
		Returns(" M 章节/第一章.md\nR  old.md -> new.md\n?? untracked.md\n\n", "", nil).Once()
	m.Mock(runGit).Expects("log", "-5", "--pretty=format:%h %s (%an, %ar)").
		Returns("1a2b3c4 改稿 (张三, 2 hours ago)", "", nil).Once()
	m.Mock(runGitAuth).NotCalled()

	obj := env.get("/api/git/status").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, obj, "isRepo", "branch", "changes", "recent")
	if obj["isRepo"] != true {
		t.Errorf("isRepo = %#v, want true", obj["isRepo"])
	}
	if obj["branch"] != "main" {
		t.Errorf("branch = %#v, want 去掉空白后的 main", obj["branch"])
	}
	changes, ok := obj["changes"].([]any)
	if !ok {
		t.Fatalf("changes 必须是数组: %#v", obj["changes"])
	}
	if len(changes) != 3 {
		t.Fatalf("changes 条数 = %d, want 3（porcelain 每行一条，空行丢弃）", len(changes))
	}
	wantChanges := []string{"M|章节/第一章.md", "R|old.md -> new.md", "??|untracked.md"}
	for i, item := range changes {
		c := item.(map[string]any)
		needKeys(t, c, "status", "file")
		got := c["status"].(string) + "|" + c["file"].(string)
		if got != wantChanges[i] {
			t.Errorf("changes[%d] = %q, want %q", i, got, wantChanges[i])
		}
	}
	if _, ok := obj["recent"].(string); !ok {
		t.Errorf("recent 必须是字符串（git log 原样文本）: %#v", obj["recent"])
	}
}

// 锁契约 6：工作区干净时 changes 必须是 []，不是 null。
func TestAPI_GitStatusRepoCleanReturnsEmptyChangesArray(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("rev-parse", "--abbrev-ref", "HEAD").Returns("main", "", nil).Once()
	m.Mock(runGit).Expects("status", "--porcelain").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("log", "-5", "--pretty=format:%h %s (%an, %ar)").Returns("", "", nil).Once()

	resp := env.get("/api/git/status")
	obj := resp.needStatus(t, http.StatusOK).needJSON(t)
	if list, ok := obj["changes"].([]any); !ok || len(list) != 0 {
		t.Errorf("干净工作区的 changes 必须是空数组, got %#v", obj["changes"])
	}
	if !strings.Contains(resp.text(), `"changes":[]`) {
		t.Errorf(`changes 必须序列化成 []，got %s`, truncate(resp.text(), 200))
	}
}

// 锁契约 6：/api/git/branches 的形状（{branches:[...]}，空输出 → []）。
func TestAPI_GitBranchesRepoShapeAndEmptyArray(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "--format=%(refname:short)").Returns("main\ndev\ndata/中文\n\n", "", nil).Once()
	m.Mock(runGit).Expects("branch", "--format=%(refname:short)").Returns("   \n", "", nil).Once()

	obj := env.get("/api/git/branches").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, obj, "branches")
	list := obj["branches"].([]any)
	if strings.Join(toStrList(list), "|") != "main|dev|data/中文" {
		t.Errorf("branches = %v, want [main dev data/中文]", list)
	}
	second := env.get("/api/git/branches")
	secondObj := second.needStatus(t, http.StatusOK).needJSON(t)
	if l := secondObj["branches"].([]any); len(l) != 0 {
		t.Errorf("空分支输出必须是 []，got %v", l)
	}
	if !strings.Contains(second.text(), `"branches":[]`) {
		t.Errorf(`branches 不能序列化成 null，got %s`, truncate(second.text(), 120))
	}
}

// 锁契约 6：/api/git/remotes 的 URL 内嵌凭据必须脱敏，绝不把令牌带给客户端。
func TestAPI_GitRemotesRedactsURLCredentials(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("remote", "-v").Returns(strings.Join([]string{
		"origin\thttps://caizh:ghp_SUPERSECRETVALUE@github.com/zhongjie/edit.git (fetch)",
		"origin\thttps://caizh:ghp_SUPERSECRETVALUE@github.com/zhongjie/edit.git (push)",
		"codeup\tgit@codeup.aliyun.com:team/edit.git (fetch)",
		"codeup\tgit@codeup.aliyun.com:team/edit.git (push)",
		"",
	}, "\n"), "", nil).Once()
	m.Mock(runGitAuth).NotCalled()

	resp := env.get("/api/git/remotes")
	obj := resp.needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, obj, "remotes")
	resp.needSecretFree(t, "ghp_SUPERSECRETVALUE")
	list := obj["remotes"].([]any)
	if len(list) != 2 {
		t.Fatalf("remotes 条数 = %d, want 2（(push) 行跳过、同名去重）", len(list))
	}
	first := list[0].(map[string]any)
	needKeys(t, first, "name", "url")
	if first["url"] != "https://***@github.com/zhongjie/edit.git" {
		t.Errorf("脱敏后的 url = %#v, want https://***@…", first["url"])
	}
	if list[1].(map[string]any)["url"] != "git@codeup.aliyun.com:team/edit.git" {
		t.Errorf("SSH 形式的 url 不该被动: %#v", list[1])
	}
}

// 锁契约 6：branch / checkout / commit 三个写接口的成功形状（git 一律打桩）。
func TestAPI_GitBranchCheckoutCommitShapesWithStubbedGit(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("branch", "feature/新分支", "main").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "feature/新分支").Returns("Switched to branch 'feature/新分支'", "", nil).Once()
	m.Mock(runGit).Expects("checkout", "main").Returns("", "Already on 'main'", nil).Once()
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "改稿一版").Returns("[main 1a2b3c4] 改稿一版\n 1 file changed", "", nil).Once()
	m.Mock(runGitAuth).NotCalled()

	created := env.postJSON("/api/git/branch", `{"name":"feature/新分支","from":"main","checkout":true}`).
		needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, created, "ok", "branch")
	if created["branch"] != "feature/新分支" {
		t.Errorf("branch 回显 = %#v", created["branch"])
	}

	switched := env.postJSON("/api/git/checkout", `{"name":"main"}`).needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, switched, "ok", "output")
	if switched["output"] != "Already on 'main'" {
		t.Errorf("checkout 的 output = %#v, want 去掉空白的 stdout+stderr", switched["output"])
	}

	committed := env.postJSON("/api/git/commit", `{"message":"改稿一版","all":true}`).needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, committed, "ok", "output")
	if !strings.Contains(committed["output"].(string), "1 file changed") {
		t.Errorf("commit 的 output = %#v", committed["output"])
	}
}

// 锁契约 6：fetch / pull / push / ls-remote 的成功形状；远端操作走 runGitAuth(true, …)，
// 参数按展开写死，跑偏就是一次未预期的调用（宁可失败也不放真 git 出去）。
func TestAPI_GitRemoteOpsShapesWithStubbedRunGitAuth(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "fetch", "--prune", "origin").
		Returns(" * [new branch]      main -> origin/main", "From github.com", nil).Once()
	m.Mock(runGitAuth).Expects(true, "fetch").Returns("", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "pull", "--rebase", "origin", "main").Returns("Already up to date.", "", nil).Once()
	m.Mock(runGitAuth).Expects(true, "push", "--set-upstream", "origin", "dev").Returns("", "To github.com:x/y.git", nil).Once()
	m.Mock(runGitAuth).Expects(true, "ls-remote", "--heads", "origin").
		Returns("1a2b3c4\trefs/heads/main\n5d6e7f8\trefs/heads/dev\n", "", nil).Once()
	m.Mock(runGit).NotCalled()

	fetched := env.postJSON("/api/git/fetch", `{"remote":"origin","prune":true}`).needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, fetched, "ok", "output")
	if !strings.Contains(fetched["output"].(string), "origin/main") {
		t.Errorf("fetch output = %#v", fetched["output"])
	}
	// fetch 允许省略 remote（pull / push 不允许，见下一个用例）
	env.postJSON("/api/git/fetch", `{}`).needStatus(t, http.StatusOK).needJSON(t)
	pulled := env.postJSON("/api/git/pull", `{"remote":"origin","branch":"main","rebase":true}`).
		needStatus(t, http.StatusOK).needJSON(t)
	if pulled["output"] != "Already up to date." {
		t.Errorf("pull output = %#v", pulled["output"])
	}
	pushed := env.postJSON("/api/git/push", `{"remote":"origin","branch":"dev","setUpstream":true}`).
		needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, pushed, "ok", "output")
	ls := env.postJSON("/api/git/ls-remote", `{"remote":"origin"}`).needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, ls, "ok", "remote", "branches")
	if ls["remote"] != "origin" || strings.Join(toStrList(ls["branches"].([]any)), "|") != "main|dev" {
		t.Errorf("ls-remote 响应 = %#v", ls)
	}
}

// 锁契约 6（批次 3 的新映射）：远端操作失败按 gitFailure 的分类表给状态码 + category，
// 不再一律 500；响应体恰好是 {error, category}（字段只增不减），
// 且 stderr 里的 URL 内嵌令牌必须被脱敏 —— 分类与写入之前就先脱敏。
func TestAPI_GitRemoteFailureMapsToCategoryStatusesWithRedactedToken(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGitAuth).Expects(true, "push", "origin", "main").Returns("", strings.Join([]string{
		"remote: Support for password authentication was removed.",
		"fatal: Authentication failed for https://caizh:ghp_LEAKEDTOKEN@github.com/zhongjie/edit.git/",
	}, "\n"), errors.New("exit status 128")).Once()
	m.Mock(runGitAuth).Expects(true, "ls-remote", "--heads", "origin").
		Returns("", "fatal: could not read Username for 'https://github.com': terminal prompts disabled", errors.New("exit status 128")).Once()
	m.Mock(runGitAuth).Expects(true, "push", "origin", "dev").
		Returns("", "fatal: unable to access 'https://github.com/zhongjie/edit.git/': Could not resolve host: github.com", errors.New("exit status 128")).Once()
	m.Mock(runGitAuth).Expects(true, "push", "origin", "feat").Returns("",
		"To github.com:zhongjie/edit.git\n ! [rejected]        feat -> feat (non-fast-forward)", errors.New("exit status 1")).Once()
	m.Mock(runGit).NotCalled()

	resp := env.postJSON("/api/git/push", `{"remote":"origin","branch":"main"}`)
	msg := resp.needGitError(t, http.StatusUnauthorized, "auth", "Authentication failed")
	resp.needSecretFree(t, "ghp_LEAKEDTOKEN")
	if !strings.Contains(msg, "https://***@") {
		t.Errorf("401 的 error 文案里 URL 凭据没脱敏: %q", msg)
	}
	if resp.header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", resp.header.Get("Content-Type"))
	}

	ls := env.postJSON("/api/git/ls-remote", `{"remote":"origin"}`)
	ls.needGitError(t, http.StatusUnauthorized, "auth", "terminal prompts disabled")
	ls.needSecretFree(t, "ghp_LEAKEDTOKEN")

	// 网络类 → 502 / network；非快进 → 409 / conflict；都不是 500。
	net := env.postJSON("/api/git/push", `{"remote":"origin","branch":"dev"}`)
	net.needGitError(t, http.StatusBadGateway, "network", "Could not resolve host")
	nff := env.postJSON("/api/git/push", `{"remote":"origin","branch":"feat"}`)
	nff.needGitError(t, http.StatusConflict, "conflict", "non-fast-forward")
}

// 锁契约 6：认不出的 git 失败保留 500 + category=unknown；
// 本地写接口（commit / checkout / branch）的失败同样按分类表给状态码。
func TestAPI_GitLocalFailuresMapToCategoryStatuses(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "改稿").
		Returns("On branch main\nnothing to commit, working tree clean", "", errors.New("exit status 1")).Once()
	m.Mock(runGit).Expects("checkout", "nope").
		Returns("", "error: pathspec 'nope' did not match any file(s) known to git", errors.New("exit status 1")).Once()
	m.Mock(runGit).Expects("add", "-A").Returns("", "fatal: unable to write index", errors.New("exit status 128")).Once()
	m.Mock(runGitAuth).NotCalled()

	// 干净工作区提交 → 400 / usage（旧实现是 500）；git 把这句写在 stdout，
	// 正文不能是空文案（stderr 空时退回 stdout）。
	clean := env.postJSON("/api/git/commit", `{"message":"改稿","all":true}`)
	clean.needGitError(t, http.StatusBadRequest, "usage", "nothing to commit")

	// 切不存在的分支 → 404 / ref-missing。
	co := env.postJSON("/api/git/checkout", `{"name":"nope"}`)
	co.needGitError(t, http.StatusNotFound, "ref-missing", "did not match any file(s) known to git")

	// 分类表认不出的输出 → 保留 500 + unknown。
	un := env.postJSON("/api/git/commit", `{"message":"认不出","all":true}`)
	un.needGitError(t, http.StatusInternalServerError, "unknown", "unable to write index")
}

// 锁契约：/api/git/ident 设 / 清提交身份 —— 内存态、不落盘、cred-status 里能看到；
// 身份与凭据是两回事（没配凭据也能只设身份，公开仓库照样要身份才能 commit）。
func TestAPI_GitIdentityRoundTripWithoutCredentials(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, false)
	withIdent(t, nil)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()

	// 没设过身份：三个字段都在，值为空
	before := env.get("/api/git/cred-status").needStatus(t, http.StatusOK).needJSON(t)
	if before["identitySet"] != false || before["name"] != "" || before["email"] != "" {
		t.Errorf("初始身份字段不对: %#v", before)
	}

	set := env.postJSON("/api/git/ident", `{"name":"编辑","email":"caizh@example.com"}`).
		needStatus(t, http.StatusOK).needJSON(t)
	if set["identitySet"] != true || set["name"] != "编辑" || set["email"] != "caizh@example.com" {
		t.Errorf("设置身份后的响应 = %#v", set)
	}
	if set["configured"] != false {
		t.Errorf("只设身份不该顺手「已配置凭据」: %#v", set)
	}
	st := env.get("/api/git/cred-status").needStatus(t, http.StatusOK).needJSON(t)
	if st["identitySet"] != true || st["name"] != "编辑" {
		t.Errorf("cred-status 没跟上身份: %#v", st)
	}
	// 前后空白会被 trim（跟用户名同一口径）
	if got := env.postJSON("/api/git/ident", `{"name":"  张三  ","email":"  z@x.com "}`).
		needStatus(t, http.StatusOK).needJSON(t); got["name"] != "张三" || got["email"] != "z@x.com" {
		t.Errorf("身份字段应 trim: %#v", got)
	}
	// email 是唯一必需的：只给 email 也能设，name 由「登录账户名 → email 前缀」补
	if got := env.postJSON("/api/git/ident", `{"name":"","email":"only-prefix@example.com"}`).
		needStatus(t, http.StatusOK).needJSON(t); got["name"] != "only-prefix" || got["nameSource"] != "email-prefix" {
		t.Errorf("没有账户时 name 应回退到 email 前缀: %#v", got)
	}
	// 配了账户之后，同样的空 name 应改用账户名（这是最常见的部署：一个变量都不用多填）
	if c := env.postJSON("/api/git/cred", `{"username":"caizh","password":"tok3n","host":"github.com"}`).
		needStatus(t, http.StatusOK).needJSON(t); c["configured"] != true {
		t.Errorf("预置账户失败: %#v", c)
	}
	if got := env.postJSON("/api/git/ident", `{"name":"","email":"caizh@example.com"}`).
		needStatus(t, http.StatusOK).needJSON(t); got["name"] != "caizh" || got["nameSource"] != "account" {
		t.Errorf("有账户时 name 应回退到账户名: %#v", got)
	}
	// 两个都空 = 清除，回到「用仓库 / 全局配置」的原生行为
	cleared := env.postJSON("/api/git/ident", `{"name":"","email":""}`).
		needStatus(t, http.StatusOK).needJSON(t)
	if cleared["identitySet"] != false || cleared["name"] != "" {
		t.Errorf("清除身份后的响应 = %#v", cleared)
	}
	// 身份全程只写内存：这个环境里没写稿件，根目录该是空的（连 .just-edit 都不该出现）
	if names := env.rootFileNames(); len(names) != 0 {
		t.Errorf("身份接口不该在磁盘上留东西, 实际: %v", names)
	}
}

// 锁契约 6：/api/git/cred 系列的凭据契约 —— 只回显 username/host/source/set_at，
// 绝不回显密码；内存态、不落盘；clear 之后 configured 变 false。
func TestAPI_GitCredFlowNeverLeaksPasswordOrTouchesDisk(t *testing.T) {
	env := newAPIEnv(t)
	withGitRepo(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).NotCalled()
	m.Mock(runGitAuth).NotCalled()
	const secret = "ghp_SUPERSECRET123"

	set := env.postJSON("/api/git/cred", `{"username":"caizh","password":"`+secret+`","host":"github.com"}`).
		needStatus(t, http.StatusOK)
	obj := set.needJSON(t)
	needKeys(t, obj, "configured", "isRepo", "username", "host", "source", "set_at", "name", "email", "identitySet", "nameSource")
	set.needSecretFree(t, secret)
	if obj["configured"] != true || obj["username"] != "caizh" || obj["host"] != "github.com" || obj["source"] != "memory" {
		t.Errorf("设置凭据后的响应 = %#v", obj)
	}
	needRFC3339(t, obj, "set_at")

	status := env.get("/api/git/cred-status").needStatus(t, http.StatusOK)
	statusObj := status.needJSON(t)
	needKeys(t, statusObj, "configured", "isRepo", "username", "host", "source", "set_at", "name", "email", "identitySet", "nameSource")
	status.needSecretFree(t, secret)

	// 环境变量预置的凭据要显示 source=env，clear 的提示也要指向环境变量
	withCredStore(t, &gitCred{Username: "envuser", Password: secret, Host: "github.com", SetAt: time.Now().UTC(), FromEnv: true})
	envObj := env.get("/api/git/cred-status").needStatus(t, http.StatusOK).needJSON(t)
	if envObj["source"] != "env" {
		t.Errorf("环境预置凭据的 source = %#v, want env", envObj["source"])
	}
	cleared := env.postJSON("/api/git/cred-clear", "").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, cleared, "ok", "note")
	if cleared["ok"] != true || !strings.Contains(cleared["note"].(string), helperEnvUser) {
		t.Errorf("clear 响应 = %#v, want note 里提示环境变量 %s", cleared, helperEnvUser)
	}
	after := env.get("/api/git/cred-status").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, after, "configured", "isRepo", "name", "email", "identitySet", "nameSource")
	if after["configured"] != false {
		t.Errorf("clear 之后 configured = %#v, want false", after["configured"])
	}

	// 凭据只该在内存里：稿件根下不能多出任何文件，也不能有文件包含明文令牌
	if names := env.rootFileNames(); len(names) != 0 {
		t.Errorf("凭据流程在稿件根里写了文件: %v", names)
	}
	if hit := env.rootHasFileWithText(secret); hit != "" {
		t.Errorf("明文令牌落盘了: %s", hit)
	}
}

// ---------------- 契约 6：/api/frp/status 的快照形状与脱敏（不起 frpc、不联网） ----------------

// 锁契约 6：没配 frpc 时（照生产启动那样真调一次 startFrpc("")：只写状态，不会有任何子进程），
// /api/frp/status 必须是 {ok:true, frpc:{…}}；三个数组字段是 []；omitempty 字段根本不出现；
// 整个响应里连 "token" / "secretKey" / "password" 这类键名都不该存在。
func TestAPI_FrpStatusOffBaselineSnapshotShape(t *testing.T) {
	env := newAPIEnv(t)
	startFrpc("")

	resp := env.get("/api/frp/status").needStatus(t, http.StatusOK)
	obj := resp.needJSON(t)
	needKeys(t, obj, "ok", "frpc", "unprotected")
	if obj["ok"] != true {
		t.Errorf("ok = %#v, want true", obj["ok"])
	}
	// unprotected：没配隧道 + 没开登录 → false（字段必须恒在，前端不必按存在性分支）。
	if obj["unprotected"] != false {
		t.Errorf("unprotected = %#v, want false（没配 frpc 就谈不上隧道裸奔）", obj["unprotected"])
	}
	if _, hasAdmin := obj["admin"]; hasAdmin {
		t.Errorf("没配 frpc 管理接口时不该出现 admin 字段: %v", apiKeys(obj))
	}
	snap, ok := obj["frpc"].(map[string]any)
	if !ok {
		t.Fatalf("frpc 字段不是对象: %#v", obj["frpc"])
	}
	needKeys(t, snap, "enabled", "phase", "note", "running", "connected", "proxies", "readyProxies", "recentLog", "uptimeSeconds")
	needNoKeys(t, snap, "guard", "configPath", "binPath", "pid", "runID", "lastError", "startedAt", "exitedAt", "exitError")
	if snap["enabled"] != false || snap["phase"] != "off" || snap["running"] != false || snap["connected"] != false {
		t.Errorf("off 快照 = %#v", snap)
	}
	if note, _ := snap["note"].(string); !strings.Contains(note, "未配置") {
		t.Errorf("note = %q, want 说明未配置", note)
	}
	for _, k := range []string{"proxies", "readyProxies", "recentLog"} {
		if l, ok := snap[k].([]any); !ok || len(l) != 0 {
			t.Errorf("%s 必须是空数组（不能是 null）: %#v", k, snap[k])
		}
	}
	if snap["uptimeSeconds"] != float64(0) {
		t.Errorf("uptimeSeconds = %#v, want 0", snap["uptimeSeconds"])
	}
	resp.needSecretFree(t, "token", "secretKey", "password")
}

// 锁契约 6（安全缺口对外可见）：/api/frp/status 顶层的 `unprotected` 就是「配了 frpc 隧道 + 登录没开」，
// 也就是启动日志里那句警告的同一件事。四种组合都钉住，且值必须是布尔（前端要直接判，不做字符串比较）。
// 登录开关用 withLogin 直接改包级配置（与 withAuth 读的是同一份），隧道开关用 frpcSt.Enabled —— 不起任何进程。
func TestAPI_FrpStatusUnprotectedTracksTunnelAndLogin(t *testing.T) {
	cases := []struct {
		name      string
		frpcOn    bool
		loginOn   bool
		wantUnpro bool
	}{
		{"隧道开 + 登录关（裸奔）", true, false, true},
		{"隧道开 + 登录开（有人看守）", true, true, false},
		{"隧道关 + 登录关（本机自用）", false, false, false},
		{"隧道关 + 登录开", false, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newAPIEnv(t)
			withLogin(t, c.loginOn, "editor", "s3cret")
			st := frpcInitialStatus()
			st.Enabled = c.frpcOn
			if c.frpcOn {
				st.Phase, st.Note, st.Running, st.Connected = "connected", "已连上 frps", true, true
			}
			setFrpcFields(st, nil, nil, time.Time{}, nil)

			// apiEnv 自带的 helper 不带凭据：登录开着的那两个用例必须自己带上，
			// 否则先撞在 401 上，测的就不是 unprotected 了（凭据与 authedSend 里那对一致）。
			resp := env.get("/api/frp/status")
			if c.loginOn {
				resp = authedSend(t, env, http.MethodGet, "/api/frp/status", "")
			}
			obj := resp.needStatus(t, http.StatusOK).needJSON(t)
			needKeys(t, obj, "ok", "frpc", "unprotected")
			got, ok := obj["unprotected"].(bool)
			if !ok {
				t.Fatalf("unprotected 必须是布尔, got %#v", obj["unprotected"])
			}
			if got != c.wantUnpro {
				t.Errorf("unprotected = %v, want %v（frpcEnabled=%v authEnabled=%v）", got, c.wantUnpro, c.frpcOn, c.loginOn)
			}
			// 这个字段只说「有没有鉴权」，绝不把用户名或口令带出去。
			resp2 := env.get("/api/frp/status")
			if c.loginOn {
				resp2 = authedSend(t, env, http.MethodGet, "/api/frp/status", "")
			}
			resp2.needSecretFree(t, "s3cret", "editor")
		})
	}
}

// 锁契约 6：frpc 日志走真实解析管线（frpcReadLogs → redactFrp → frpcAbsorbLine）之后，
// 快照既反映连线状态，又绝不把 token / secretKey / URL 内嵌凭据带给客户端 ——
// 镜像到服务日志的那一份同样必须脱敏。全程不调起任何进程。
func TestAPI_FrpStatusRedactsTokenAndSecretKeyEverywhere(t *testing.T) {
	env := newAPIEnv(t)
	mirrored := captureLogs(t)
	setFrpcFields(frpcStatus{
		Enabled: true, Phase: "starting", Note: "已拉起 frpc，等待连接服务器", Guard: "signals-only",
		ConfigPath: `C:\demo\frpc.toml`, BinPath: `C:\demo\frpc.exe`, Running: true, PID: 4242,
		Proxies: []string{}, ReadyProxies: []string{}, RecentLog: []string{},
		StartedAt: time.Now().UTC().Add(-45 * time.Second).Format(time.RFC3339),
	}, nil, nil, time.Now().Add(-45*time.Second), nil)

	const tokenSecret = "PlainTokenValue99"
	const keySecret = "ghp_SECONDSECRET"
	const urlSecret = "ghp_THIRDPASSWORD"
	logLines := strings.Join([]string{
		"\x1b[0;36m2024/05/01 10:00:00 [I] frpc 版本 0.61.2\x1b[0m",
		"2024/05/01 10:00:01 [I] [service.go:384] try to connect to server...",
		"2024/05/01 10:00:02 [E] [service.go:400] login to the server failed: token=" + tokenSecret +
			", secretKey = " + keySecret + ", serverAddr=https://user:" + urlSecret + "@frps.example.com:7000",
		"2024/05/01 10:00:03 [I] [service.go:388] login to server success, get run id [20240501100003], server udp port [0]",
		"2024/05/01 10:00:04 [I] [proxy_manager.go:45] proxy added: [web ssh]",
		"2024/05/01 10:00:05 [I] [proxy.go:88] [web] start proxy success",
	}, "\n")
	frpcReadLogs(strings.NewReader(logLines)) // 真管线，不是桩

	resp := env.get("/api/frp/status").needStatus(t, http.StatusOK)
	snap := resp.needJSON(t)["frpc"].(map[string]any)
	if snap["connected"] != true || snap["phase"] != "connected" {
		t.Errorf("连线状态没跟上日志: connected=%#v phase=%#v", snap["connected"], snap["phase"])
	}
	if snap["runID"] != "20240501100003" {
		t.Errorf("runID = %#v, want 从日志里抽出来的 20240501100003", snap["runID"])
	}
	if strings.Join(toStrList(snap["proxies"].([]any)), "|") != "web|ssh" {
		t.Errorf("proxies = %v", snap["proxies"])
	}
	if strings.Join(toStrList(snap["readyProxies"].([]any)), "|") != "web" {
		t.Errorf("readyProxies = %v", snap["readyProxies"])
	}
	lastErr, _ := snap["lastError"].(string)
	if !strings.Contains(lastErr, "login to the server failed") || !strings.Contains(lastErr, "***") {
		t.Errorf("lastError 没有保留报错又脱敏: %q", lastErr)
	}
	for _, k := range []string{"guard", "configPath", "binPath", "pid", "runID", "lastError", "startedAt"} {
		if _, ok := snap[k]; !ok {
			t.Errorf("带上了 frpc 之后 %q 字段必须出现", k)
		}
	}
	if snap["pid"] != float64(4242) || snap["running"] != true {
		t.Errorf("pid/running = %#v / %#v", snap["pid"], snap["running"])
	}
	if u := snap["uptimeSeconds"].(float64); u < 40 || u > 60 {
		t.Errorf("uptimeSeconds = %v, want 约 45 秒", u)
	}
	if l := snap["recentLog"].([]any); len(l) != 6 {
		t.Errorf("recentLog 条数 = %d, want 6", len(l))
	}
	// 三个敏感串在响应体任何位置都不能出现
	resp.needSecretFree(t, tokenSecret, keySecret, urlSecret)
	// 镜像到服务日志的那一份也必须脱敏（否则 docker logs 里就漏了）
	mirror := mirrored.String()
	for _, s := range []string{tokenSecret, keySecret, urlSecret} {
		if strings.Contains(mirror, s) {
			t.Errorf("服务日志镜像里泄漏了 %q", s)
		}
	}
	if !strings.Contains(mirror, "token=***") {
		t.Errorf("服务日志里没有脱敏标记 token=***: %s", truncate(mirror, 400))
	}
}

// 锁契约 6：配了 frpc 管理接口时快照里多一个 admin 段。
// 批次 3 起 admin 段的键集合「任何探测结果下都一致」（可达 / 不可达 / 非 JSON 同一组键），
// 缺的值补零值，前端不必按存在性分支。
// admin 里 connections 的 lastError 要脱敏，管理接口自己的口令绝不回传。
// 目标只有本机 httptest（回环），不联网、不起 frpc。
func TestAPI_FrpStatusAdminProbeShapeAndBasicAuthSecretHeldBack(t *testing.T) {
	// 全站统一的 admin 键集合（可达形态为准，补齐 error / note 两个空串键）。
	adminKeys := []string{"url", "reachable", "httpStatus", "status", "reconnecting", "connections", "error", "note"}

	env := newAPIEnv(t)
	var sawUser, sawPass string
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawUser, sawPass, _ = r.BasicAuth()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"running","connections":[{"name":"web","type":"http","lastErr":"token=AdminSideSecret7 fail","trafficCount":42}]}`)
	}))
	defer admin.Close()
	setFrpcFields(frpcStatus{Enabled: true, Phase: "connected", Running: true, Connected: true,
		Proxies: []string{"web"}, ReadyProxies: []string{"web"}, RecentLog: []string{}},
		nil, nil, time.Now().Add(-5*time.Second),
		&frpcAdminTarget{url: admin.URL + "/api/status", user: "je-admin", password: "AdminPassphrase"})

	resp := env.get("/api/frp/status").needStatus(t, http.StatusOK)
	obj := resp.needJSON(t)
	needKeys(t, obj, "ok", "frpc", "admin", "unprotected")
	if obj["unprotected"] != true {
		t.Errorf("unprotected = %#v, want true（配了隧道 + 没开登录 = /api/* 裸奔）", obj["unprotected"])
	}
	a, ok := obj["admin"].(map[string]any)
	if !ok {
		t.Fatalf("admin 字段不是对象: %#v", obj["admin"])
	}
	needKeys(t, a, adminKeys...)
	if a["reachable"] != true || a["httpStatus"] != float64(200) || a["status"] != "running" {
		t.Errorf("admin 快照 = %#v", a)
	}
	if a["error"] != "" || a["note"] != "" {
		t.Errorf("可达时 error / note 应为空串: %#v", a)
	}
	if sawUser != "je-admin" || sawPass != "AdminPassphrase" {
		t.Errorf("没把管理接口口令带给 frpc（basic auth = %q/%q）", sawUser, sawPass)
	}
	conns := a["connections"].([]any)
	if len(conns) != 1 {
		t.Fatalf("connections 条数 = %d, want 1", len(conns))
	}
	c := conns[0].(map[string]any)
	needKeys(t, c, "name", "type", "lastError", "trafficCount")
	if c["name"] != "web" || c["trafficCount"] != float64(42) || !strings.Contains(c["lastError"].(string), "token=***") {
		t.Errorf("connections[0] = %#v", c)
	}
	resp.needSecretFree(t, "AdminSideSecret7", "AdminPassphrase")

	// 管理接口连不上时：整体仍是 200（前端要能继续轮询），admin 段 reachable=false + error 非空，
	// 其余键一个不少、值为零值（旧契约这里只有 {url,reachable,error} 三个键，已废除）。
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	setFrpcFields(frpcStatus{Enabled: true, Phase: "connecting", Running: true,
		Proxies: []string{}, ReadyProxies: []string{}, RecentLog: []string{}}, nil, nil, time.Now(), &frpcAdminTarget{url: deadURL + "/api/status"})
	resp2 := env.get("/api/frp/status").needStatus(t, http.StatusOK)
	obj2 := resp2.needJSON(t)
	needKeys(t, obj2, "ok", "frpc", "admin", "unprotected")
	if obj2["unprotected"] != true {
		t.Errorf("unprotected = %#v, want true（管理接口不可达不改变「隧道配了 + 登录没开」这件事）", obj2["unprotected"])
	}
	a2 := obj2["admin"].(map[string]any)
	needKeys(t, a2, adminKeys...)
	if a2["reachable"] != false {
		t.Errorf("不可达的 admin 段 = %#v", a2)
	}
	if msg, _ := a2["error"].(string); msg == "" {
		t.Errorf("不可达时 admin.error 不该为空")
	}
	if a2["httpStatus"] != float64(0) || a2["status"] != "" || a2["reconnecting"] != false {
		t.Errorf("不可达时其余键应补零值: %#v", a2)
	}
	if l, ok := a2["connections"].([]any); !ok || len(l) != 0 {
		t.Errorf("不可达时 connections 必须是空数组（不能缺键、不能 null）: %#v", a2["connections"])
	}
	if a2["note"] != "" {
		t.Errorf("不可达时 note 应为空串: %#v", a2["note"])
	}
	if a2["url"] != deadURL+"/api/status" {
		t.Errorf("url 应回填探测目标: %#v", a2["url"])
	}
}

// ---------------- 契约 5：跨接口场景（真磁盘、真请求，全程不 mock） ----------------

// 锁契约 5：写稿 → 两类标注 → 列表与落盘一致 → update → delete → 再读 → 两种导出，
// 每一步都读磁盘核对。这条用例同时锁住「接口之间互相咬合」的契约：
// 文件名转义（/ → __）、id 贯通、导出目录成分被剥掉、导出不改动稿件本体。
func TestAPI_Scenario_WriteThenAnnotateUpdateDeleteThenExport(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "chapters/ch1.md"
	const manuscript = "# 第三章\n\n他推开那扇木门，屋里很安静。\n\n烛火晃了一下，他才回头看了一眼。\n"

	// 1) 写稿
	fileURL := "/api/file?" + apiQ(map[string]string{"path": rel})
	saved := env.postRaw(fileURL, strings.NewReader(manuscript), "text/plain; charset=utf-8").
		needStatus(t, http.StatusOK).needJSON(t)
	if saved["saved_bytes"] != float64(len(manuscript)) {
		t.Errorf("saved_bytes = %#v, want %d", saved["saved_bytes"], len(manuscript))
	}
	if env.readRoot(rel) != manuscript {
		t.Errorf("POST /api/file 的正文没落盘")
	}
	// 跨接口：刚写的稿件必须马上能在 /api/files 里看到，并能原样读回
	files := env.get("/api/files").needStatus(t, http.StatusOK).needJSON(t)["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("/api/files 列出 %d 篇, want 1", len(files))
	}
	entry := files[0].(map[string]any)
	if entry["path"] != rel || entry["name"] != "ch1.md" || entry["size"] != float64(len(manuscript)) {
		t.Errorf("列表项 = %#v", entry)
	}
	if back := env.get(fileURL).needStatus(t, http.StatusOK); back.text() != manuscript {
		t.Errorf("读回的正文与写入不一致")
	}

	// 2) 两类标注：highlight（带 range，偏移按 rune 计算）+ comment
	annURL := "/api/annotations/add?" + apiQ(map[string]string{"path": rel})
	runeOffset := func(needle string) int {
		i := strings.Index(manuscript, needle)
		if i < 0 {
			t.Fatalf("示例正文里没有 %q", needle)
		}
		return utf8.RuneCountInString(manuscript[:i])
	}
	const quoted = "推开那扇木门"
	start := runeOffset(quoted)
	end := start + utf8.RuneCountInString(quoted)
	highlight := env.postJSON(annURL, fmt.Sprintf(
		`{"type":"highlight","author":"张三","note":"动作描写和上一段重复","range":{"start":%d,"end":%d,"text":%q}}`, start, end, quoted)).
		needStatus(t, http.StatusOK).needJSON(t)
	highlightID, _ := highlight["id"].(string)
	comment := env.postJSON(annURL, `{"id":"ann_comment","type":"comment","author":"李四","note":"这段可以删","range":{"start":2,"end":5,"text":"第三章"}}`).
		needStatus(t, http.StatusOK).needJSON(t)
	if highlightID == "" || comment["id"] != "ann_comment" {
		t.Fatalf("两条标注的 id 不对: %q / %#v", highlightID, comment["id"])
	}

	// 3) 列表与 .just-edit/<name>.annotations.json 落盘一致（响应带 savedAt 水位）
	listURL := "/api/annotations?" + apiQ(map[string]string{"path": rel})
	first := env.get(listURL).needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, first, "file", "annotations", "savedAt")
	needRFC3339Nano(t, first, "savedAt") // 水位必须是纳秒级（批次 2）
	items := first["annotations"].([]any)
	if len(items) != 2 {
		t.Fatalf("两条标注之后列表长度 = %d", len(items))
	}
	var onDisk map[string]any
	if err := json.Unmarshal([]byte(env.mustReadAnnotationsDisk(rel)), &onDisk); err != nil {
		t.Fatalf("落盘标注文件解析失败: %v", err)
	}
	sameJSONText(t, onDisk["annotations"], items, "落盘 annotations vs GET /api/annotations")
	if got := env.rootFileNames(); strings.Join(got, "|") != ".just-edit/"+annotationNameContract(rel)+"|chapters/ch1.md" {
		t.Errorf("稿件根下的文件 = %v, want 只有稿件本体 + 契约编码后的标注文件", got)
	}

	// 4) update（改 note + 置 resolved）：响应回传改后的整条 + savedAt
	upd := env.postJSON("/api/annotations/update?"+apiQ(map[string]string{"path": rel, "id": highlightID}),
		`{"note":"已确认重复，正在改写","status":"resolved"}`).needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, upd, "ok", "annotation", "savedAt")
	if echoed, _ := upd["annotation"].(map[string]any); echoed == nil ||
		echoed["id"] != highlightID || echoed["note"] != "已确认重复，正在改写" || echoed["status"] != "resolved" {
		t.Errorf("update 应回传改后的整条标注: %#v", upd)
	}
	// 5) delete（删掉 comment 那条）：只删第一条，响应带 removed
	del := env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "ann_comment"}), "").
		needStatus(t, http.StatusOK).needJSON(t)
	if del["removed"] != float64(1) || del["count"] != float64(1) {
		t.Errorf("delete 返回 = %#v, want removed:1 count:1", del)
	}
	// 6) 再读：只剩 highlight，字段是改过的，range 没被动
	second := env.get(listURL).needStatus(t, http.StatusOK).needJSON(t)["annotations"].([]any)
	if len(second) != 1 {
		t.Fatalf("update+delete 之后列表长度 = %d, want 1", len(second))
	}
	one := second[0].(map[string]any)
	if one["id"] != highlightID || one["status"] != "resolved" || one["note"] != "已确认重复，正在改写" {
		t.Errorf("update 没生效: %#v", one)
	}
	if one["author"] != "张三" || one["type"] != "highlight" || one["range"].(map[string]any)["text"] != quoted {
		t.Errorf("update/delete 改动了不该动的字段: %#v", one)
	}
	var onDisk2 map[string]any
	if err := json.Unmarshal([]byte(env.mustReadAnnotationsDisk(rel)), &onDisk2); err != nil {
		t.Fatalf("落盘标注文件解析失败: %v", err)
	}
	sameJSONText(t, onDisk2["annotations"], second, "update/delete 之后落盘 vs GET")

	// 7) GET /api/export/json：下载名只取 basename，内容与列表一致
	exportJSON := env.get("/api/export/json?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK)
	if cd := exportJSON.header.Get("Content-Disposition"); cd != wantDisposition("ch1.annotations.json") {
		t.Errorf("Content-Disposition = %q, want 剥掉目录成分后的 ch1.annotations.json", cd)
	}
	exportedJSON := exportJSON.needJSON(t)
	needKeys(t, exportedJSON, "file", "annotations")
	if exportedJSON["file"] != rel {
		t.Errorf("导出的 file 字段 = %#v, want %q", exportedJSON["file"], rel)
	}
	sameJSONText(t, exportedJSON["annotations"], second, "export/json vs GET 列表")

	// 8) GET /api/export/md：导出头注释 + 原稿全文 + 批注索引，且被删的那条不再出现
	exportMD := env.get("/api/export/md?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK)
	if cd := exportMD.header.Get("Content-Disposition"); cd != wantDisposition("ch1.reviewed.md") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	md := exportMD.text()
	if !strings.HasPrefix(md, "<!-- just-edit export | file: chapters/ch1.md | time: ") {
		t.Errorf("导出头注释不对: %q", truncate(md, 90))
	}
	if !strings.Contains(md, "\n\n"+manuscript) {
		t.Errorf("导出正文没有原样包含稿件全文")
	}
	for _, want := range []string{
		"## Review Annotations (1)",
		"### [1] highlight - 张三 (resolved)",
		"> quoted: " + quoted,
		"note: 已确认重复，正在改写",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("导出 md 缺少 %q:\n%s", want, truncate(md, 700))
		}
	}
	if strings.Contains(md, "李四") || strings.Contains(md, "这段可以删") {
		t.Errorf("被删掉的批注仍然出现在导出里")
	}

	// 9) 收尾核对磁盘：导出既没改稿件、也没多出文件
	if env.readRoot(rel) != manuscript {
		t.Errorf("导出操作改动了稿件正文")
	}
	if got := env.rootFileNames(); strings.Join(got, "|") != ".just-edit/"+annotationNameContract(rel)+"|chapters/ch1.md" {
		t.Errorf("导出之后稿件根下的文件 = %v, want 仍然只有两个", got)
	}
}

// 锁契约 4：/api/upload 的 32 MiB 是真硬上限（「全修」批次 2 起用 http.MaxBytesReader 包住请求体）。
// 旧契约「32 MiB 只是 ParseMultipartForm 的内存阈值，33 MiB 照样收下、溢出部分落系统临时文件」已废除：
// 越界一律 413 "upload too large (limit 32 MiB)"，并且稿件根里不落任何文件；
// 上限之内的大稿件（这里 1 MiB）仍然照常保存、字节级一致。
// 构造刻意「刚好越界一点点」（32 MiB + 1 字节正文），免得把 CI 拖慢。
func TestAPI_Upload_AboveHardLimitRejectedWith413(t *testing.T) {
	env := newAPIEnv(t)

	over := make([]byte, (32<<20)+1)
	pattern := []byte("# 大段正文\n\n这段中文用来把体积撑过上传硬上限。\n")
	for off := 0; off < len(over); off += copy(over[off:], pattern) {
	}
	msg := env.upload("/api/upload", nil, "huge.md", over).
		needError(t, http.StatusRequestEntityTooLarge, "upload too large")
	if msg != "upload too large (limit 32 MiB)" {
		t.Errorf("413 文案 = %q, want 恰好 upload too large (limit 32 MiB)", msg)
	}
	if names := env.rootFileNames(); len(names) != 0 {
		t.Errorf("超限上传不该在磁盘上留下任何东西, 实际: %v", names)
	}

	// dir 指到 .just-edit 也一样先被保留目录守卫拦掉（超限与保留目录两条守卫互不遮蔽）。
	env.upload("/api/upload", map[string]string{"dir": ".just-edit"}, "sneak.md", []byte("x")).
		needError(t, http.StatusBadRequest, "reserved path")

	// 上限之内的正常大文件仍然能存：1 MiB 字节级一致。
	mib := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	up := env.upload("/api/upload", nil, "one-mib.md", mib).needStatus(t, http.StatusOK).needJSON(t)
	if up["size"] != float64(len(mib)) {
		t.Errorf("1 MiB 上传的 size = %#v, want %d", up["size"], len(mib))
	}
	data, err := os.ReadFile(env.abs("one-mib.md"))
	if err != nil {
		t.Fatalf("读回落盘文件失败: %v", err)
	}
	if sha256.Sum256(data) != sha256.Sum256(mib) {
		t.Errorf("1 MiB 上传落盘内容不一致: 落盘 %d 字节", len(data))
	}
	// 同样的正文走 /api/file 也必须存得下（64 MiB 上限之内）。
	saved := env.postRaw("/api/file?"+apiQ(map[string]string{"path": "one-mib-save.md"}), bytes.NewReader(mib), "text/plain").
		needStatus(t, http.StatusOK).needJSON(t)
	if saved["saved_bytes"] != float64(len(mib)) {
		t.Errorf("1 MiB 保存的 saved_bytes = %#v, want %d", saved["saved_bytes"], len(mib))
	}
	if sha256.Sum256([]byte(env.readRoot("one-mib-save.md"))) != sha256.Sum256(mib) {
		t.Errorf("1 MiB 保存落盘内容不一致")
	}
}

// 锁契约 4：/api/file 的 64 MiB 也是真硬上限（旧行为是 io.LimitReader 把超量正文**静默截断**
// 然后回 ok:true —— 等于把半截正文当「保存成功」盖到稿件上）。
// 新契约：读到 64 MiB 之后还能读到字节 → 413 "body too large (limit 64 MiB)" 且不写盘；
// 正好 64 MiB 仍然允许（判定用的是「还能不能多读到一个字节」，不是长度减一）。
func TestAPI_File_BodyAboveHardLimitRejectedWith413(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "big.md"
	url := "/api/file?" + apiQ(map[string]string{"path": rel})
	const original = "原来的正文，不能被半截写入盖掉"
	env.writeManuscript(rel, original)
	before := sha256.Sum256([]byte(original))

	over := make([]byte, (64<<20)+1) // 刚好越界一点点：64 MiB + 1 字节
	msg := env.postRaw(url, bytes.NewReader(over), "text/plain").
		needError(t, http.StatusRequestEntityTooLarge, "body too large")
	if msg != "body too large (limit 64 MiB)" {
		t.Errorf("413 文案 = %q, want 恰好 body too large (limit 64 MiB)", msg)
	}
	if got := sha256.Sum256([]byte(env.readRoot(rel))); got != before {
		t.Errorf("超限保存改动了磁盘上的稿件: %x, want %x", got, before)
	}
	for _, name := range env.rootFileNames() {
		if strings.HasSuffix(name, ".tmp") {
			t.Errorf("超限保存不该留下临时文件: %s", name)
		}
	}

	// 正好 64 MiB（不越界）仍然允许：这条钉住「上限是 64 MiB 整」而不是 64 MiB - 1。
	exact := bytes.Repeat([]byte("x"), 64<<20)
	okObj := env.postRaw(url, bytes.NewReader(exact), "text/plain").needStatus(t, http.StatusOK).needJSON(t)
	if okObj["saved_bytes"] != float64(len(exact)) {
		t.Errorf("正好 64 MiB 的 saved_bytes = %#v, want %d", okObj["saved_bytes"], len(exact))
	}
	if env.readRoot(rel) != string(exact) {
		t.Errorf("正好 64 MiB 的正文没有完整落盘")
	}
	// 新稿件（磁盘上本来没有）超限时也不该被创建出来。
	fresh := "/api/file?" + apiQ(map[string]string{"path": "never-created.md"})
	env.postRaw(fresh, bytes.NewReader(make([]byte, (64<<20)+1)), "text/plain").
		needError(t, http.StatusRequestEntityTooLarge, "body too large")
	if _, err := os.Stat(env.abs("never-created.md")); !os.IsNotExist(err) {
		t.Errorf("超限保存竟然创建了新稿件: %v", err)
	}
}

// 锁契约 4（「全修」批次 2 新增）：.just-edit 是标注存储的保留目录，
// 文件接口（/api/file 读写、/api/upload 落点）一律碰不到它 ——
// 否则就能绕过标注接口的校验与并发语义，直接改写 *.annotations.json。
// 各种写法（直接 / 大小写 / ./ 与 ../ 绕路 / 重复分隔符 / URL 编码）都必须 400 "reserved path"，
// 并且磁盘上不多出任何东西；长得像但不是保留目录的路径（.just-editX、sub/.just-edit）不误伤。
// 标注接口自己仍然能写这个目录（列表行为也保持现状：不外泄 .just-edit）。
func TestAPI_Boundary_ReservedDirIsUntouchableThroughFileAPI(t *testing.T) {
	env := newAPIEnv(t)
	env.writeManuscript("m.md", "正文一段。\n")

	const annRel = ".just-edit/m.md.annotations.json"
	variants := []string{
		annRel,
		".just-edit",
		".JUST-EDIT/m.md.annotations.json",
		".Just-Edit/m.md.annotations.json",
		"./.just-edit/m.md.annotations.json",
		"sub/../.just-edit/m.md.annotations.json",
		"./x/../.just-edit/y.md",
		".just-edit/sub/deep/x.md",
		".//.just-edit//x.md",
		".just-edit/",
		`\.just-edit\x.md`, // 反斜杠写法（resolve 会统一成 /）
		"/.just-edit/x.md", // 前导斜杠（resolve 会削掉）
	}
	for _, v := range variants {
		target := "/api/file?" + apiQ(map[string]string{"path": v})
		msg := env.get(target).needError(t, http.StatusBadRequest, "reserved path")
		if msg != "reserved path" {
			t.Errorf("GET path=%q: 文案 = %q, want 恰好 reserved path", v, msg)
		}
		env.postRaw(target, strings.NewReader("坏写入"), "text/plain").
			needError(t, http.StatusBadRequest, "reserved path")
	}
	// 上传落点同样守住：dir 各种写法指向保留目录都 400。
	for _, dir := range []string{".just-edit", ".JUST-EDIT", "./.just-edit", "sub/../.just-edit", ".just-edit/deep"} {
		env.upload("/api/upload", map[string]string{"dir": dir}, "sneak.md", []byte("x")).
			needError(t, http.StatusBadRequest, "reserved path")
	}
	// 拒绝之后磁盘上还是只有那一个稿件（没多出直写的标注文件、也没多出 sneak.md）。
	if names := env.rootFileNames(); strings.Join(names, "|") != "m.md" {
		t.Errorf("保留目录守卫失效，磁盘上多出了东西: %v", names)
	}

	// 不误伤：同名单但不在保留目录里的路径照常走原语义（不存在 → 404）。
	for _, v := range []string{".just-editX/x.md", "just-edit/x.md", "sub/.just-edit/x.md", "m.just-edit.md"} {
		env.get("/api/file?"+apiQ(map[string]string{"path": v})).needStatus(t, http.StatusNotFound)
	}
	env.upload("/api/upload", map[string]string{"dir": "just-edit"}, "ok.md", []byte("x")).
		needStatus(t, http.StatusOK)
	env.upload("/api/upload", map[string]string{"dir": "sub/.just-edit"}, "ok.md", []byte("x")).
		needStatus(t, http.StatusOK)

	// 标注接口自己仍然能写保留目录：add 成功 → 落盘 + GET 读回 + 列表仍不外泄 .just-edit。
	env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": "m.md"}),
		`{"id":"ann_ok","type":"comment","note":"正常写入","range":{"start":0,"end":1}}`).
		needStatus(t, http.StatusOK)
	annObj := env.get("/api/annotations?"+apiQ(map[string]string{"path": "m.md"})).
		needStatus(t, http.StatusOK).needJSON(t)
	if l := annObj["annotations"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != "ann_ok" {
		t.Errorf("标注接口写进去的那条读不回来: %v", l)
	}
	needRFC3339Nano(t, annObj, "savedAt") // 走标注接口写的水位同样是纳秒级
	if _, err := os.Stat(env.abs(".just-edit/" + annotationNameContract("m.md"))); err != nil {
		t.Errorf("标注接口写不进保留目录: %v", err)
	}
	list := env.get("/api/files").needStatus(t, http.StatusOK).needJSON(t)["files"].([]any)
	for _, item := range list {
		p := item.(map[string]any)["path"].(string)
		if first := strings.SplitN(p, "/", 2)[0]; strings.EqualFold(first, ".just-edit") {
			t.Errorf("/api/files 泄漏了保留目录里的东西: %v", item)
		}
	}
	// 标注存储现在只能由标注接口改写：/api/file 连「读」都不给（GET 也 400）。
	env.get("/api/file?"+apiQ(map[string]string{"path": annRel})).
		needError(t, http.StatusBadRequest, "reserved path")
	if _, err := os.Stat(env.abs(".just-edit/" + annotationNameContract("m.md"))); err != nil {
		t.Errorf("标注文件本该还在: %v", err)
	}
}

// 锁契约 6（批次 3 收掉的缺口）：frpcSt 的包级初值本身就是 off / "未启用"，三个数组非 nil。
// 所以「绕过 main()（不跑 startFrpc）直接挂路由表」时，/api/frp/status 也绝不会给出
// 枚举外的 phase:""（旧契约钉的就是那个空串，已按新契约改写）。
func TestAPI_FrpStatusPhaseIsOffWithoutStartFrpc(t *testing.T) {
	env := newAPIEnv(t) // 刻意不调 startFrpc：等价于「绕过 main() 直接挂路由表」
	obj := env.get("/api/frp/status").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, obj, "ok", "frpc", "unprotected")
	if obj["unprotected"] != false {
		t.Errorf("unprotected = %#v, want false（没跑过 startFrpc → 基线 Enabled=false）", obj["unprotected"])
	}
	snap, ok := obj["frpc"].(map[string]any)
	if !ok {
		t.Fatalf("frpc 字段不是对象: %#v", obj["frpc"])
	}
	if snap["phase"] != "off" {
		t.Errorf("没跑过 startFrpc 时 phase = %#v, want off（批次 3 起包级初值就是 off）", snap["phase"])
	}
	if note, _ := snap["note"].(string); note != "未启用" {
		t.Errorf("note = %q, want 未启用", note)
	}
	if snap["enabled"] != false {
		t.Errorf("enabled = %#v, want false", snap["enabled"])
	}
	for _, k := range []string{"proxies", "readyProxies", "recentLog"} {
		if l, ok := snap[k].([]any); !ok || len(l) != 0 {
			t.Errorf("%s 必须是空数组（不能缺键或 null）: %#v", k, snap[k])
		}
	}
	if !strings.Contains(env.get("/api/frp/status").text(), `"phase":"off"`) {
		t.Errorf("响应体里没有 phase:\"off\": %s", truncate(env.get("/api/frp/status").text(), 300))
	}
	needNoKeys(t, snap, "guard", "configPath", "binPath", "pid", "runID", "lastError", "startedAt", "exitedAt", "exitError")
}

// 锁契约 4：add 对显式 id 查重 → 409 "duplicate id"（旧契约不查重，按新语义改写）；
// 「批次 1b」起整表覆盖（POST /api/annotations）对同一批也查重 → 400 且文案带条目下标，
// 旧契约「覆盖不查重、两条同 id 能从接口写进来」已废除。
// 两条同 id 只能由外部（直接改 .just-edit 下的标注存储）造出来，
// 此时 update 只改第一条、delete 只删第一条，三个接口对同 id 的作用范围口径一致（都只看第一条）。
func TestAPI_Boundary_DuplicateAnnotationIDsRejectedOnAdd(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "dup.md"
	env.writeManuscript(rel, "正文一段。\n")
	addURL := "/api/annotations/add?" + apiQ(map[string]string{"path": rel})
	getURL := "/api/annotations?" + apiQ(map[string]string{"path": rel})

	env.postJSON(addURL, `{"id":"ann_dup","type":"comment","note":"第一条","range":{"start":0,"end":1}}`).needStatus(t, http.StatusOK)
	dup := env.postJSON(addURL, `{"id":"ann_dup","type":"comment","note":"第二条同 id","range":{"start":0,"end":1}}`)
	msg := dup.needError(t, http.StatusConflict, "duplicate id")
	if msg != "duplicate id" {
		t.Errorf("409 文案 = %q, want 恰好 duplicate id", msg)
	}
	list := env.get(getURL).needStatus(t, http.StatusOK).needJSON(t)["annotations"].([]any)
	if len(list) != 1 {
		t.Fatalf("重复 id 的 add 之后列表长度 = %d, want 1（409 不该落盘）", len(list))
	}

	// 整表覆盖现在也查重：同一批里同 id 两条 → 400 带条目下标，落盘一字未改（旧契约「覆盖不查重」已废除）。
	beforeOv := env.mustReadAnnotationsDisk(rel)
	ovMsg := env.postJSON("/api/annotations?"+apiQ(map[string]string{"path": rel}),
		`{"annotations":[{"id":"ann_dup","type":"comment","note":"第一条","range":{"start":0,"end":1}},`+
			`{"id":"ann_dup","type":"highlight","note":"第二条同 id","range":{"start":0,"end":2}}]}`).
		needError(t, http.StatusBadRequest, "duplicate id")
	if ovMsg != "annotations[1]: duplicate id: ann_dup" {
		t.Errorf("整表覆盖重复 id 的 400 文案 = %q, want annotations[1]: duplicate id: ann_dup", ovMsg)
	}
	if env.mustReadAnnotationsDisk(rel) != beforeOv {
		t.Errorf("整表覆盖被查重拒掉之后不该改动落盘文件")
	}
	if l := env.get(getURL).needJSON(t)["annotations"].([]any); len(l) != 1 {
		t.Errorf("被拒的覆盖之后列表长度 = %d, want 1（仍是那条 add 进来的）", len(l))
	}

	// 两条同 id 只能由「外部」直接改标注存储造出来：「全修」批次 2 起 /api/file 碰不到保留目录
	// （下面先钉住这一点），所以测试直接落盘，等价于用户自己用编辑器改了那个 JSON 文件。
	env.postRaw("/api/file?"+apiQ(map[string]string{"path": ".just-edit/dup.md.annotations.json"}),
		strings.NewReader(`{"file":"dup.md","annotations":[{"id":"x"}]}`), "application/json").
		needError(t, http.StatusBadRequest, "reserved path")
	env.writeAnnotationsDisk(rel, `{"file":"dup.md","annotations":[`+
		`{"id":"ann_dup","type":"comment","note":"第一条","range":{"start":0,"end":1},"status":"open"},`+
		`{"id":"ann_dup","type":"comment","note":"第二条同 id","range":{"start":0,"end":1},"status":"open"}]}`)
	if l := env.get(getURL).needJSON(t)["annotations"].([]any); len(l) != 2 {
		t.Fatalf("外部写入后列表长度 = %d, want 2", len(l))
	}

	// update 只改第一条。
	upURL := "/api/annotations/update?" + apiQ(map[string]string{"path": rel, "id": "ann_dup"})
	env.postJSON(upURL, `{"note":"只改了第一条"}`).needStatus(t, http.StatusOK)
	after := env.get(getURL).needJSON(t)["annotations"].([]any)
	if after[0].(map[string]any)["note"] != "只改了第一条" || after[1].(map[string]any)["note"] != "第二条同 id" {
		t.Errorf("update 对重复 id 的作用范围 = %v, want 只有第一条被改", after)
	}

	// delete 只删第一条：removed:1、剩 1 条（还是那个 id），再删一次删掉第二条。
	del := env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "ann_dup"}), "").
		needStatus(t, http.StatusOK).needJSON(t)
	if del["removed"] != float64(1) || del["count"] != float64(1) {
		t.Errorf("delete 对重复 id = %#v, want removed:1 count:1（只删第一条）", del)
	}
	rest := env.get(getURL).needJSON(t)["annotations"].([]any)
	if len(rest) != 1 || rest[0].(map[string]any)["id"] != "ann_dup" || rest[0].(map[string]any)["note"] != "第二条同 id" {
		t.Errorf("delete 后剩余 = %v, want 只剩第二条同 id", rest)
	}
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "ann_dup"}), "").
		needStatus(t, http.StatusOK).needJSON(t)
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "ann_dup"}), "").
		needError(t, http.StatusNotFound, "annotation not found")
}

// 锁契约 4：标注文件被外部写坏之后 —— 所有标注接口（GET / export/json / export/md / add /
// update / delete / 整表覆盖）统一 500 "annotations file unreadable: …"，且**任何写接口都不再覆写**
// 坏文件（旧实现 `list, _ :=` 把「读不动」当「没有」，下一次写入静默替换整文件 —— 数据丢失
// 路径已废除）；「全修」批次 3 把最后一个例外也收掉了：export/md 不再按「没有标注」降级导出 200，
// 而是同口径 500，且一个字节导出内容都不写。
// 「全修」批次 2 起，「写坏」这件事没法再用 /api/file 造（保留目录守卫生效，读写都 400 "reserved path"），
// 本用例改成直接落盘，并额外钉住「文件接口碰不到标注存储」这一层新防护。
func TestAPI_Boundary_BrokenAnnotationStoreOnDiskLeadsTo500(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "x.md"
	const annRel = ".just-edit/x.md.annotations.json" // 与 rel 对应的标注文件（/ → __ 转义后同名）

	// 0) 文件接口连读写都进不去标注存储（新契约）
	env.postRaw("/api/file?"+apiQ(map[string]string{"path": annRel}), strings.NewReader("这不是 JSON"), "text/plain").
		needError(t, http.StatusBadRequest, "reserved path")
	env.get("/api/file?"+apiQ(map[string]string{"path": annRel})).
		needError(t, http.StatusBadRequest, "reserved path")
	if _, err := os.Stat(env.abs(annRel)); !os.IsNotExist(err) {
		t.Errorf("被拒的 /api/file 写入竟然落到了保留目录里: %v", err)
	}

	// 1) 外部（这里是磁盘，等价于用户自己编辑那个 JSON）把标注存储写坏
	env.writeAnnotationsDisk(rel, "这不是 JSON")
	if got, ok := env.readAnnotationsDisk(rel); !ok || got != "这不是 JSON" {
		t.Errorf("预置坏标注文件失败: %q (ok=%v)，应该在 %s", got, ok, env.annotationsDiskPath(rel))
	}

	// 2) 标注接口读到坏数据 → 500，文案统一带 annotations file unreadable 前缀
	broken := env.get("/api/annotations?" + apiQ(map[string]string{"path": rel}))
	broken.needStatus(t, http.StatusInternalServerError)
	broken.needJSON(t)
	if !strings.Contains(broken.text(), "invalid character") || !strings.Contains(broken.text(), "annotations file unreadable") {
		t.Errorf("500 的文案 = %q", truncate(broken.text(), 200))
	}
	exportBroken := env.get("/api/export/json?" + apiQ(map[string]string{"path": rel}))
	exportBroken.needStatus(t, http.StatusInternalServerError)
	if !strings.Contains(exportBroken.text(), "annotations file unreadable") {
		t.Errorf("export/json 500 的文案 = %q", truncate(exportBroken.text(), 200))
	}

	// 3) 同一个坏数据，export/md 现在也给 500 + 同一前缀（批次 3 之前它降级导出 200，已废除），
	//    并且不写任何导出内容：正文只有那个 JSON 错误，下载头一个都没设。
	env.writeManuscript(rel, "正文一段。\n")
	mdBroken := env.get("/api/export/md?" + apiQ(map[string]string{"path": rel}))
	mdBroken.needStatus(t, http.StatusInternalServerError)
	if !strings.Contains(mdBroken.text(), "annotations file unreadable") {
		t.Errorf("export/md 500 的文案 = %q", truncate(mdBroken.text(), 200))
	}
	if strings.Contains(mdBroken.text(), "just-edit export") || strings.Contains(mdBroken.text(), "Review Annotations") {
		t.Errorf("export/md 读不动时不该写导出内容: %q", truncate(mdBroken.text(), 300))
	}
	if ct := mdBroken.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("export/md 500 的 Content-Type = %q, want application/json（下载头不该先设）", ct)
	}
	if cd := mdBroken.header.Get("Content-Disposition"); cd != "" {
		t.Errorf("export/md 500 不该带 Content-Disposition: %q", cd)
	}
	// 三个读接口的 500 文案前缀完全一致（同一句 annotations file unreadable: …）。
	for _, r := range []*apiResp{broken, exportBroken, mdBroken} {
		if !strings.Contains(r.text(), errAnnUnreadable) {
			t.Errorf("%s %s: 500 文案缺统一前缀 %q: %s", r.method, r.target, errAnnUnreadable, truncate(r.text(), 200))
		}
	}
	// 方法守卫排在最前：坏标注文件不影响 405 的结论。
	env.postJSON("/api/export/md?"+apiQ(map[string]string{"path": rel}), `{}`).
		needError(t, http.StatusMethodNotAllowed, "GET only")

	// 4) 外部把标注存储「修好」，接口立刻按新内容返回（export/md 也恢复 200 正常导出）。
	repaired := `{"file":"x.md","annotations":[{"id":"from_file","type":"comment","author":"外部","note":"手写的","range":{"start":0,"end":1,"text":"正"},"status":"open","created_at":"2024-01-01T00:00:00Z","updated_at":"2024-01-01T00:00:00Z"}]}`
	env.writeAnnotationsDisk(rel, repaired)
	list := env.get("/api/annotations?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK).needJSON(t)["annotations"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != "from_file" {
		t.Errorf("外部写入的标注没被标注接口读到: %v", list)
	}
	repairedMD := env.get("/api/export/md?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusOK)
	if !strings.Contains(repairedMD.text(), "## Review Annotations (1)") || !strings.Contains(repairedMD.text(), "正文一段。") {
		t.Errorf("修好之后 export/md 的导出内容不对: %q", truncate(repairedMD.text(), 300))
	}
	if cd := repairedMD.header.Get("Content-Disposition"); cd != wantDisposition("x.reviewed.md") {
		t.Errorf("修好之后 export/md 的下载名 = %q", cd)
	}

	// 5) 再写坏一次：add / update / delete / 整表覆盖一律 500 "annotations file unreadable"，
	// 坏文件原样保留 —— 不再出现「读不动被当成没有、下一次写入静默替换」的数据丢失路径。
	env.writeAnnotationsDisk(rel, `{"file":"x.md","annotations":[{"id":"手写的合法内容",},]}`)
	env.get("/api/annotations?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusInternalServerError)
	diskBefore := env.mustReadAnnotationsDisk(rel)
	env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": rel}),
		`{"id":"ann_new","type":"comment","note":"新加的一条","range":{"start":0,"end":1}}`).
		needError(t, http.StatusInternalServerError, "annotations file unreadable")
	env.postJSON("/api/annotations/update?"+apiQ(map[string]string{"path": rel, "id": "from_file"}), `{"note":"改"}`).
		needError(t, http.StatusInternalServerError, "annotations file unreadable")
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": rel, "id": "from_file"}), "").
		needError(t, http.StatusInternalServerError, "annotations file unreadable")
	env.postJSON("/api/annotations?"+apiQ(map[string]string{"path": rel}), `{"annotations":[{"id":"新覆写"}]}`).
		needError(t, http.StatusInternalServerError, "annotations file unreadable")
	if env.mustReadAnnotationsDisk(rel) != diskBefore {
		t.Errorf("标注文件读不动时任何写接口都不该覆写它（数据丢失路径必须保持关闭）")
	}
	// GET 仍然 500：坏文件在用户（或外部编辑器）修好之前不会恢复。
	env.get("/api/annotations?"+apiQ(map[string]string{"path": rel})).needStatus(t, http.StatusInternalServerError)
}

// ---------------- 导出下载名：中文、分号、空格 ----------------

var (
	dispositionExtRe   = regexp.MustCompile(`filename\*=UTF-8''([^;]+)`)
	dispositionASCIIRe = regexp.MustCompile(`filename="([^"]*)"`)
)

// 测：稿件名里有中文 / 分号 / 空格时，下载名既不截断也不乱码。
// 断的是「客户端能否还原出真名」这个结果，而不是服务端字符串长什么样：
// 从 filename*=UTF-8”… 取出并百分号解码，必须逐字符等于真名；
// 整个头里不许出现裸的非 ASCII 字节（HTTP 头没有编码协商，裸 UTF-8 会被浏览器按 latin1 解成乱码）；
// ASCII 兜底名里不许残留分号 / 引号 / 反斜杠（否则老浏览器照样在分号处截一刀）。
func TestAPI_Export_DispositionKeepsUnicodeAndSemicolonNames(t *testing.T) {
	env := newAPIEnv(t)
	cases := []struct {
		path string
		want string
		why  string
	}{
		{"we;ird.md", "we;ird.annotations.json", "名字里带分号"},
		{"第一章.md", "第一章.annotations.json", "中文名字"},
		{"带 空格 和;号.md", "带 空格 和;号.annotations.json", "空格加分号混着"},
	}
	for _, c := range cases {
		env.writeManuscript(c.path, "# 标题\n\n正文一段。\n")
		resp := env.get("/api/export/json?"+apiQ(map[string]string{"path": c.path})).needStatus(t, http.StatusOK)
		cd := resp.header.Get("Content-Disposition")
		if cd == "" {
			t.Fatalf("%s：没有 Content-Disposition", c.why)
		}
		for i := 0; i < len(cd); i++ {
			if cd[i] > 0x7f {
				t.Fatalf("%s：下载头里有裸的非 ASCII 字节 0x%02X，浏览器会按 latin1 解成乱码: %q", c.why, cd[i], cd)
			}
		}
		m := dispositionExtRe.FindStringSubmatch(cd)
		if m == nil {
			t.Fatalf("%s：缺少 filename*=UTF-8''…: %q", c.why, cd)
		}
		got, err := url.PathUnescape(m[1])
		if err != nil {
			t.Fatalf("%s：filename* 百分号解码失败 %v（%q）", c.why, err, m[1])
		}
		if got != c.want {
			t.Errorf("%s：还原出的下载名 = %q, want %q", c.why, got, c.want)
		}
		b := dispositionASCIIRe.FindStringSubmatch(cd)
		if b == nil {
			t.Fatalf("%s：缺少给老浏览器的 filename=\"…\": %q", c.why, cd)
		}
		if strings.ContainsAny(b[1], `;"\`) {
			t.Errorf("%s：ASCII 兜底名里残留了危险字符 %q（完整头 %q）", c.why, b[1], cd)
		}
	}

	// export/md 走同一套下载头生成。
	env.writeManuscript("第一章.md", "# 标题\n\n正文一段。\n")
	cd := env.get("/api/export/md?"+apiQ(map[string]string{"path": "第一章.md"})).
		needStatus(t, http.StatusOK).header.Get("Content-Disposition")
	m := dispositionExtRe.FindStringSubmatch(cd)
	if m == nil {
		t.Fatalf("export/md 缺少 filename*: %q", cd)
	}
	if got, err := url.PathUnescape(m[1]); err != nil || got != "第一章.reviewed.md" {
		t.Errorf("export/md 还原出的下载名 = %q (err %v)", got, err)
	}
}
