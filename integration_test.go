package main

// 跨模块集成测试：不重复 api_test.go 的逐接口契约断言，而是把
// 「稿件文件 / 审阅标注 / 导出 / 上传 / git」几个模块串成真实场景，
// 用真临时目录 + 真 HTTP（只打桩 git 与内嵌静态资源，不联网、不真起进程）核对：
//   - 三处视图一致：接口响应 == 磁盘文件 == 下一次读取
//   - 一个模块的失败不会污染另一个模块的数据（坏标注文件、git 失败都不动稿件）
//   - 并发写入靠 savedAt 水位挡住
//
// 跑法（必须带 -gcflags=all=-l）：
//
//	go test -count=1 -gcflags=all=-l -run TestIntegration ./...

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhongjie-cai/gomocker/v2"
)

// integAnn 是测试里构造一条标注的简写，字段名与对外 JSON 完全一致。
func integAnn(id, typ string, start, end int, text, note string) string {
	return fmt.Sprintf(
		`{"id":%q,"type":%q,"author":"me","note":%q,"range":{"start":%d,"end":%d,"text":%q},"status":"open"}`,
		id, typ, note, start, end, text)
}

// integListNames 把 /api/annotations 响应里的标注 id 按顺序取出来，便于跨视图比对。
func integListNames(t *testing.T, obj map[string]any) []string {
	t.Helper()
	list, _ := obj["annotations"].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		m, _ := v.(map[string]any)
		id, _ := m["id"].(string)
		out = append(out, id)
	}
	return out
}

// integFilePaths 从 /api/files 响应里取稿件路径（files 是对象数组，不是字符串数组）。
func integFilePaths(t *testing.T, obj map[string]any) []string {
	t.Helper()
	list, _ := obj["files"].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		m, _ := v.(map[string]any)
		p, _ := m["path"].(string)
		out = append(out, p)
	}
	return out
}

// integSnapshotRoot 记下稿件根目录里所有文件的路径与内容，用于断言「某次失败没有改动任何数据」。
func integSnapshotRoot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("快照目录失败: %v", err)
	}
	return out
}

// integDiffRoot 返回两份快照的差异说明（空切片 = 完全没变）。
func integDiffRoot(a, b map[string]string) []string {
	var out []string
	for k, v := range b {
		if old, ok := a[k]; !ok {
			out = append(out, "新增 "+k)
		} else if old != v {
			out = append(out, "改动 "+k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			out = append(out, "消失 "+k)
		}
	}
	return out
}

// 场景：新建稿件 → 列表 → 读 → 保存改正文 → 打三类标注 → 三方一致 → 改正文 →
// 导出 MD / JSON → 删一条 → 再导出。覆盖 documents / annotations / export 三个模块的连锁行为。
func TestIntegration_NewFileAnnotateExportRoundTrip(t *testing.T) {
	env := newAPIEnv(t)

	// 新建：走前端「新建稿件」那条接口（正文是服务端给的骨架）
	create := env.postRaw("/api/file?"+apiQ(map[string]string{"path": "草稿.md"}),
		strings.NewReader("# 草稿.md\n\n"), "text/plain; charset=utf-8").
		needStatus(t, http.StatusOK)
	_ = create

	// 列表里能看到
	listObj := env.get("/api/files").needStatus(t, http.StatusOK).needJSON(t)
	files, _ := listObj["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("列表应有 1 篇稿件: %#v", listObj["files"])
	}

	// 保存一段中文正文（CJK 字节数 != 字符数，顺手钉住 saved_bytes 的口径）
	body := "# 草稿\n\n第一段有足够长的中文正文用来打标注。\n\n第二段也一样长，方便换选区。\n"
	env.postRaw("/api/file?"+apiQ(map[string]string{"path": "草稿.md"}),
		strings.NewReader(body), "text/plain; charset=utf-8").
		needStatus(t, http.StatusOK).
		needJSON(t)
	if got := env.readRoot("草稿.md"); got != body {
		t.Fatalf("落盘正文与提交不一致: %q", got)
	}

	// 三类标注（add 路径，前端实际用的是整表覆盖，这里两条路都要通）
	for _, a := range []struct {
		id, typ string
		s, e    int
	}{
		{"a1", "highlight", 2, 8},
		{"a2", "insert", 9, 14},
		{"a3", "comment", 20, 26},
	} {
		env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": "草稿.md"}),
			integAnn(a.id, a.typ, a.s, a.e, "中文正文", "批注 "+a.id)).
			needStatus(t, http.StatusOK)
	}

	// 三方一致：接口响应 == 磁盘 == 再读一次
	got := env.get("/api/annotations?"+apiQ(map[string]string{"path": "草稿.md"})).
		needStatus(t, http.StatusOK).needJSON(t)
	if names := integListNames(t, got); strings.Join(names, ",") != "a1,a2,a3" {
		t.Fatalf("接口里的标注顺序/内容不对: %v", names)
	}
	disk := env.mustReadAnnotationsDisk("草稿.md")
	var diskObj annotationsFile
	if err := json.Unmarshal([]byte(disk), &diskObj); err != nil {
		t.Fatalf("磁盘标注文件不是合法 JSON: %v\n%s", err, disk)
	}
	if len(diskObj.Annotations) != 3 || diskObj.File != "草稿.md" {
		t.Fatalf("磁盘标注内容与接口不一致: %#v", diskObj)
	}

	// 改正文（变长）：已存标注的偏移**不会**自动跟随，这是既定语义，钉住防误改
	grown := body + "\n追加的一段也会让偏移量对不上。\n"
	env.postRaw("/api/file?"+apiQ(map[string]string{"path": "草稿.md"}),
		strings.NewReader(grown), "text/plain; charset=utf-8").needStatus(t, http.StatusOK)
	after := env.get("/api/annotations?" + apiQ(map[string]string{"path": "草稿.md"})).needJSON(t)
	first, _ := after["annotations"].([]any)[0].(map[string]any)
	rg, _ := first["range"].(map[string]any)
	if rg["start"].(float64) != 2 || rg["end"].(float64) != 8 {
		t.Fatalf("改正文后偏移被服务端擅自动过: %#v", rg)
	}

	// 导出 MD：导出头 + 三条批注索引；导出 JSON：与磁盘同形
	md := env.get("/api/export/md?"+apiQ(map[string]string{"path": "草稿.md"})).
		needStatus(t, http.StatusOK).text()
	if !strings.Contains(md, "<!-- just-edit export | file: 草稿.md | time:") {
		t.Errorf("导出 MD 缺导出头注释: %s", truncate(md, 120))
	}
	if !strings.Contains(md, "## Review Annotations (3)") {
		t.Errorf("导出 MD 批注计数不对: %s", truncate(md, 200))
	}
	for _, id := range []string{"a1", "a2", "a3"} {
		if !strings.Contains(md, "批注 "+id) {
			t.Errorf("导出 MD 少了 %s 的批注正文", id)
		}
	}
	js := env.get("/api/export/json?"+apiQ(map[string]string{"path": "草稿.md"})).
		needStatus(t, http.StatusOK)
	var exported annotationsFile
	if err := json.Unmarshal(js.body, &exported); err != nil {
		t.Fatalf("导出 JSON 解析失败: %v", err)
	}
	sameJSONText(t, exported, diskObj, "导出 JSON 与磁盘标注文件")

	// 删一条 → 再导出计数变 2，磁盘同步
	env.postJSON("/api/annotations/delete?"+apiQ(map[string]string{"path": "草稿.md"})+"&id=a2", `{}`).
		needStatus(t, http.StatusOK)
	md2 := env.get("/api/export/md?"+apiQ(map[string]string{"path": "草稿.md"})).
		needStatus(t, http.StatusOK).text()
	if !strings.Contains(md2, "## Review Annotations (2)") || strings.Contains(md2, "批注 a2") {
		t.Fatalf("删除后导出没同步: %s", truncate(md2, 200))
	}
}

// 场景：子目录稿件 + 上传 + 标注落盘的文件名转义 + 路径穿越在真实目录树下不落任何文件。
func TestIntegration_SubdirUploadAnnotateAndPathGuards(t *testing.T) {
	env := newAPIEnv(t)
	env.writeManuscript("chapters/ch01.md", "# 第一章\n\n正文。\n")

	// 上传到子目录，再对两篇稿件分别打标注 → 标注文件名按契约编码（`/` → %2F + hash8 后缀）
	env.upload("/api/upload", map[string]string{"dir": "chapters", "rename": "ch02.md"},
		"src.md", []byte("# 第二章\n\n另一段正文。\n")).needStatus(t, http.StatusOK)
	for rel, id := range map[string]string{"chapters/ch01.md": "c1", "chapters/ch02.md": "c2"} {
		env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": rel}),
			integAnn(id, "highlight", 2, 5, "正文", "标记")).needStatus(t, http.StatusOK)
		if _, ok := env.readAnnotationsDisk(rel); !ok {
			t.Fatalf("%s 的标注没落盘", rel)
		}
	}
	for _, rel := range []string{"chapters/ch01.md", "chapters/ch02.md"} {
		want := annotationNameContract(rel)
		if _, err := os.Stat(filepath.Join(env.root, ".just-edit", want)); err != nil {
			t.Fatalf("标注文件名不对，缺 %s: %v", want, err)
		}
	}
	// 顺手钉死当年那个 bug：子目录稿件 `chapters/ch01.md` 与顶层同名假稿件 `chapters__ch01.md`
	// 绝不能共用一个标注文件（旧编码 `/`→`__` 正是这样撞的）。
	env.writeManuscript("chapters__ch01.md", "# 顶层同名假稿件\n")
	env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": "chapters__ch01.md"}),
		integAnn("c3", "comment", 0, 2, "顶层", "另一篇")).needStatus(t, http.StatusOK)
	if a, b := annotationNameContract("chapters/ch01.md"), annotationNameContract("chapters__ch01.md"); a == b {
		t.Fatalf("两篇不同稿件的标注文件名又撞上了: %s", a)
	}
	subDisk, ok := env.readAnnotationsDisk("chapters/ch01.md")
	if !ok || !strings.Contains(subDisk, `"c1"`) || strings.Contains(subDisk, `"c3"`) {
		t.Errorf("子目录稿件的标注被顶层同名稿件污染: %q", subDisk)
	}

	// 列表要带出子目录稿件
	listObj := env.get("/api/files").needStatus(t, http.StatusOK).needJSON(t)
	names := integFilePaths(t, listObj)
	joined := strings.Join(names, "|")
	for _, want := range []string{"chapters/ch01.md", "chapters/ch02.md"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("列表少了 %s: %v", want, names)
		}
	}

	// 各种穿越写法：一律 400，并且真实目录树里不能多出任何文件（前后快照比对）
	before := integSnapshotRoot(t, env.root)
	for _, bad := range []string{"../outside.md", "..%2Foutside.md", "%2e%2e/outside.md", "chapters/../../outside.md"} {
		env.get("/api/file?path="+bad).needError(t, http.StatusBadRequest)
		env.postRaw("/api/file?path="+bad, strings.NewReader("x"), "text/plain; charset=utf-8").
			needError(t, http.StatusBadRequest)
	}
	// 绝对路径是另一条既定口径：resolve 只削掉一个前导 /，于是它落到 <root>/etc/hosts，
	// 读的结果是 404「不存在」而不是 400「非法」——api_test.go 也钉着这个差别，集成层不另立说法。
	env.get("/api/file?path=/etc/hosts").needStatus(t, http.StatusNotFound)
	env.postRaw("/api/file?"+apiQ(map[string]string{"path": ".just-edit/chapters__ch01.md.annotations.json"}),
		strings.NewReader("{}"), "text/plain; charset=utf-8").needError(t, http.StatusBadRequest, "reserved path")
	if diff := integDiffRoot(before, integSnapshotRoot(t, env.root)); len(diff) != 0 {
		t.Fatalf("非法路径请求动到了磁盘: %v", diff)
	}

	// 根外真放一个靶文件：确认既读不到也写不出去
	secret := filepath.Join(env.base(), "outside-secret.md")
	if err := os.WriteFile(secret, []byte("不许读"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(secret) })
	env.get("/api/file?path=../outside-secret.md").needError(t, http.StatusBadRequest)
	if b, err := os.ReadFile(secret); err != nil || string(b) != "不许读" {
		t.Fatalf("根外文件被改动: %q %v", b, err)
	}
}

// 场景：两个客户端并发写标注 —— savedAt 水位必须挡住后到的旧版本。
func TestIntegration_ConcurrentEditorsBlockedBySavedAt(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "co-edit.md"
	env.writeManuscript(rel, "# 共编\n\n正文一段。\n")
	q := "/api/annotations?" + apiQ(map[string]string{"path": rel})

	// A 第一次写（还没有水位，不带 ifSavedAt 也允许）
	a1 := env.postJSON(q, `{"annotations":[`+integAnn("x1", "comment", 2, 5, "正文", "A 的话")+`]}`).
		needStatus(t, http.StatusOK).needJSON(t)
	s1 := a1["savedAt"].(string)
	if s1 == "" {
		t.Fatal("第一次写入没有回传 savedAt")
	}

	// B 读到 A 的版本与水位
	b1 := env.get(q).needStatus(t, http.StatusOK).needJSON(t)
	if strings.Join(integListNames(t, b1), ",") != "x1" {
		t.Fatalf("B 没读到 A 的标注: %v", integListNames(t, b1))
	}
	if b1["savedAt"] != s1 {
		t.Fatalf("B 读到的水位与 A 写后返回的不一致: %v vs %v", b1["savedAt"], s1)
	}

	// B 基于新水位写入 → 成功，水位前进
	b2 := env.postJSON(q, `{"annotations":[`+integAnn("x1", "comment", 2, 5, "正文", "A 的话")+
		`,`+integAnn("x2", "highlight", 6, 9, "一段", "B 的标记")+`],"ifSavedAt":`+jsonString(s1)+`}`).
		needStatus(t, http.StatusOK).needJSON(t)
	s2 := b2["savedAt"].(string)
	if s2 == s1 {
		t.Fatal("第二次写入的水位没有前进")
	}

	// A 拿着过期水位再写 → 409，且磁盘内容仍是 B 的版本
	diskAfterB := env.mustReadAnnotationsDisk(rel)
	conflict := env.postJSON(q, `{"annotations":[`+integAnn("x3", "comment", 2, 5, "正文", "A 覆盖")+
		`],"ifSavedAt":`+jsonString(s1)+`}`).
		needStatus(t, http.StatusConflict).
		needJSON(t)
	if msg, _ := conflict["error"].(string); !strings.Contains(msg, "annotations changed concurrently") {
		t.Fatalf("并发冲突文案不对: %q", msg)
	}
	if env.mustReadAnnotationsDisk(rel) != diskAfterB {
		t.Fatal("409 的写入动到了磁盘，水位没起作用")
	}

	// A 重新加载（拿新水位）再写 → 成功，三方一致
	a3 := env.get(q).needStatus(t, http.StatusOK).needJSON(t)
	ok3 := env.postJSON(q, `{"annotations":[`+integAnn("x3", "comment", 2, 5, "正文", "A 覆盖")+
		`],"ifSavedAt":`+jsonString(a3["savedAt"].(string))+`}`).
		needStatus(t, http.StatusOK).needJSON(t)
	env.needSavedAtOnDisk(ok3, rel)
	if strings.Join(integListNames(t, env.get(q).needJSON(t)), ",") != "x3" {
		t.Fatal("最终状态不是 A 的新版本")
	}
}

// 场景：同一篇稿件上**两套互不相干的水位** —— 正文用内容哈希（乐观锁），标注用 savedAt。
// 钉的是跨模块隔离：改正文不会让标注写入 409，写标注也不会让正文保存 409；
// 而正文水位失败时必须一个字节都不写、也不许动标注存储。
func TestIntegration_ManuscriptHashWatermarkIsIndependentOfAnnotationSavedAt(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "两把水位.md"
	fileURL := "/api/file?" + apiQ(map[string]string{"path": rel})
	annURL := "/api/annotations?" + apiQ(map[string]string{"path": rel})
	hashOf := func(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
	save := func(body, hash string) *apiResp {
		h := http.Header{}
		if hash != "" {
			h.Set("If-Content-Hash", hash)
		}
		return env.sendWithHeader(http.MethodPost, fileURL, strings.NewReader(body), "text/plain", h)
	}

	env.writeManuscript(rel, "# 初稿\n")
	env.postJSON(annURL, `{"annotations":[`+integAnn("w1", "comment", 2, 5, "稿", "第一轮意见")+`]}`).
		needStatus(t, http.StatusOK)

	// 1) 正文保存走水位：读稿件 → 拿哈希 → 带哈希保存 → 200
	read := env.get(fileURL).needStatus(t, http.StatusOK)
	hash1 := read.header.Get("X-Content-Hash")
	if hash1 != hashOf("# 初稿\n") {
		t.Fatalf("GET 带出的水位不对: %q", hash1)
	}
	annBefore := env.mustReadAnnotationsDisk(rel)
	saved := save("# 初稿（改过一笔）\n", hash1).needStatus(t, http.StatusOK).needJSON(t)
	if saved["contentHash"] != hashOf("# 初稿（改过一笔）\n") {
		t.Fatalf("保存响应里的新水位不对: %#v", saved["contentHash"])
	}
	// 改了正文，标注存储必须原样不动（跨模块隔离）
	if env.mustReadAnnotationsDisk(rel) != annBefore {
		t.Fatal("保存正文动到了标注存储")
	}

	// 2) 标注写入用的 savedAt 水位与正文互不影响：正文刚改过，标注旧水位照样能写
	annWatermark := env.get(annURL).needStatus(t, http.StatusOK).needJSON(t)["savedAt"].(string)
	env.postJSON(annURL, `{"annotations":[`+integAnn("w2", "highlight", 2, 5, "稿", "第二轮标记")+
		`],"ifSavedAt":`+jsonString(annWatermark)+`}`).needStatus(t, http.StatusOK)

	// 3) 正文水位过期 → 409：正文与标注存储都不许被碰
	env.writeManuscript(rel, "# 外面改过的\n")
	conflict := save("# 我这边改的\n", hash1).needStatus(t, http.StatusConflict).needJSON(t)
	if msg, _ := conflict["error"].(string); !strings.Contains(msg, "manuscript changed concurrently") {
		t.Fatalf("正文 409 文案不对: %q", msg)
	}
	if env.readRoot(rel) != "# 外面改过的\n" {
		t.Fatalf("正文 409 却写进了盘: %q", env.readRoot(rel))
	}
	if env.mustReadAnnotationsDisk(rel) == annBefore {
		t.Fatal("第二步写的标注没落盘（被正文的 409 牵连了）")
	}
	if leftovers := tmpLeftovers(t, env.root); len(leftovers) != 0 {
		t.Errorf("正文 409 留下了临时文件: %v", leftovers)
	}

	// 4) 标注侧的 409 也不会挡住正文保存：拿新哈希正常存
	newHash := env.get(fileURL).needStatus(t, http.StatusOK).header.Get("X-Content-Hash")
	env.postJSON(annURL, `{"annotations":[`+integAnn("w3", "comment", 0, 1, "稿", "过期写入")+
		`],"ifSavedAt":`+jsonString(annWatermark)+`}`).needStatus(t, http.StatusConflict)
	save("# 外面改过的（再改一笔）\n", newHash).needStatus(t, http.StatusOK)
	if env.readRoot(rel) != "# 外面改过的（再改一笔）\n" {
		t.Errorf("标注的 409 牵连到了正文保存: %q", env.readRoot(rel))
	}
	// 两套水位此刻各自独立前进
	if h := env.get(fileURL).needStatus(t, http.StatusOK).header.Get("X-Content-Hash"); h != hashOf("# 外面改过的（再改一笔）\n") {
		t.Errorf("正文水位没跟着最后一次保存走: %q", h)
	}
	if got := env.get(annURL).needStatus(t, http.StatusOK).needJSON(t)["savedAt"].(string); got == annWatermark {
		t.Error("标注水位没有前进")
	}
}

// 场景：用户手改 .just-edit 里的标注文件改坏了 —— 所有标注接口必须拒绝写入（不覆写），
// 三个读/导出接口给同一种结局，把文件修好后自动恢复。
func TestIntegration_CorruptAnnotationStoreIsContainedAndRecoverable(t *testing.T) {
	env := newAPIEnv(t)
	const rel = "broken.md"
	env.writeManuscript(rel, "# 坏文件\n\n正文一段。\n")
	env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": rel}),
		integAnn("keep1", "highlight", 2, 5, "正文", "别丢")).needStatus(t, http.StatusOK)

	q := "?" + apiQ(map[string]string{"path": rel})
	targets := map[string]func() *apiResp{
		"GET /api/annotations":  func() *apiResp { return env.get("/api/annotations" + q) },
		"GET /api/export/json":  func() *apiResp { return env.get("/api/export/json" + q) },
		"GET /api/export/md":    func() *apiResp { return env.get("/api/export/md" + q) },
		"POST /api/annotations": func() *apiResp { return env.postJSON("/api/annotations"+q, `{"annotations":[]}`) },
		"POST .../add": func() *apiResp {
			return env.postJSON("/api/annotations/add"+q, integAnn("x", "comment", 2, 5, "正文", ""))
		},
		"POST .../update": func() *apiResp { return env.postJSON("/api/annotations/update"+q+"&id=keep1", `{"note":"改一下"}`) },
		"POST .../delete": func() *apiResp { return env.postJSON("/api/annotations/delete"+q+"&id=keep1", `{}`) },
	}

	// 多打一个逗号 —— 手改配置文件最常见的坏法
	env.writeAnnotationsDisk(rel, `{"file":"broken.md","annotations":[{"id":"keep1",},]}`)
	before := integSnapshotRoot(t, env.root)
	var firstMsg string
	for name, call := range targets {
		resp := call()
		msg := resp.needError(t, http.StatusInternalServerError, "annotations file unreadable")
		if firstMsg == "" {
			firstMsg = msg
		} else if msg != firstMsg {
			t.Fatalf("%s 的文案与其它接口不一致:\n%s\n%s", name, msg, firstMsg)
		}
	}
	if diff := integDiffRoot(before, integSnapshotRoot(t, env.root)); len(diff) != 0 {
		t.Fatalf("读不动的情况下有接口仍然覆写了磁盘: %v", diff)
	}
	if !strings.Contains(env.mustReadAnnotationsDisk(rel), "keep1") {
		t.Fatal("坏文件被覆盖，原标注已丢")
	}

	// 手工修好（真实修法就是编辑那个文件）；BOM 与 annotations:null 也要容忍
	env.writeAnnotationsDisk(rel, "\xef\xbb\xbf"+`{"file":"broken.md","annotations":[`+
		integAnn("keep1", "highlight", 2, 5, "正文", "别丢")+`]}`)
	back := env.get("/api/annotations"+q).needStatus(t, http.StatusOK).needJSON(t)
	if strings.Join(integListNames(t, back), ",") != "keep1" {
		t.Fatalf("修好后没恢复（BOM 容忍失败？）: %v", integListNames(t, back))
	}
	env.writeAnnotationsDisk(rel, `{"file":"broken.md","annotations":null}`)
	nullObj := env.get("/api/annotations"+q).needStatus(t, http.StatusOK).needJSON(t)
	if list, ok := nullObj["annotations"].([]any); !ok || len(list) != 0 {
		t.Fatalf("annotations:null 应读成空数组: %#v", nullObj["annotations"])
	}
}

// 场景：git 模块与稿件/标注模块互不污染 —— git 失败（按 category 映射）时磁盘一个字都不动。
func TestIntegration_GitFailuresLeaveManuscriptsAndAnnotationsAlone(t *testing.T) {
	env := newAPIEnv(t)
	env.writeManuscript("ch01.md", "# 一\n\n正文。\n")
	env.postJSON("/api/annotations/add?"+apiQ(map[string]string{"path": "ch01.md"}),
		integAnn("g1", "comment", 2, 4, "正文", "先看一眼")).needStatus(t, http.StatusOK)

	// 仓库态：让 git 命令失败，断言状态码按 category 映射且磁盘不变。
	// 同一个 mocker 里按调用顺序排桩：第一次 commit 在 add 阶段就撞 index.lock（认不出 → 500 unknown），
	// 第二次 commit 是干净工作区（→ 400 usage）。
	withGitRepoForIntegration(t, true)
	m := gomocker.NewMocker(t)
	m.Mock(runGit).Expects("add", "-A").
		Returns("", "fatal: Unable to create '.git/index.lock': File exists.", errors.New("exit status 128")).Once()

	before := integSnapshotRoot(t, env.root)
	env.postJSON("/api/git/commit", `{"message":"试试","all":true}`).
		needGitError(t, http.StatusInternalServerError, "unknown")
	if diff := integDiffRoot(before, integSnapshotRoot(t, env.root)); len(diff) != 0 {
		t.Fatalf("git 失败动到了稿件/标注: %v", diff)
	}

	m.Mock(runGit).Expects("add", "-A").Returns("", "", nil).Once()
	m.Mock(runGit).Expects("commit", "-m", "试试").
		Returns("On branch main\nnothing to commit, working tree clean", "", errors.New("exit status 1")).Once()
	env.postJSON("/api/git/commit", `{"message":"试试","all":true}`).
		needGitError(t, http.StatusBadRequest, "usage", "nothing to commit")
	if diff := integDiffRoot(before, integSnapshotRoot(t, env.root)); len(diff) != 0 {
		t.Fatalf("git 无操作时也动了磁盘: %v", diff)
	}

	// git 模块全程没往稿件根里写东西，标注也还在
	names := integFilePaths(t, env.get("/api/files").needJSON(t))
	if len(names) != 1 || !strings.Contains(names[0], "ch01.md") {
		t.Fatalf("git 流程改了稿件列表: %v", names)
	}
	if strings.Join(integListNames(t, env.get("/api/annotations?path=ch01.md").needJSON(t)), ",") != "g1" {
		t.Fatal("git 流程把标注弄丢了")
	}
}

// jsonString 把字符串包成 JSON 字面量（测试里拼 body 用，避免手写转义出错）。
func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// withGitRepoForIntegration 把 isGitRepo 设成指定值并在用例结束后还原
// （与 git_http_test.go 里的 withGitRepo 同职责，这里独立实现避免跨文件耦合）。
func withGitRepoForIntegration(t *testing.T, v bool) {
	t.Helper()
	old := isGitRepo
	isGitRepo = v
	t.Cleanup(func() { isGitRepo = old })
}

// 场景：启用登录后的完整流程。要钉的不是「401 长什么样」（auth_test.go 已逐接口锁过），
// 而是登录这道门**不改变既有链路**：不登录只能拿到界面壳子（静态 "/" 仍 200、
// /api/auth-status 回答 required=true），登录后 列表 → 读正文 → 打标注 → 导出 一路语义不变。
func TestIntegration_LoginGateWrapsTheWholeWorkflow(t *testing.T) {
	static, err := fs.Sub(staticFolder, "static")
	if err != nil {
		t.Fatalf("取内嵌静态资源失败: %v", err)
	}
	env := newAPIEnvWithStatic(t, static)
	env.writeManuscript("a.md", "# A\n\n正文一段。\n")
	env.writeManuscript("b.md", "# B\n\n另一段正文。\n")
	// 先启用登录，再逐项断言。凭据用中文，顺带钉 UTF-8 用户名/口令可用。
	withLogin(t, true, "编辑", "p@ss 词")

	// 没登录：数据接口一律 401 + Basic 挑战；前端本身可达，也问得到「要不要登录」。
	env.get("/api/files").needError(t, http.StatusUnauthorized, "login required")
	env.get("/api/file?"+apiQ(map[string]string{"path": "a.md"})).needError(t, http.StatusUnauthorized, "login required")
	env.postJSON("/api/annotations/add?path=a.md", integAnn("x1", "comment", 2, 4, "正文", "别处看不到")).
		needError(t, http.StatusUnauthorized, "login required")
	// 页内 fetch 形状的 401 不带 WWW-Authenticate 挑战（带了 Chrome 会弹原生框、fetch 挂死，
	// 前端就写不出「用户名或口令不对」）；挑战只留给地址栏导航，细节见 auth_test.go。
	if got := env.get("/api/files").header.Get("WWW-Authenticate"); got != "" {
		t.Fatalf("API 请求形状的 401 不该带 Basic 挑战，实际 %q", got)
	}
	shell := env.get("/").needStatus(t, http.StatusOK)
	if !strings.Contains(shell.text(), `id="loginMask"`) {
		t.Fatal("登录功能上线后，未登录也应能拿到带登录框的前端页面（否则前端没法问要不要登录）")
	}
	status := env.get("/api/auth-status").needStatus(t, http.StatusOK).needJSON(t)
	needKeys(t, status, "required")
	if status["required"] != true {
		t.Fatalf("/api/auth-status 应说 required=true: %v", status)
	}

	// 登录之后：同一批接口恢复原有语义。
	authed := func(method, target, body string) *apiResp {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		r, err := http.NewRequest(method, env.srv.URL+target, rd)
		if err != nil {
			t.Fatalf("%s %s 构造请求失败: %v", method, target, err)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		r.Header.Set("Authorization", basicHeaderFor("编辑", "p@ss 词"))
		res, err := env.client.Do(r)
		if err != nil {
			t.Fatalf("%s %s 失败: %v", method, target, err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("读 %s 响应失败: %v", target, err)
		}
		return &apiResp{method: method, target: target, status: res.StatusCode, header: res.Header, body: data}
	}

	listObj := authed(http.MethodGet, "/api/files", "").needStatus(t, http.StatusOK).needJSON(t)
	if names := integFilePaths(t, listObj); len(names) != 2 {
		t.Fatalf("登录后稿件列表不对: %v", names)
	}
	body := authed(http.MethodGet, "/api/file?"+apiQ(map[string]string{"path": "a.md"}), "").needStatus(t, http.StatusOK)
	if !strings.Contains(body.text(), "正文一段") {
		t.Fatalf("登录后读不到正文: %q", body.text())
	}
	added := authed(http.MethodPost, "/api/annotations/add?"+apiQ(map[string]string{"path": "a.md"}),
		integAnn("x1", "comment", 2, 6, "正文一段", "登录后加的"))
	added.needStatus(t, http.StatusOK)
	savedAt := needRFC3339Nano(t, added.needJSON(t), "savedAt")
	if disk := env.mustReadAnnotationsDisk("a.md"); !strings.Contains(disk, "登录后加的") {
		t.Fatalf("登录后写的标注没落盘: %s", disk)
	}

	exported := authed(http.MethodGet, "/api/export/json?"+apiQ(map[string]string{"path": "a.md"}), "").
		needStatus(t, http.StatusOK)
	if got := exported.header.Get("Content-Disposition"); !strings.Contains(got, "a.annotations.json") {
		t.Errorf("导出文件名不对: %q", got)
	}
	var doc annotationsFile
	if err := json.Unmarshal(exported.body, &doc); err != nil || len(doc.Annotations) != 1 {
		t.Fatalf("导出内容与落盘不一致: %v (%s)", err, exported.text())
	}
	if got := env.needSavedAtOnDisk(added.needJSON(t), "a.md"); got != savedAt {
		t.Fatalf("写入返回的水位 %q 与磁盘上的 %q 不一致", savedAt, got)
	}

	// 口令差一个字符就整条链路都进不来（不是「部分接口放行」）。
	wrong, err := http.NewRequest(http.MethodGet, env.srv.URL+"/api/files", nil)
	if err != nil {
		t.Fatalf("构造错凭据请求失败: %v", err)
	}
	wrong.Header.Set("Authorization", basicHeaderFor("编辑", "p@ss 词X"))
	res, err := env.client.Do(wrong)
	if err != nil {
		t.Fatalf("错凭据请求失败: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("口令差一个字符应当 401，实际 %d", res.StatusCode)
	}
}
