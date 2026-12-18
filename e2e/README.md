# e2e —— just-edit 前端浏览器端到端测试（零第三方依赖）

用 Node 直接说 Chrome DevTools Protocol 驱动本机 Chrome / Edge 的无头实例，测真实前端交互。
**不装任何 npm 包**：只用 Node 内置模块（`node:child_process` / `node:http` / `node:fs` / `node:os` / `node:path` / `node:net`）+ Node ≥ 21 的内置 `WebSocket`。

## 怎么跑

在仓库根目录：

```powershell
node e2e/run.cjs          # 跑完整套，打印逐条 PASS/FAIL + 汇总；任一失败退出码非 0
```

只跑一套（入口只有 `run.cjs` 一个）。想指定浏览器：

```powershell
$env:JE_E2E_BROWSER = 'C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe'
node e2e/run.cjs
```

## 依赖什么

| 依赖 | 说明 |
| --- | --- |
| Node ≥ 21（本机 v24 实测） | 需要内置 `WebSocket`；v20 及以下不行 |
| 本机 Chrome 或 Edge | 优先 `C:\Program Files\Google\Chrome\Application\chrome.exe`，退化到 `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`；`JE_E2E_BROWSER` 可强制指定 |
| Go 工具链 | 入口自己执行 `go build -o <临时目录>\just-edit-e2e.exe .`，不覆盖仓库里已有的 `just-edit.exe` |
| 网络 | 只连 `127.0.0.1`：被测服务端口 + DevTools 调试端口，都靠 `net.listen(0)` 现取空闲端口，不访问外网 |

## 跑起来是什么样

1. 建临时目录（`%TEMP%\je-e2e-run-XXXX`），里面放四份夹具稿件：
   `ch01.md`（标题 + 4 段够长的中文正文，`稿件` 一词高频出现）、`concurrent.md`（并发用例专用）、
   `sub/another.md`（子目录列表用例）、`unsafe.md`（写满危险协议 inline，给用例 14 的渲染安全用）。
2. `go build` 出二进制 → `spawn` 起服务：`-root <临时稿件目录> -addr 127.0.0.1:<空闲端口>`，轮询 `/healthz` 确认就绪。
3. `spawn` 起无头浏览器：`--headless=new --remote-debugging-port=<空闲端口> --user-data-dir=<临时目录> --no-first-run --disable-gpu --window-size=1280,900`。
4. `GET /json/list` 找 `type=page` 的 `webSocketDebuggerUrl`，用内置 `WebSocket` 连上；`Page.enable` / `Runtime.enable`，并开 `Emulation.setFocusEmulationEnabled`（无头页起手是「未聚焦」状态，第一次程序化选区偶发不派发 `selectionchange`）。
5. `Page.navigate` + 等 `Page.loadEventFired`，再轮询等首屏就绪（`#fileSelect` 填满 + 自动加载第一份稿件）。
6. 全程监听 `Runtime.exceptionThrown` 与 `Runtime.consoleAPICalled`（`type=error|warning`）：**出现即所在用例失败**，用例 15 再断言累计为 0。
7. 收尾：断开 WS → `Browser.close` → 需要时 `taskkill /T /F` 杀进程树 → 杀掉 just-edit 进程 → 删临时目录（带重试）。

页面操作**不依赖真实鼠标键盘事件**：一律用 `Runtime.evaluate`（`awaitPromise` + `returnByValue`）在页内造 `Range` + `getSelection().addRange()`（这就是 `selectionchange` 的真实来源），等过标注条 120ms 防抖再断言。`prompt` / `confirm` / `beforeunload` 这些原生弹窗走 CDP 的 `Page.javascriptDialogOpening` + `Page.handleJavaScriptDialog`，跑输出里会列出「原生对话框交互 N 次」。

等待一律「轮询条件 + 超时」，超时抛明确信息（等多久、等什么条件、最后一次尝试的错误）；标注条这类「不该出现」的断言用 `assertHolds`（先等一段防抖时间再检查条件仍成立）。

## 用例清单

| # | 覆盖点 |
| --- | --- |
| 1 | 首屏：`document.title`、工具栏控件齐全、`/api/files` 填进 `#fileSelect`、无 console 错误 |
| 2 | 加载 `ch01.md`：预览渲染标题（带 `h-N` 锚点）与 4 段正文、`#docTitle`、状态栏 |
| 3 | 选区标注条：`.sel-bar.show` 出现、五个按钮文案恰为 `批注/高亮/增补/删除/替换`、条在选区包围盒下方且不相交、`backgroundColor` 的 alpha 与 `--menu-alpha` 一致、带 `backdrop-filter: blur()` |
| 4 | 换选区跟随：条与新选区下沿间距 8px 左右、`left` = clamp(选区中心 − 宽/2) 且随选区中心变化 |
| 5 | 点条上按钮落标注：`pointerdown` 的 `defaultPrevented === true`、侧栏卡片 +1、正文 `<span class="ann ann-highlight">`、`#annCount`、顶栏 `#annType` 同步 |
| 6 | 落盘与还原：`fetch('/api/annotations')` 有这条 → `Page.reload` → 卡片与 span 都在、`savedAt` 非空且不再变化 |
| 7 | 修改标注：卡片「修改」→ 弹窗改类型/批注/审阅人 → 卡片文案、正文 span class、`fetch` 回来的 `type/note/author/updated_at` 都变、`created_at` 不变 |
| 8 | 标记解决与删除：卡片 `resolved` + 按钮变「重新打开」+ 服务端 `status=resolved`；删除（confirm）后卡片、正文 span、服务端列表都清空 |
| 9 | 编辑与保存：编辑模式下在 textarea 里选文字**不出**标注条；改正文 → 点「保存」（不用快捷键）→ `fetch('/api/file')` 正文已更新、状态栏「已保存 N 字节」 |
| 10 | 查找替换：面板打开并自动切编辑模式、两次「查找下一个」命中不同位置、全部替换（confirm）后 textarea 内容变化 + 状态栏文案 |
| 11 | 主题与透明度：`#theme` = dark → `<html data-theme="dark">`、`meta color-scheme`；`#menuAlpha` = 50 → `--menu-alpha` = 0.50、`#menuAlphaVal` = `50%`、`localStorage['just-edit.menuAlpha']` = '50'；重载后仍生效，且标注条背景 alpha 变成 0.50 |
| 12 | 乐观并发：页内 `fetch` POST `/api/annotations` 推水位（模拟别处改动）→ UI 再保存 → 状态栏「标注已被别处改动，请重新加载稿件后再编辑」，服务端里**没有**那条新标注、外部那条还在 |
| 13 | 导出：`fetch` 两个导出 URL 断 200 + `Content-Type` + `Content-Disposition`（`ch01.annotations.json` / `ch01.reviewed.md`）；再用 `Fetch.enable` 拦下按钮导航，断言跳转地址逐字符相同（下载落到临时目录，不污染用户 Downloads） |
| 14 | 渲染安全与稿件内跳转：`unsafe.md` 里的 `javascript:` / `data:` / `vbscript:` 链接与图片**不生成锚点/图片**，按字面文本显示；正常外链仍是 `target=_blank rel=noopener`、相对链接带 `data-md-link`，点它就地切稿件（`#docTitle` 变 `ch01.md`），不去请求服务上不存在的 URL |
| 15 | 全程 console error/warning 与未捕获异常累计为 0 |

## JS 覆盖率（顺带产出）

跑完 15 条用例后会多出一张表：`static/js` 每个文件在**这轮真实操作**下被执行到的行占比，
数据来自 CDP 的 `Profiler.startPreciseCoverage` / `takePreciseCoverage`（不是 Coverage 域，
无头 page target 不认 `Coverage.enable`）。要点：

- **每条用例之后取一次**并累积：`Page.reload` 之后旧脚本实例会被丢掉，只在最后取一次会漏掉刷新前跑过的代码
  （曾经因此把 `editAnnotation` 算成未覆盖，app.js 少报十个点）。
- 行口径与 `jsunit/coverage.cjs` 一致：只统计有内容的行，空行不进分母；未覆盖行号写进
  `coverage-js-browser.json`（已 gitignore）。
- 若同目录下有 `coverage-js.json`（先跑 `build.ps1 -Target jstest` 就会生成），表里会多一列「合计」，
  算法是任一层执行到过即算覆盖（合并后 `markdown.js` 与 `annotations.js` 都是 100%）。
- 下限写在 `run.cjs` 顶部的 `JS_COV_FLOORS`（本机实测 app.js 66.76% / annotations.js 93.58% / markdown.js 97.08%，
  下限各留 4~7 个点）。不达标整条命令退出码非 0，CI 的 `e2e` job 会因此变红。
- app.js 剩下没覆盖的三百多行是 git 各弹窗、上传、frp 状态面板、上一个/下一个稿件这些没点到的路径；
  要抬数字就加用例。

## 怎么加用例

在 `e2e/run.cjs` 里追加一段 `testCase(num, '标题', async function () { ... })` 就自动进队列（编号连续、按声明顺序跑）。可用的现成工具：

- `js(body)`：页内执行一段 **async 函数体**，`return` 值按 JSON 取回（`body` 里用字符串拼接，别写 `${}`，也别在 Node 侧用反引号套反引号）。
- `jsWait(body, timeoutMs, '人话描述')`：轮询到真值为止，超时抛「等待条件超时（Nms）: 描述」。
- `assert / assertEq / assertNear`：失败信息自带「期望 / 实际」。
- `planDialog({ accept, promptText })`：预定下一次 `prompt` / `confirm` 的应答（不预定就默认 accept + 空文本）。
- `loadDocViaUI(path)`、`ensurePreviewMode()`、`selectInPreview(段落序号, 起始比例, 字数)`、`expectSelBarShown()`、`selBarGeom()`、`cardSnapshot()`、`fetchAnnotations(path)`、`waitServerAnnotations(path, 判定, …)`、`clickCardButton(卡片选择器, 按钮文案)`、`reloadApp()`。
- 要跨用例带数据（比如标注 id）就用 `global.__e2e = Object.assign({}, global.__e2e, { annId })`；下游用例缺数据时应当显式「依赖用例 N」而不是崩在半路。
- 夹具在 `e2e/fixtures.cjs`：正文别放会被 Markdown 拆碎的 inline 语法，保证「段落 = 一个文本节点」，选区偏移才稳。
- 发现但不修的问题往 `observations.push('…')` 里记一行，会打在报告里。

`e2e/cdp.cjs` 只有协议与进程/端口/HTTP 工具（`CdpClient`、`cdpConnect`、`httpRequest`、`httpJson`、`waitForHttp`、`getFreePort`、`killTree`、`sleep`），加用例一般不用碰它。

## 已知注意点

- 某些受限沙箱里不能用 pipe 捕获子进程输出，所以服务与浏览器的 `stdio` 是 `ignore`，`go build` 用 `inherit`；服务的健康检查走 `/healthz` 轮询。
- 收尾必须把子进程真的杀掉，否则 **Node 不会退出**：子进程（以及没关干净的 WebSocket）在事件循环上是活跃句柄，
  Linux CI 上出现过「15 条用例全 PASS、日志打完了、runner 还干等 15 分钟」。三处修法：
  ① 起子进程时 `detached: true`（Linux/macOS），让它自成进程组，`process.kill(-pid)` 才能连 Chrome 的
  zygote / crashpad 一起收；② `spawn` 之后 `child.unref()`，子进程不吊着事件循环；
  ③ 最后挂一个 `unref` 的看门狗，1.5 秒后还有句柄没放手就 `process.exit`（打一行说明，
  `JE_E2E_DEBUG_HANDLES=1` 时再打句柄清单；CI 里默认开着）。CI 的 `e2e` job 另有 `timeout-minutes: 12` 兜底。
  以前的写法是 `process.kill(-pid, 'SIGKILL')` 但没有 `detached`，子进程不是组长 → `ESRCH`，日志里那句
  「杀进程失败 kill ESRCH」就是它。
- 用例之间有先后（3→4→5→6→7→8 共用同一条标注，9→10 共用编辑区），单独跑某一条不支持。
- 「首屏就绪」和「选区 → 标注条」都用轮询 + 重放兜底；偶发的「标注条在第 2 次选区派发后才出现」会被记进观察记录，不影响判定。
