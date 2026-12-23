# e2e —— just-edit 前端浏览器端到端测试（零第三方依赖）

用 Node 直接说 Chrome DevTools Protocol 驱动本机 Chrome / Edge 的无头实例，测真实前端交互。
**不装任何 npm 包**：只用 Node 内置模块（`node:child_process` / `node:http` / `node:fs` / `node:os` / `node:path` / `node:net`）+ Node ≥ 21 的内置 `WebSocket`。

这一层在总文档里的位置：它怎么进 CI、覆盖率怎么算怎么卡见 [../DEVELOP.md](../DEVELOP.md)；被测的行为约定在 [../README.md](../README.md)（运行与登录）与 [../API.md](../API.md)（接口与状态码）。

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

1. 建临时目录（`%TEMP%\je-e2e-run-XXXX`），里面放六份夹具稿件（名单由 `fixtures.sortedPaths()` 提供给断言用）：
   `ch01.md`（标题 + 4 段够长的中文正文，`稿件` 一词高频出现）、`concurrent.md`（并发用例专用）、
   `sub/another.md`（子目录列表用例）、`unsafe.md`（写满危险协议 inline，给用例 14 的渲染安全用）、
   `we;ird.md` 与 `第一章 稿件.md`（**文件名本身**带分号 / 带中文和空格，给用例 13 的导出下载名用）。
2. `go build` 出二进制 → `spawn` 起服务：`-root <临时稿件目录> -addr 127.0.0.1:<空闲端口>`，**并且带
   `JUST_EDIT_LOGIN_USER=编辑` / `JUST_EDIT_LOGIN_PASS='p@ss 词'`**（`env` 传 `process.env` 的整份拷贝再补这两个，
   只传这两个会把 PATH 丢掉、服务起不来）。整套用例都在「启用登录」的模式下跑；凭据故意含中文与空格，
   顺带钉住「按 UTF-8 比较」。轮询 `/healthz`（免登录豁免）确认就绪，再跑 `loginSelfCheck()`（Node 侧）：
   `/api/auth-status` 报 `required=true`、匿名与错凭据的 `/api/files` 是 401、当前口令 200、
   **API 形状（`Accept: */*`）的 401 不带 `WWW-Authenticate`、导航形状（`Sec-Fetch-Mode: navigate`）才带**、
   CORS 预检 204 且 `Access-Control-Allow-Headers` 含 `Authorization`。
3. `spawn` 起无头浏览器：`--headless=new --remote-debugging-port=<空闲端口> --user-data-dir=<临时目录> --no-first-run --disable-gpu --window-size=1280,900`。
4. `GET /json/list` 找 `type=page` 的 `webSocketDebuggerUrl`，用内置 `WebSocket` 连上；`Page.enable` / `Runtime.enable`，并开 `Emulation.setFocusEmulationEnabled`（无头页起手是「未聚焦」状态，第一次程序化选区偶发不派发 `selectionchange`）；`Browser.setDownloadBehavior` 把下载指向临时目录并开 `eventsEnabled`（导出用例要用 `Browser.downloadWillBegin`）。
5. `Page.navigate` + 等 `Page.loadEventFired`，然后进「就绪」阶段（不算用例）：
   **等登录遮罩出现 → 页内装 fetch 凭据包装器 → 往 `#loginUser` / `#loginPass` 写值并对 `form#loginForm` 派发 `submit` → 轮询等遮罩 hidden、`#fileSelect` 填上、`#docTitle` 变成 `ch01.md`**。
   凭据只活在 `app.js` 的内存里（不写 storage），所以 `Page.reload` 之后必须重新登录一遍：`reloadApp()` = `reloadBare()` + `loginThroughUI()`，`loginThroughUI` 顺带重装包装器（刷新把它一起清了）。失败信息会带上当时的页内登录状态。
6. 全程监听 `Runtime.exceptionThrown` 与 `Runtime.consoleAPICalled`（`type=error|warning`）：**出现即所在用例失败**，用例 20 再断言累计为 0。
7. 收尾：关掉 Network 观察 → 断开 WS → `Browser.close` → 需要时 `taskkill /T /F` 杀进程树 → 杀掉 just-edit 进程（用例 16 换口令重启后的那个 PID）→ 删临时目录（带重试）。


页面操作**不依赖真实鼠标键盘事件**：一律用 `Runtime.evaluate`（`awaitPromise` + `returnByValue`）在页内造 `Range` + `getSelection().addRange()`（这就是 `selectionchange` 的真实来源），等过标注条 120ms 防抖再断言。`prompt` / `confirm` / `beforeunload` 这些原生弹窗走 CDP 的 `Page.javascriptDialogOpening` + `Page.handleJavaScriptDialog`，跑输出里会列出「原生对话框交互 N 次」。

等待一律「轮询条件 + 超时」，超时抛明确信息（等多久、等什么条件、最后一次尝试的错误）；标注条这类「不该出现」的断言用 `assertHolds`（先等一段防抖时间再检查条件仍成立）。

### 登录后页内 fetch 怎么带凭据

`installFetchAuthWrapper()` 在页内把原始 `fetch` 存成 `window.__jeFetchRaw` 再包一层：
**同源 + 路径以 `/api/` 开头 + 不是 `/api/auth-status` + 调用方自己没给 `Authorization`** 时才注入
`Authorization: Basic <b64>`；base64 在页内现算（`btoa(unescape(encodeURIComponent('用户:口令')))`，和 `app.js` 同一个写法），Node 侧不预先拼字符串，少一处 UTF-8 转义坑。
`window.__jeAuthOff === true` 时**完全不注入**（只给登录用例制造「不带凭据」的场景用，用完必须关回去）。
app.js 的 `api()` 本来就会带自己的 `Authorization`，包装器看到已有头就放行，不会覆盖。

### 401 的形状：为什么以前要「重放」，现在不用了

历史背景：页内 `fetch` 一旦拿到带 `WWW-Authenticate` 的 401，Chrome 会先去弹原生 Basic 认证对话框，
无头没有 UI → 请求永久 pending → Promise 永不 settle（带不带 `Authorization` 都一样，5s / 20s 都观测到过挂死）。
当时为了测「不带凭据 / 凭据不对」，只能在 Request 阶段截获 + Node 侧原样重放 + `Fetch.fulfillRequest` 喂回页面。

服务端已经改成**只对导航请求发挑战**（`auth.go wantsLoginChallenge`：`Sec-Fetch-Mode: navigate` 或 `Accept` 含 `text/html`），
页内 fetch / XHR 的 401 只有状态码 + `{"error":"login required"}`。所以那套截获重放脚手架已经删掉
（`startChallengeReplay` / `stopChallengeReplay` / `onChallengeRequestPaused` / `replayableHeaders` 都不在了）。
现在：

- 用例 15 直接发页内 `fetch('/api/files')`，断 Promise 正常返回、401、响应体、**且 `www-authenticate` 为 `null`**（这条就是那个修复的回归锁）。
- 「包装器到底注入没注入凭据」改用 Network 域被动观察：`startRequestHeaderProbe()` / `stopRequestHeaderProbe()` / `netRequests(url)`
  记下 `Network.requestWillBeSent` 的实际请求头，并由 `Network.responseReceived` 回填状态码 —— 只读、不改请求。

### 凭据轮换（用例 16 为什么要重启服务）

`restartServerWithPassword(LOGIN_PASS2)` 在**页面保持打开**的情况下把 just-edit 按同一个端口杀掉重起，只换 `JUST_EDIT_LOGIN_PASS`
（`startServer(fixedPort, {tag, oldPass})` 支持指定端口并最多试三轮，避免端口还没放手就判死）。
记账：全局 `activePass` 是当前生效口令，`loginSelfCheck()`、页内包装器的 b64（`installFetchAuthWrapper()` 每次顺手刷新
`window.__jeAuthB64`）、以及 `loginThroughUI()` 提交表单都用它 —— 所以轮换之后的所有用例仍在登录态里跑。
触发方式是点真实按钮 `#btnLoad`：`app.js` 还揣着旧 `state.authHeader` → 401 → `requireLoginNow()` → 遮罩挂回。
状态栏文案实况（已写进观察记录）：`requireLoginNow` 先写「登录已失效，请重新登录」，紧接着被调用方 `loadFile` 的
catch 顶成「加载失败: login required」；等下一次 frpc 轮询（6 秒）再 401，那条路径不碰状态栏，文案才停回「登录已失效，请重新登录」。
所以断言用 `startStatusRecorder()` 变更记录 + 轮询等状态栏最终等于该文案。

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
| 13 | 导出：① `fetch` 两个导出 URL（带凭据）断 200 + `Content-Type` + `Content-Disposition`（`ch01.annotations.json` / `ch01.reviewed.md`）；② 点真实 `#btnExportJson` / `#btnExportMd` 断状态栏「已导出 <文件名>」、`Browser.downloadWillBegin` 的名字与 `blob:` URL、产物真的落到临时下载目录且与接口响应体一致（MD 的 `time:` 水印归一化后再比）、点按钮**没有**任何导航（`location.href` 不变 + 没有 `Page.frameStartedLoading` / `loadEventFired`）；③ 文件名带分号（`we;ird.md`）与带中文和空格（`第一章 稿件.md`）的两份夹具：响应头里 `filename="we_ird…"` / `filename="______…"` 与 `filename*=UTF-8''<真名>` 两条都在，浏览器最终下载名必须等于**真名**（`we;ird.annotations.json` / `第一章 稿件.reviewed.md`），不截断、不退化成下划线兜底名、不乱码；④ 改写导出响应头验前端两条退路：`drop`（整个剥掉 `Content-Disposition`，前端必须自己拼出与后端同名）与 `ascii`（只留 `filename="…"`，前端必须取引号里那份）。前端已改成 `api()` + Blob 下载，Blob 不是网络请求，所以老写法「`Fetch.enable` 拦导航断 URL」失效 |
| 14 | 渲染安全与稿件内跳转：`unsafe.md` 里的 `javascript:` / `data:` / `vbscript:` 链接与图片**不生成锚点/图片**，按字面文本显示；正常外链仍是 `target=_blank rel=noopener`、相对链接带 `data-md-link`，点它就地切稿件（`#docTitle` 变 `ch01.md`），不去请求服务上不存在的 URL |
| 15 | 登录对话框：`Page.reload` 之后遮罩重新出现、`#fileSelect` 是空的、状态栏「请先登录」（不登录就不加载数据）；`GET /api/auth-status` → `{"required":true}` 且只回这一个字段、`POST` → 405 `GET only`；`__jeAuthOff=true` 的页内 `fetch('/api/files')` → Promise 正常返回、401、`{"error":"login required"}`、**`WWW-Authenticate` 为 null**，且 Network 观察到那条请求真的没有 `Authorization`；关掉开关后同一条 → 200（Network 里带 `Basic `）；空提交 → 「用户名和口令都要填」、错口令 → 「用户名或口令不对」（两次都断遮罩仍在、列表仍空、`submit` 被 `preventDefault`，错口令那条断服务端回 401）；**用户名写成 ` 编辑 `（前后各一个空格）+ 正确口令 → 登录成功**（前端 trim 与服务端 TrimSpace 同口径）；遮罩 hidden、口令框清空、状态栏出现过「已登录」（靠 `#status` 的 MutationObserver 抓，它马上会被「共 N 个稿件」顶掉）、`#loginMsg` = 「已登录」、列表填上六份夹具并自动加载；`localStorage` / `sessionStorage` 里没有口令、用户名或 `Basic ` |
| 16 | 凭据轮换：页面不关，服务按同一端口重起并换 `JUST_EDIT_LOGIN_PASS`（Node 侧自检顺带断旧口令已 401、新口令 200）；点真实 `#btnLoad` → app 自己的 `api()` 带旧凭据收 401 → `requireLoginNow()` 把遮罩挂回、`#loginMsg` 写「登录已失效，请重新登录」、状态栏变更记录里先出现该文案再被调用方的「加载失败: 登录已失效，请重新登录」顶掉（401 时前端抛的是中文 Error，不转述服务端的 `login required`）、下一次 frpc 轮询后又停回该文案；页内旧凭据 401 / 包装器刷新成新凭据后 200；用新口令在真实表单里重新登录 → 遮罩收起、`#loginMsg`「已登录」，换稿件读正文与标注全部恢复 |
| 17 | Git 克隆：一开始（没有 Git 账户）`#gitClone` 必须 `hidden`；在真实「Git 登录（凭据）…」对话框里填假凭据（host 用 `example.invalid`）保存 → `cred-status.configured=true` → 克隆项**自动露出**（条件：已配账户 + 当前目录不是仓库）。点开后断 `#gcUrl` / `#gcBranch` / `#gcMsg` 齐全、`#gcWho` 里有刚登录的用户名；空地址点「开始克隆」→ 只出「请把远程仓库地址填上（https://…）」且 **Network 里没有任何 `/api/git/clone` 请求**；填 `file:///etc/git/x.git` → `#gcMsg` 以「克隆失败：仓库地址不合法」开头、那条请求回 400；填 `https://je-does-not-exist.invalid/books.git`（RFC 6761 保留 TLD，任何机器都必 DNS 失败，不依赖联网）→ 按钮一度变「克隆中…（仓库大会比较久）」并 disabled，`#gcMsg` 含「抓取远端失败」+「已撤销」（真 git 的 `Could not resolve host` 原文也在），失败后按钮恢复「开始克隆|false」、那条请求回 **502**；**Node 侧核对稿件根目录**：没有 `.git` 残留、目录条目与用例开始前一字不差；`GET /api/git/status` 仍 `isRepo:false`；走 UI「清除凭据」→ 克隆项收起（状态机另一半）。
  进度可见性也被钉住：file:// 被 400 挡下时进度区必须仍藏着（不许拿上一轮现场冒充本轮）；
  不可达远端失败后进度区仍可见，内容是「本轮克隆：抓取远端 ｜ 已用 N 秒 ｜ 上限 10 分 0 秒」+ 当前步骤 +
  「（git 未给百分比）」+ git 原话 + 输出尾巴（含 init 那句），进度条走 `gc-run` 那套「在动但不知道几成」样式；
  Network 侧断言 `/api/git/clone-status` 至少被请求 3 次（打开 / 基准 / 收尾），并用页内 `fetch` 复核状态是
  `active:false, done:true, phase:"抓取远端"`。
  同一条用例里还走一遍**提交身份**（Git 菜单「提交身份…」）：非法 email → 服务端 400 的文案落到 `#giMsg`
  且服务器内存里没留下身份；填好保存 → `cred-status` 里 `identitySet:true` + name / email 正确；
  重开对话框会回填；**只给 email** 保存 → `name` 自动回退成刚登录的账户名（`nameSource:"account"`），再重开时回填的
  就是补出来的那一份；两个都留空保存 → 身份被清除 |
| 18 | Git 远端操作进度 + 「服务器日志 / 诊断」面板：这条钉的是**远端操作有现场 + 诊断面板读的是真日志**。前半走真接口——菜单里有 `data-act="git-diag"` 这一项（在「推送 (push)…」之后），点开后面板三块齐全（`#dgActive` / `#dgRecent` / `#dgLog`，宽版 `modal-wide`）：没操作时第一块写「没有正在进行的 Git 操作」；用例 17 那次失败克隆进了 recent 表（种类「克隆」· 最后一步「抓取远端」· `origin` · `fmtDur` 用时 · 「失败（network）」）；日志区读的是 `/api/logs` 的真行，行首只有一个服务器本地时间戳（不会出现 `at` 与正文自带戳拼成「一行两个时间戳」）、自动滚到底；每 2 秒按 `since=<上次 latest>&limit=500` **增量**刷（Network 侧看游标只前进），`#dgAuto` 取消后不再打 `/api/logs`、这一屏停在原地，勾回来立刻补一轮；**关掉模态后轮询必须停**（`openModal` 的 `onClose`）。后半用页内 `fetch` 桩把一次 504 timeout 的 push 压成 2.5 秒（夹具目录不是仓库、真 push 走不到 `remoteGitRun`，5 分钟上限也不能真等；桩只拦 `/api/git/{remotes,status,op-status,push}`，其余放行）：点「推送」后按钮变「推送中…」并 disabled、`#opProg` 显示「正在推送 (push) ｜ 已用 1 分 20 秒 ｜ 上限 5 分 0 秒」+ `当前步骤：push` + git 最新一行 + 「已经 9 秒 没有新输出」的点破 + 输出尾巴只留 8 行；POST 回来后再读一次现场，显示「本轮推送 (push) ｜ 停在：push ｜ 已用 5 秒 ｜ 上限 5 分 0 秒 ｜ 失败（timeout）」与 git 原话，错误行按 `category` 追加「调大 `JUST_EDIT_GIT_REMOTE_TIMEOUT` / 确认容器能否访问该 host」那句指引，同一行标题镜像进 `#status`；桩自己计数断 `/api/git/push` 只发一次、`op-status` 至少「基准 + 轮询 + 收尾」三发、收尾后不再多打 |
| 19 | frp 徽标的鉴权缺口警示：页内给 `/api/frp/status` 挂一份「隧道已连」的快照桩（`setFrpcStatusStub` / `clearFrpcStatusStub`）→ `unprotected=true` 时顶栏徽标 class 带 `risk`（与 `ok` 叠加、`.frp-risk` 那块在 DOM 里有实际尺寸）、文案含「⚠ 隧道已开但未启用登录：/api/* 任何人可读可写」且原有的「frp 已连通 · 1 条代理」不被顶掉；`title` 里给修法（`-login` / `-password` 与两个环境变量）且**不含任何口令**；深浅两套主题下都读得清（文字 vs 底色对比度 ≥4.5，页内现算）；点徽标进详情弹窗（标题「frp 隧道状态」）里同样的警示与修法；`unprotected=false` 与「响应里根本没有 `unprotected` 字段 + 本地已登录」两种情形都退回普通态；撤桩后徽标回到 hidden |
| 20 | 全程 console error/warning 与未捕获异常累计为 0（400 / 401 / 405 / 409 / 502 这些响应只进浏览器网络日志，不产生 console 条目） |
| 21 | 稿件正文水位（乐观锁）：Node 侧直接改盘上的 `ch01.md`（= Obsidian 里改过，绕过接口）→ 页内点 `#btnSave` → 状态栏恰为「稿件在别处被改过，已阻止覆盖」，确认框三处文案（标题「稿件在别处被改过」/ 主按钮「载入服务器版本」/ 正文里 `#mcOverwrite`「仍要覆盖（顶掉服务器那版）」/ `.modal-cancel`「取消」）+ 正文里明说「没有写盘」，**断言盘上仍是外部那一份字节**（`assertSameText` 给「从第几个字符起不同」）。取消 → `#source` 一字未动、`#docTitle` 仍带 ` *`、盘上不动；再撞一次点「仍要覆盖」→ 状态栏匹配 `^已覆盖保存 \d+ 字节$`、盘上换成编辑器那一份、星号收回；再撞一次点「载入服务器版本」→ 必须先弹原生 confirm（Node 侧从 `Page.javascriptDialogOpening` 记账里确认弹过），选「取消」→ 状态栏「已保留本地未保存的改动（ch01.md）」、本地那份还在、星号还在、盘上不动，选「继续」→ `#source` 换成服务器那版 + 状态栏匹配 `^已加载 \d+ 条标注$`；最后连点两次「保存」→ 第二次不再 409、不弹确认框，Network 观察里这一轮 `GET /api/file` **0 次**、`POST` 两条都 200（水位是从保存响应的 `contentHash` 刷新的，不回头 GET） |
| 22 | 上传带水位：走真实入口 `#ddFileMenu button[data-act="upload"]` 开弹窗（`#upFile` / `#upDir` / `#upRename` / `#upOver` / `#upHash` / `#upMsg` 齐全、覆盖默认不勾）。说明行钉的是**自然形状**——只用 `DOM.setFileInputFiles` 挑一份盘上真文件、「目标子目录 / 另存文件名」都留空：什么都没挑时说明行必须为空（不许瞎猜一个目标吓唬用户）；挑了与当前稿件**同名**的文件就必须说话，没勾覆盖 →「没勾「覆盖」：目标位置上已有同名文件时服务器会拒绝这次上传，不会动它。」、勾上覆盖 →「目标是当前打开的稿件，会带上它的内容水位：服务器上的正文已经变过时，这次上传会被拦下，不会覆盖。」；换成**不同名**那份 → 必须点名那个新目标（`目标是 zz-e22-other-name.md：…不是当前打开的那篇稿件…`）；填了「另存文件名」→ 目标跟着换成改名后那一份（与发请求那一路同一个「另存名优先，否则用挑中的文件名」口径）。Node 侧先改盘（本地水位过期）→ 点「上传」→ `#upMsg` 以「已阻止覆盖：」开头并点名稿件、状态栏恰为「稿件在别处被改过，已阻止覆盖」、`/api/upload` 回 409、**盘上不动**；不勾覆盖再传同名 → 状态栏恰为「上传被拦下：目标位置已有同名文件（没勾覆盖）」、`#upMsg` 是另一句（含「同名文件存在时覆盖」、且不含「已阻止覆盖：」——两条 409 没互相接管）、盘上也不动；重新加载稿件后上传（两个字段照旧留空）→ 状态栏「已上传 ch01.md」、盘上换成上传那一份、弹窗自动关；紧接着点「保存」→「已保存 N 字节」且不弹确认框（上传响应里的 `contentHash` 已把本地水位刷新） |
| 23 | Git 单文件 diff 面板：夹具在稿件根临时 `git init` + 一次基线提交（`fixtures.gitInitRepo`；收尾 `removeGitDir` 删 `.git`，删前给整棵树去只读位——git 的松散对象是 0444，Windows 上不先去只读位删不动），再造出 `ch01.md`=M、`zz-e23-untracked.md`=??、删掉的 `unsafe.md`=D 三种状态。状态表三列表头恰为 状态/文件/差异，每行 `tr[data-diff-file]`（整行可点、`title` 里写着点这一行看 diff）+ `button.diff-btn`；点整行 → 标题 `diff · ch01.md`、`.modal` 带 `modal-wide`、`#dfScope` 以「口径：与上一次提交比对」起首、`#dfMeta` 匹配 `^diff \d+ 字节$`、`#dfStaged` 默认不勾、`#dfCopy` 是「复制 diff 文本」；上色四类 `diff-add`/`diff-del`/`diff-hunk`/`diff-meta` 各至少一行；**XSS**：改动那行写着 `<script>alert(1)</script>` 与 `<img src=x onerror=alert(1)>` → `#dfBody` 里 `script,img` 0 个、那一行的 `textContent` 含原文、那一行自己的 `innerHTML` 里是 `&lt;script&gt;` 而非真标签；**长行**：3220 字符那一行只让 `#dfBody` 横向滚（`scrollWidth > clientWidth`），整页不撑破（`documentElement.scrollWidth <= innerWidth`）；**复制**：`Browser.grantPermissions` 授 clipboard-read/write + `Input.dispatchMouseEvent` 真鼠标点 → 状态栏匹配 `^已复制 diff（\d+ 字符）$`、`#dfMsg` 清空、`clipboard.readText()` 读回来的就是 diff 原文；深浅两套主题下 `.diff-add` / `.diff-del` 的文字 vs 底色对比度都 ≥4.5（与用例 19 同一算法）；`git add` 之后再开面板 → 未暂存口径「diff 0 字节」+ `#dfNote`「与上一版没有差异」+ 正文区「（这里没有可显示的 diff 正文）」（两处分工，不重复说话），勾 `#dfStaged` → 口径换成「与暂存区比对」、URL 带 `&staged=1`，不勾时 URL 里干脆不带 `staged=`（也绝不带 `staged=0`）；未跟踪那份 → `#dfNote` 含「未跟踪」、正文全是新增行；被删掉那份 → `#dfMsg`「看不了 diff：服务器上找不到这个稿件文件」（接口那边是 404）、`#dfMeta`「读取失败」、状态栏「读取 diff 失败：unsafe.md」；右下角那颗是「关闭」，点完 `#modalRoot.innerHTML === ''` |

## JS 覆盖率（顺带产出）

跑完 23 条用例后会多出一张表：`static/js` 每个文件在**这轮真实操作**下被执行到的行占比，
数据来自 CDP 的 `Profiler.startPreciseCoverage` / `takePreciseCoverage`（不是 Coverage 域，
无头 page target 不认 `Coverage.enable`）。要点：

- **每条用例之后取一次**并累积：`Page.reload` 之后旧脚本实例会被丢掉，只在最后取一次会漏掉刷新前跑过的代码
  （曾经因此把 `editAnnotation` 算成未覆盖，app.js 少报十个点）。
- 行口径与 `jsunit/coverage.cjs` 一致：只统计有内容的行，空行不进分母；未覆盖行号写进
  `coverage-js-browser.json`（已 gitignore）。
- 若同目录下有 `coverage-js.json`（先跑 `build.ps1 -Target jstest` 就会生成），表里会多一列「合计」，
  算法是任一层执行到过即算覆盖（合并后 `markdown.js` 与 `annotations.js` 都是 100%）。
- 下限写在 `run.cjs` 顶部的 `JS_COV_FLOORS`（本机实测 app.js **86.83%** / annotations.js 93.58% / markdown.js 97.85%，
  下限取 **80 / 90 / 95**：登录遮罩、登录表单、带空格用户名、auth-status 问询、Blob 导出、`requireLoginNow`、
  下载名两条退路、Git 克隆的菜单条件与失败回滚这些以前点不到的路径把 app.js 抬到 76.87%（下限随之 64 → 70），
  远端操作的现场渲染（`opView` / `runGitOp` 的基准 + 轮询 + 收尾补读）与「服务器日志 / 诊断」面板
  再抬到 81.62%（下限随之 72 → 76）；
  用例 21 的正文水位三个出口（`reportSaveFailure` / `openManuscriptConflict` / `overwriteManuscript` /
  `reloadServerCopy`）、用例 22 的上传整块（`openUpload` / `uploadWatermark` / `syncUploadHashNote` 三条说明行 +
  两类 409 的文案）、用例 23 的 Git 状态表与整个 diff 面板（`gitStatusPanel` / `openFileDiff` / `showDiff` /
  `fail` / 复制 / `diffRowClass` / `buildDiffRows` / `diffRowsHtml` / `diffScopeText` / `diffSummaryText` /
  `diffErrText`）把 app.js 从 73.71% 抬到 86.83%（下限随之 76 → 80）；
  下限跟着抬才仍然有「用例被删掉就变红」的效力；
  annotations / markdown 的浏览器层没变化，不动）。不达标整条命令退出码非 0，CI 的 `e2e` job 会因此变红。
- app.js 剩下没覆盖的两百九十四行主要是：新建分支 / 切换分支 / 提交变更 / fetch / pull / push 那几个 git 弹窗、
  上一个·下一个稿件（`stepFile`）、新建稿件的 prompt 路径、标注读取失败与标注保存失败那两个 catch、
  水位形状非法（`400 invalid content hash`）那两条、diff 的 binary / truncated / 未知 target / 复制退路，
  外加两处刻意留着的：`attemptLogin` 的网络异常 catch（要传输层失败才走得到）与
  `filenameFromDisposition` 里「`filename=` 不带引号」那条正则（现代服务端不会这么发）。
  以前那两处「走不到」的登录代码 —— `requireLoginNow` 与 `exportAs` 的自拼文件名兜底 —— 现在都被用例 16 / 13④ 覆盖到了。

## 怎么加用例

在 `e2e/run.cjs` 里追加一段 `testCase(num, '标题', async function () { ... })` 就自动进队列（编号连续、按声明顺序跑）。可用的现成工具：

- `js(body)`：页内执行一段 **async 函数体**，`return` 值按 JSON 取回（`body` 里用字符串拼接，别写 `${}`，也别在 Node 侧用反引号套反引号）。
- `jsWait(body, timeoutMs, '人话描述')`：轮询到真值为止，超时抛「等待条件超时（Nms）: 描述」。
- `assert / assertEq / assertNear`：失败信息自带「期望 / 实际」。
- `planDialog({ accept, promptText })`：预定下一次 `prompt` / `confirm` 的应答（不预定就默认 accept + 空文本）。
- `loadDocViaUI(path)`、`ensurePreviewMode()`、`selectInPreview(段落序号, 起始比例, 字数)`、`expectSelBarShown()`、`selBarGeom()`、`cardSnapshot()`、`fetchAnnotations(path)`、`waitServerAnnotations(path, 判定, …)`、`clickCardButton(卡片选择器, 按钮文案)`、`reloadApp()`。
- 登录相关：`pageLoginState()`（一次性掏出遮罩 / `#loginMsg` / `#fileSelect` / 状态栏 / 包装器开关）、`waitLoginMask()`、`submitLoginForm(用户, 口令)`（派发 `submit`，回 `defaultPrevented`）、`loginThroughUI('阶段名')`（用的是当前 `activePass`）、`reloadBare()`（只刷新不登录，给登录用例用）、`loginSelfCheck(标签, 口令, 旧口令)`（Node 侧断登录开关 + 401 形状 + CORS）、`restartServerWithPassword(新口令)`（同端口重起服务并换口令）、`startRequestHeaderProbe()` / `stopRequestHeaderProbe()` / `netRequests(url)`（Network 域看实际发出去的请求头与状态码，只读不拦）。
- 下载名与落盘：`waitDownloadFile(真名, 超时, 已存在文件名)` 按 `path.parse().name` 认文件（中文 / 空格 / 分号都能对上，也躲开 Chrome 的 `xxx (1).json` 另存），配合 `Browser.downloadWillBegin` 事件用；轮询时会**跳过 `名字.crdownload`**（Chrome 写一半的中间态，
  写完才改名；本机慢的时候用例 13 就被它坑过一次），三处落盘等待也从 8s 放宽到 **20s**（只是等得久一点，
  文件名 / 内容 / 「没有导航」这些判定一点没放松）；用例 13 里的 `exportWithHeaderRewrite(mode, 稿件, 按钮, 期望名)` 会在 Response 阶段改写导出响应头（`drop` 剥掉 `Content-Disposition`、`ascii` 只留 ASCII 兜底名）再点按钮。
- 抓一闪而过的状态栏文案：`startStatusRecorder()` 挂 `#status` 的 MutationObserver，`waitStatusEntry('前缀')` 在变更记录里等，超时把整条记录打进失败信息（「已登录」「已导出 …」都会被后面的 `setStatus` 顶掉，事后读 `#status` 必然偶发漏）。带数字的文案没法前缀匹配，用 `waitStatusMatch(/^已覆盖保存 \d+ 字节$/)`。
- 稿件正文与水位（用例 21 / 22）：`readDocFile(rel)` / `writeDocFile(rel, 文本)` / `docAbs(rel)` 在 Node 侧直接读盘改盘（模拟 Obsidian 改稿，绕过接口）；`setSourceText(整段)` / `appendToSource(片段)` 在页内改 `#source` 并派发 `input`（markDirty 才认）；`loadDocAndWait(路径)` 见下面「已知注意点」；`modalTexts({键: 选择器})` 一次掏出弹窗标题 / 主按钮 / 取消 / 正文文案；长文字不等时用 `assertSameText(实际, 期望, 说明)`，失败信息给「长度 X vs Y、从第 N 个字符起不同」，把几千字正文整份打出来再被 clip 截掉等于没给信息。
- 文件框、剪贴板、真鼠标（用例 22 / 23）：`setFileInput('#upFile', [绝对路径])` 走 CDP `DOM.setFileInputFiles`（挑的是盘上真文件，multipart 也是真的；CDP 不保证派发 change，helper 补一次）；`grantClipboard()` 走 `Browser.grantPermissions`，权限名不被接受就记进观察记录；`trustedClick(选择器)` 走 `Input.dispatchMouseEvent`，给「需要用户激活」的动作（写剪贴板）。
- 颜色对比度（用例 19 / 23）：`contrastOf(选择器)` 页内现算 WCAG 对比度（与 `frpBadgeState` 同一套相对亮度算法）。
- Git 夹具（用例 23）：`fixtures.gitInitRepo(dir)` / `fixtures.gitRun(dir, args)` / `fixtures.removeGitDir(dir)`，都在 `fixtures.cjs`，走本机 PATH 里的真 git，身份写在这份临时仓库自己的配置里、不碰用户的全局 gitconfig。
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
- 用例之间有先后（3→4→5→6→7→8 共用同一条标注，9→10 共用编辑区，12 在 `concurrent.md` 上留的那 1 条外部标注是 13④ 落盘内容比对的前提，15 收尾的登录态是 16 的前置），单独跑某一条不支持。
  21 / 22 都在 `ch01.md` 上写来写去（断言落在盘上那一份字节），22 收尾时盘上是「上传那一份又被保存回去」的版本；23 会在稿件根临时 `git init`、把 `unsafe.md` 从盘上删掉、收尾删 `.git`。这三条都在最后，前面的用例不受影响 —— 往后加用例别依赖 `ch01.md` 的夹具原文。
- `loadDocViaUI` 等的是 `#docTitle` 变成目标路径，而 `loadFile` 在**中段**就把 title 写上了（正文与标注还在路上）。当前显示的本来就是同一篇稿件时它会当场返回，紧跟着写进 `#source` 的正文会被那次还没结束的 loadFile 顶回去（用例 21 第一次就是这么红的）。要立刻改正文就用 `loadDocAndWait`：它等的是 loadFile 收尾那句「已加载 N 条标注」。
- `planDialog` 排的是**跨用例**的队列：计划了却没弹出来的应答不会自己消失，会把后面用例真正要的那一次顶掉（用例 12 给 `loadFile` 预定的那条 `accept:true` 从来没弹过，把用例 21 的 `accept:false` 吃掉过一次）。runner 现在每条用例结束都清一次并记进观察记录；跑的输出里 confirm 也会写明这次答的是「继续」还是「取消」。要钉「该弹的没弹」，直接看 `dialogLog` 的条数（用例 21 就这么做）。
- 网络与下载事件比页内文案慢半拍：`Network.responseReceived` 回填 status、`Browser.downloadWillBegin` 推到 browser 端点，都可能晚于页内那句 `setStatus`。判「发了几条 / 各回什么状态码 / 下载了几次」之前先用 `waitNetSettled(片段, 条数)` 与 `waitDownloadBegin(下标)` 等一等（轮询 + 超时，判定本身一点没放松；用例 13 与 21 都各红过一次）。
- 复制 diff 那条：`grantClipboard()` 走 `Browser.grantPermissions(['clipboard-read','clipboard-write'])`，再用 `trustedClick`（`Input.dispatchMouseEvent`）真点一下。`Runtime.evaluate` 虽然带 `userGesture: true`，但剪贴板权限没授到就会走 `execCommand` 退路，那时候看不回「剪贴板里到底是什么」。用例 23 顺手用 `clipboard.readText()` 比对复制到的原文，读不回来就记观察、不判死。
- 用例 23 的 XSS 断言看的是「带载荷那一行自己的 `innerHTML`」，不是 `#dfBody.innerHTML.slice(0, 400)`：载荷在中间偏后，截出来的开头几行（`diff --git` / `index` / `---` / `+++`）本来就干净，第一跑就是这么误红的。
- 用例 23 的 Git 夹具也依赖本机 git（见用例 17 那条）。`fixtures.removeGitDir` 删 `.git` 前会先给整棵树去只读位——git 的松散对象文件是 0444，Windows 上不先去只读位就删不动。删完之后服务端的 `isGitRepo` 还是 true（那是启动时探的、只有 git 命令失败才会翻回去），但 23 是最后一条，没有后面的用例受影响。
- 登录态是**每一遍、每一次刷新之后**单独建立的：就绪阶段（用例循环之前）登录一次；用例 6 与 11 里的 `reloadApp()` 会重新走一遍遮罩登录；用例 15 用 `reloadBare()` 留在未登录态自己控制节奏。第二遍跑不依赖第一遍留下的任何东西（浏览器 profile 也是每遍新建的临时目录）。
- 导出下载的证据只有两条：`Browser.downloadWillBegin` 事件（文件名 / `blob:` URL）与临时下载目录里真的出现文件。两条都拿不到时才降级成「只断状态栏文案」并记进观察记录 —— 别把用例做成自证。认文件一律按 `path.parse(f).name`，中文 / 空格 / 分号才靠得住（`第一章 稿件.annotations.json` 与 `第一章 稿件.reviewed.md` 共享同一段主干，整名前缀匹配会互相认错）；同名文件已存在时 Chrome 会另存成 `xxx (1).json`，所以 `waitDownloadFile` 要传「点按钮之前目录里已有的文件名」。
- 导出 MD 的头注释里嵌了秒级 `time:` 水印，同一份稿件两次导出的字节不会一样（跨秒就不同），比对要先归一化；JSON 没有水印，按全等比。
- 夹具里有 `we;ird.md` 与 `第一章 稿件.md`：分号和中文在 Windows 文件名里都合法，专门用来钉「导出下载名」这条链路（服务端发 `filename="<ASCII 兜底>"` + `filename*=UTF-8''<真名>` 两份，前端优先取后者）。凡是断 `#fileSelect` 名单 / 数量的地方用 `fixtures.sortedPaths()`，别写死份数。
- 服务端现在只对导航请求发 `WWW-Authenticate`，所以页内 401 能正常回到 JS（见上面「401 的形状」）；`api()` 的 401 → `requireLoginNow()` 兜底由用例 16 的凭据轮换覆盖。要注意状态栏会被调用方的错误分支顶一下，断这种瞬时文案只能靠 `startStatusRecorder()` 的变更记录。
- CDP 字段命名在不同 Chrome 版本会变：`Fetch.requestPaused` 新版给 `responseStatusCode`（旧版 `responseCode`）、`responseHeaders` 新版是 `[{name,value}]` 数组（旧版是对象）、Response 阶段不带 `responseBody`（要另发一次 `Fetch.getResponseBody`）。改写响应头的地方（用例 13④）已经把这几种都兜住了。
- 用例 17 会**真的调用本机 git**（`git init` / `remote add` / `fetch`），所以稿件临时目录必须不是 git 仓库、且机器上有 `git`；
  不可达的远端用 RFC 6761 保留的 `.invalid` TLD，保证任何机器（含无网络 CI）都必 DNS 失败，不依赖联网也不烧配额。
  这条同时验证「失败撤销」：用例开始前 `fs.readdirSync(docsDir)` 记下目录，克隆失败后再比一次，必须一字不差且没有 `.git`。
  另外它会在跑测中途登录 / 清除 Git 账户（假凭据），结束后账户是清空状态，后面的用例别依赖它。
- 用例 16 会在跑测中途重起服务并换口令：全局 `activePass` 之后指向第二个口令，Node 侧自检、页内包装器 b64、`loginThroughUI` 都跟着它走，别让后面的用例挂在旧凭据上。收尾杀的是重起后的那个 PID。
- 「首屏就绪」和「选区 → 标注条」都用轮询 + 重放兜底；偶发的「标注条在第 2 次选区派发后才出现」会被记进观察记录，不影响判定。
