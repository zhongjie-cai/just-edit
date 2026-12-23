# 接口参考（API）

每条 REST 接口的入参、响应形状、下载头，以及统一的状态码与错误语义（用 curl 排错时基本只看这一份）。
怎么跑起来与配置见 [README.md](README.md)；设计取舍见 [DESIGN.md](DESIGN.md)；
这些接口被哪些测试覆盖见 [DEVELOP.md](DEVELOP.md)。
启用登录后，除 `/healthz` 与 `/api/auth-status` 之外每条都要带 `Authorization: Basic …`，见 README 的「登录」。

## 接口一览

`/healthz` 返回 `{"status":"ok","version":"…"}`（版本号取自 `main.go` 里的包级 `version`，构建脚本会用
`-ldflags "-X main.version=…"` 覆盖它，见 [DEVELOP.md](DEVELOP.md) 的「构建脚本」）。所有接口的错误响应统一是 `{"error":"…"}`
（`application/json; charset=utf-8`），细节见下面的「错误与状态码约定」。
启用登录后（见 [README.md](README.md) 的「登录」），下表里除 `/healthz` 与 `/api/auth-status` 之外每一条都要带
`Authorization: Basic …`，不带或带错一律 `401`，其它状态码语义不变。

| 方法 | 路径                              | 请求                                                           | 说明                                                                |
| ---- | --------------------------------- | -------------------------------------------------------------- | ------------------------------------------------------------------- |
| GET  | /healthz                          | —                                                              | 健康检查 / 版本号（免登录）                                         |
| GET  | /api/auth-status                  | —                                                              | `{"required":true\|false}`：前端据此决定弹不弹登录框（免登录、只回一个字段） |
| GET  | /api/files                        | —                                                              | 列出稿件（`.md/.markdown/.txt`，按 `Path` 升序）；以 `.` 开头的目录**整棵**不进遍历，解析到根外的符号链接也跳过；遍历出错时响应额外带 `warning` |
| GET  | /api/file?path=                   | —                                                              | 读取稿件正文（`text/markdown`），响应带内容水位头 `X-Content-Hash: <64 hex>`（正文的 SHA-256）；指向 `.just-edit/` → 400；404 不带该头 |
| POST | /api/file?path=                   | 原始 Markdown 文本（≤ 64 MiB，超出 413）；可带请求头 `If-Content-Hash: <64 hex>` | 保存正文：**同目录不重名临时文件** → `Sync` → `Chmod 0644` → `rename`，返回 `saved_bytes` + 新水位 `contentHash`；带的水位与盘上不符 → `409 "manuscript changed concurrently, reload first"`（不写盘、不建临时文件）；水位形状非法 → `400 "invalid content hash"`；不带该头 = 直接覆盖；稿件不存在时水位忽略 |
| GET  | /api/annotations?path=            | —                                                              | 读取全部标注，响应带 `savedAt` 水位                                 |
| POST | /api/annotations?path=            | `{"annotations":[…],"ifSavedAt":"…"}`                          | 整表覆盖：必须带 `annotations`，逐条校验，水位对不上 → 409          |
| POST | /api/annotations/add?path=        | 单条 Annotation JSON（可选 `"ifSavedAt":"…"`）                  | 新增单条；校验 `type`/`status`/`range` 与稿件存在，缺 `id` 服务端生成；带水位则对不上 → 409 |
| POST | /api/annotations/update?path=&id= | `{"type","author","note","status","range"}`（可只给一个），可选 `"ifSavedAt"` | 只改第一条命中，刷新 `updated_at`，返回改后整条；水位对不上 → 409    |
| POST | /api/annotations/delete?path=&id= | 可选 `{"ifSavedAt":"…"}`（空 body / 不带 body 照旧可用）        | 删除单条；非法 JSON → 400；水位对不上 → 409                          |
| GET  | /api/export/json?path=            | —                                                              | 下载 `<名>.annotations.json`                                        |
| GET  | /api/export/md?path=              | —                                                              | 下载 `<名>.reviewed.md`（正文 + 批注索引）                          |
| POST | /api/upload                       | `multipart/form-data`：`file` + `dir` + `rename` + `overwrite` +（可选）`ifContentHash` | 上传 `.md/.markdown/.txt/.json`；同名已存在且未覆盖 → `409 文件已存在: …`（这一条排在水位判定之前）；目标已存在且 `ifContentHash` 与盘上不符 → `409 "manuscript changed concurrently, reload first"`；形状非法 → `400 "invalid content hash"`；写盘同样是**临时文件 → rename**，失败不留半截、`Close` 失败回 500 `写入未落盘: …`；成功响应带新水位 `contentHash` |
| GET  | /api/git/status                   | —                                                              | 非仓库返回 `{"isRepo":false}`（此刻会轻量重探一次，见「Git 仓库状态」）；否则 `branch` / `changes` / `recent` |
| GET  | /api/git/diff?path=&staged=       | —（`staged=1` 切「与暂存区比对」，其它写法按 0）                | 单个稿件文件的 unified diff（只读，不进单飞锁、不加超时）；响应 `{ok,file,target,staged,untracked,binary,truncated,bytes,truncatedBytes,diff}`，详见「单文件 diff」 |
| GET  | /api/git/branches                 | —                                                              | 分支列表（非仓库返回 400）                                          |
| POST | /api/git/branch                   | `{"name","from","checkout"}`                                   | 新建分支（`from` 可空 = 当前 HEAD，`checkout` 可选立即切换）；与推送 / 克隆共用单飞锁，撞上 → `409 busy` |
| POST | /api/git/checkout                 | `{"name"}`                                                     | 切换分支（前端切换后会自动刷新文件列表）；同样吃单飞锁               |
| POST | /api/git/commit                   | `{"message","files":[...],"all":bool}`                         | 提交；`all=true` 或 `files` 为空时用 `git add -A`；`files` 逐条按 git pathspec 语法校验（以 `-` / `:` / `!` / `/` 开头、含 `.` / `..` 段、含换行或 NUL、超 1024 字节 → 400）；`add` + `commit` 是一次操作 |
| GET  | /api/git/cred-status              | —                                                              | 是否已加载凭据；只回显 `username` / `host` / `source`，绝不回显密码；另带 `identitySet` / `name` / `email` / `nameSource`（提交身份，不是秘密；`name` 是**真正会用的那一份**） |
| POST | /api/git/cred                     | `{"username","password","host"}`                               | 手动登录：凭据只存内存；`host` 留空 = 对所有 host 生效；任一项含 CR / LF / NUL → `400`（凭据协议按行传值） |
| POST | /api/git/cred-clear               | —                                                              | 清除内存中的凭据                                                    |
| POST | /api/git/ident                    | `{"name?","email"}`                                              | 设 / 清**提交身份**：`email` 必需，`name` 可省（用时补）；两者皆空 = 清除 |
| GET  | /api/git/remotes                  | —                                                              | 远端列表（URL 内嵌的账号 / 令牌已脱敏为 `***@`）                    |
| POST | /api/git/fetch                    | `{"remote","prune":bool}`                                      | `git fetch [--prune] <remote>`                                      |
| POST | /api/git/pull                     | `{"remote","branch","rebase":bool}`                            | `git pull [--rebase] <remote> [branch]`；成功后前端会重新加载稿件   |
| POST | /api/git/push                     | `{"remote","branch","setUpstream":bool}`                       | `git push [--set-upstream] <remote> [branch]`                       |
| POST | /api/git/ls-remote                | `{"remote"}`                                                   | 测试登录：返回远端分支列表，用于验证凭据可用                        |
| POST | /api/git/clone                    | `{"url","branch"?,"remote"?}`                                  | 把远程仓库克隆进**稿件根目录本身**（`.git` 直接在根目录下）；`remote` 默认 `origin`，`branch` 留空 = 远端默认分支 |
| GET  | /api/git/clone-status             | —                                                              | 克隆进度快照：`{active,done,attempt,phase,percent,line,log[],elapsedMs,sinceLineMs,timeoutMs,error}`；非仓库也照样 200 |
| GET  | /api/git/op-status                | —                                                              | 远端操作现场快照：`{active: null\|{kind,remote,branch,phase,line,log[],elapsedMs,sinceLineMs,timeoutMs,startedAt}, recent:[最多 20 条 {kind,remote,branch,startedAt,durationMs,phase,ok,status,category,brief}], cloneActive, cloneElapsedMs}`；只读、无参数、非仓库也 200；**不含仓库地址、不含凭据**；一次都没跑过也 200（`active:null`、`recent:[]`）。**克隆现场与远端操作现场是两份状态、两个接口**：上一行看克隆，这一行看 fetch / pull / push / ls-remote |
| GET  | /api/logs                         | `?since=<seq>`、`?limit=`（默认 400，夹到 ≤ 500）              | 最近服务器日志：`{lines:[{seq,at,text}],latest,level,kept}`；`since` 只回 `seq` 大于游标的行；`at` 是服务器**本地时间**（与 std log 行首戳同口径）；每行入库前过一次脱敏 |
| GET  | /api/frp/status                   | —                                                              | frp 隧道状态：进程 / 连线 / 代理 / 最近日志（不含 token）           |

### 错误与状态码约定

- **统一形状**：错误一律 `{"error":"…"}`；git 失败还多带一个 `category`。未注册的 `/api/...` 回
  `404 {"error":"unknown api endpoint"}`（`application/json`，照样带 CORS 三件套）。
  成功响应是 `{ok:true,output}`，失败响应是 `{error,category}` 两键（`category` 的取值含
  `busy` / `timeout`，另有两处 `error` 正文兜底，见下）。
  handler 里 panic 也不会把进程带走：中间件链上有一层 recover（`withAccessLog(withRecovery(withCORS(withAuth(mux))))`，
  recover 在访问日志内侧），客户端拿到 `500 {"error":"internal server error"}`（**不带** `category`，
  也不带 stack —— panic 值与调用栈只进服务器日志），访问日志照常记成「→ 500 ← 非 2xx」。
  已经写过头的响应不会被二次 `WriteHeader`；`http.ErrAbortHandler` 原样上抛，保留 `ServeMux` 掐连接的语义。
- **登录**：启用后缺 / 错凭据 → `401 {"error":"login required"}`。`WWW-Authenticate: Basic` 挑战只给**导航请求**
  （地址栏直接打开 `/api/…`），页内 `fetch` 只拿状态码 —— 带挑战的 401 会让 Chrome 去弹原生认证框，
  弹不出来时 fetch 永不返回。判定发生在所有 handler 之前，所以 401 时不会有半套状态、也不会执行任何 git / 磁盘写。
- **守卫顺序统一**：方法 → 是否 Git 仓库 → 参数。31 条接口全部有方法守卫（`GET /api/git/op-status` 与
  `GET /api/logs` 是 GET-only → `405 "GET only"`），误用方法在任何状态下都是 `405`，
  文案只有 `GET only` / `POST only` / `GET/POST only` 三种。条数与 `api_test.go` 里
  `len(apiPathsWant) != 31` 的断言同步；加一条接口要三处一起改：清单、条数断言、以及逐路径的可达性探针表
  （`len(probes)` 必须等于清单长度）。
- **克隆（`POST /api/git/clone`）的是仓库守卫反过来**：方法 → **已经是 Git 仓库 → 409** → 参数校验 →
  目录里已存在 `.git` 也 409（绝不覆盖别人的仓库）。地址只接受显式 `http(s)://`；`file://`、`ext::…`、`ssh://`、
  `git://`、scp 式 `git@host:path`、地址里带账号口令、含空白 / 引号 / `$` / 反斜杠 / `..`、以 `-` 开头的一律
  `400 "仓库地址不合法…"`。四步（`init` → `remote add` → `fetch` → `checkout`）里前三步失败会删掉刚建的 `.git`
  （现场回到克隆前），`checkout` 被 git 拒绝时（目录里有同名文件 → `would be overwritten` → `409 / conflict`）
  **保留** `.git`，让用户在 Git 菜单里继续处理。成功响应是 `{ok,branch,remote,isRepo,output}`；
  失败仍是 `{error,category}`，其中 `error` 前面拼了中文的步骤说明。
- **克隆进度与超时**：`GET /api/git/clone-status` 只读，返回内存里那一份克隆现场（`phase` 是中文步骤名，
  `percent` 为 `-1` 表示 git 这次没给百分比，`log` 是最近的输出尾巴、最多 12 条，`attempt` 是第几次克隆）；
  里面不含仓库地址、也不含 git 命令行细节。同一时刻只允许一个克隆：第二条 `POST /api/git/clone` → `409`。
  超过 `JUST_EDIT_GIT_CLONE_TIMEOUT`（默认 10 分钟，`0` = 不限）未结束 → `504`，`error` 里写明上限与怎么调；
  这份预算按**整次克隆**计（五步共用剩余时间），不是每步各一份；
  超时后的 `.git` 处置与同类失败一致（`checkout` 之前撤销、`checkout` 阶段保留）。
- **路径**：缺 `path` → `400 "missing ?path="`；越出 `-root` → `400 "path escapes root"`；
  指到 `.just-edit/` 或 `.git/`（含目录本身，以及 `./`、`../`、反斜杠、大小写各种写法）→ `400 "reserved path"`。
  越界分两层：字符串层（`resolve` 的 `Clean` + 前缀比）与**物理层**（根里一根指向根外的符号链接，
  字符串看着完全正常）。物理层也拦：从目标往上找最近一段能 `EvalSymlinks` 的路径，解析结果落在根外
  → 同一句 `400 "path escapes root"`。`/api/file` 读写、`/api/upload` 落点、以及 `POST /api/file` 写下的
  `<目标>.tmp` 都过这一道（只查 `abs` 查不出「预先放好的 `.tmp` 链子」）。
  `.git/config` 走保留目录这条：那里面可能有用户自己写进远端地址的 `user:token@`。
  解析不动（文件名不合法、权限读不动）**不算证据、不抢先定罪**：`path=C:/Windows/win.ini` 这类被拼进根内的
  怪写法仍旧 404。
- **大小**：`/api/file` 正文 > 64 MiB、`/api/upload` 整个请求体 > 32 MiB → `413`，且不写盘、不截断。
- **标注**：`type` ∈ `comment|highlight|insert|delete|replace`、`status` ∈ `open|resolved`、
  `range` 必须 `start >= 0 && end > start`，否则 `400`（整表覆盖时文案带条目下标 `annotations[i]: …`）。
  偏移是前端 JS 的 UTF-16 码元下标，服务端只做形状校验、**不**按字节比对正文。显式 `id` 重复 → `409 "duplicate id"`，
  留空则生成 `ann_<unixnano>`。标注文件读不动（手改坏 JSON 等）一律 `500 "annotations file unreadable: …"`，
  写操作绝不覆写、两个导出接口也绝不降级成「没有标注」（三处文案逐字相同），把文件修好即恢复。
   四个带 JSON body 的标注接口请求体一律经 `http.MaxBytesReader` 卡在 **8 MiB**，超限 `400
   "annotations request body too large (limit 8 MiB)"`（与 `/api/file`、`/api/upload` 的 `413` 区分：那两条量的是稿件正文与上传流）。
  `update` / `delete` 对从来没有标注文件的稿件返回 `404` 且不凭空创建；`delete` 只删第一条同 id
  （响应 `{ok,removed,count,savedAt}`），`update` 返回 `{ok,annotation,savedAt}`；
   `delete` 也会解析 body（只为读 `ifSavedAt`）：空 body / 不带 body 照旧可用，**非法 JSON → 400**。
  `savedAt` 是标注文件 mtime 的 **RFC3339Nano** 水位：**四个写接口（整表覆盖 / add / update / delete）都支持 `ifSavedAt`**，对不上 →
  `409 "annotations changed concurrently, reload first"`（前端处理：409 只提示重新加载、不覆盖本地编辑，
同时在侧栏标题挂出「标注未保存」，免得看着卡片还在就以为存上了；重新加载稿件后该提示自动收起）。
- **标注落盘名（`.just-edit/` 内部，不是 HTTP 契约，但影响你备份与手工修文件）**：
  `<可读转义（超过 64 字节按字符边界截断）>.<hash8>.annotations.json`，
  `hash8 = sha256(小写化的稿件相对路径) 前 4 字节的十六进制`。转义是百分号式：`/` → `%2F`，
  `< > : " \ | ? *`、`%`、空格与控制字符 → `%XX`，中文原样保留；第一段命中 Windows 保留名时转义首字节
  （`CON.md` → `%43ON.md.…`）。举例：`a/b.md` → `a%2Fb.md.5a05f1b2.annotations.json`，
  顶层 `a__b.md` → `a__b.md.00cdf0a5.annotations.json`。
  旧文件仍可读（新名不在就兜底读旧名并记一行日志），任何一次成功写盘都会落到新名并删掉旧文件。
  写盘本身走「同目录不重名临时文件 → rename」，进程被杀或磁盘满都不会留下半截 JSON。
- **正文水位（乐观锁）**：稿件正文用**内容哈希**当水位，标注用 **mtime** 当水位，两套彼此独立。
  `GET /api/file` 带 `X-Content-Hash: <64 hex>`；保存时带 `If-Content-Hash` 就会被比对：
  与盘上不符 → `409 "manuscript changed concurrently, reload first"`（不写盘、不建临时文件）；
  形状不是 64 位 hex → `400 "invalid content hash"`（在任何磁盘动作之前）；不带该头 → 直接覆盖；
  稿件不存在 → 忽略水位。比较大小写不敏感。成功响应里的 `contentHash` 是**写完之后盘上内容**的哈希，
  客户端应当拿它当下一轮水位（不必为拿水位再读一次）；只有「写完复核失败」那种兜底情形下它是空串，
  此时客户端要当作「水位未知」，下次保存不带比对。
  `/api/upload` 走表单字段 `ifContentHash`，语义相同，但「同名已存在且未勾选覆盖」的 `409 文件已存在: …`
  排在它前面 —— 两种 409 文案不同，客户端要分开提示。
  CORS 相应放行：`Access-Control-Allow-Headers` 含 `If-Content-Hash`，
  并且 `Access-Control-Expose-Headers: X-Content-Hash`（不放行的话跨源 fetch 根本读不到这个头）。
- **git 失败分类**：响应额外带 `category`，正文仍是脱敏 + 截断后的 git 输出。

| category | HTTP | 触发文案（大小写不敏感，节选） |
| -------- | ---- | ------------------------------ |
| `auth` | 401 | authentication failed / invalid credentials / could not read Username / Permission denied (publickey) / terminal prompts disabled |
| `network` | 502 | could not resolve host / failed to connect / connection refused / timed out / unable to access / the remote end hung up unexpectedly / RPC failed |
| `ref-missing` | 404 | does not exist / not a valid object name / unknown revision / did not match any file(s)… |
| `conflict` | 409 | already exists / non-fast-forward / rejected / cannot lock ref / would be overwritten / CONFLICT (content) / automatic merge failed |
| `identity` | 400 | Author identity unknown / Please tell me who you are / unable to auto-detect email address（容器里没配提交身份；`error` 前会拼一段中文指引，见下） |
| `usage` | 400 | nothing to commit / usage: / not a git repository / does not appear to be a git repository / no such remote |
| `unknown` | 500 | 其余一律保留 500 |
| `busy` | 409 | **不来自 git 文案**，是护栏直接给的结论：同一时刻只允许一个 Git 操作（远端操作之间互斥，且与克隆互斥）。`error` 里写清是谁在跑（`已经有一个推送 (push) 在跑（已用 12 秒）`）、为什么、以及去哪看现场 |
| `timeout` | 504 | **不来自 git 文案**，是护栏直接给的结论：一次远端操作跑满 `JUST_EDIT_GIT_REMOTE_TIMEOUT`（默认 5 分钟；`10m` / `90s` / `600` 裸秒数；`0` 或负数 = 不限）被**按进程组中止**。`error` 里带上限时长、怎么调，以及被中止前 git 的最后输出 |

  最后两行不参与文案匹配：状态码与 `category` 在护栏那一层就定好了（见「远端操作的三层护栏」），分类表不再介入；
  其余 git 失败仍旧照表走。
  认不出就落 `500 / unknown`，宁可多报也不误判；这张表就是对外契约的一部分（`git_test.go` 里有表驱动用例钉住，
  改它要同步 `api_test.go` 的契约用例与本节）。另外：凭据三接口与「是不是仓库」无关（非仓库也能设 / 看 / 清），
  `/api/git/status` 在非仓库下仍是 200 `{"isRepo":false}`。
- **`error` 不能是空串**：git 失败但 stderr / stdout 都为空时（被信号杀掉的典型），正文会补一句进程结果 —— 都以 `[git 没有输出任何信息]` 开头：远端操作补 `进程结果：<exec 的错误>`（如 `signal: killed`），
  其它 git 接口补 `退出细节见服务器日志里同一时刻的 [git] 行`。字段与状态码都不受影响。
- **提交身份**：`POST /api/git/ident` `{name?,email}` 设 / 清一次内存里的身份：`email` 必需（它决定归因，
  我们不替你猜），`name` 可省，回退顺序「登录账户名 → email 的 @ 前缀」，`nameSource` 会写明是
  `explicit` / `account` / `email-prefix`；只给 name 不给 email → `400 "只有 name 不够…"`；
  `name` 含换行 / 引号 / 尖括号 / 反斜杠或 >128 字节、`email` 不是恰好一个 @ 或含空白控制字符或 >254 字节 → 400。
  设过之后 `POST /api/git/commit` 会带上 `-c user.name=… -c user.email=…`（只作用于那一条命令，
  不写 `.git/config`、不写全局配置）；没设过则交给 git 原生行为，git 报身份缺失时响应是
  `400 / category:"identity"`，`error` 前拼一段中文指引（怎么在网页上填、怎么在服务器上配、容器里用
  `JUST_EDIT_GIT_NAME` / `JUST_EDIT_GIT_EMAIL`），后面照旧附 git 原话。
- **frpc**：`/api/frp/status` 的 `phase` 恒在 `off|bad-config|no-frpc|starting|connecting|connected|exited` 内
  （连 `startFrpc` 都没跑过的挂载也是 `off`），`proxies` / `readyProxies` / `recentLog` 永远是数组不会缺席；
  顶层恒带布尔 `unprotected`（= 配了隧道且登录没开，`/api/*` 无鉴权，见「frp 隧道状态接口」）；
  配了管理接口时 `admin` 恒定 8 个键 `url` `reachable` `httpStatus` `status` `reconnecting` `connections` `error` `note`，
  不可达时补零值，前端不必按存在性分支。一次进程生命周期里只拉一份 frpc（重复的启动请求会被忽略，见「frp 隧道」）。

## 远端操作的三层护栏（`fetch` / `pull` / `push` / `ls-remote`）

这四条远端操作外面套着三层护栏，为的是让「点了推送、页面什么都没发生、服务器日志也什么都没有」变得可诊断；
三层都在服务端，前端不需要配合：

- **单飞**：同一时刻只允许一个 Git 操作。**本地写操作也算在内** —— `commit`（`add` + `commit` 合成一次操作）、
  `checkout`、`branch`（建 + 可选切换合成一次）与远端操作、克隆互斥：两条 git 同时动同一个仓库会抢
  `.git/index.lock`（真实表现是一句看不懂的 `Unable to create '.git/index.lock': File exists`），
  `checkout` 还会在别人写稿件的同时换掉工作树。抢不到就 `409 {"error":"已经有一个…在跑（已用 …）…","category":"busy"}`，
  正文说清是谁在跑、已用多久、去哪看现场；反方向一样 —— 有远端操作在跑时 `POST /api/git/clone` 也是 `409`
  （那条走 `writeErr`，只有 `error`、不带 `category`）。本地操作不带硬超时（不联网），但同样进
  `GET /api/git/op-status` 的现场与最近结果，所以「刚才那次提交成没成」在网页上查得到。
- **硬超时**：`JUST_EDIT_GIT_REMOTE_TIMEOUT` 限制一次远端操作的总时长（默认 **5 分钟**；写法 `10m` / `90s` / `1h30m`
  / 裸秒数 `600`；`0` 或负数 = 不限制；认不出的写法警告一行后按默认）。到点**按进程组中止**（git 另起的
  `git-remote-http` / `git-lfs` 一起收，Windows 上没有 POSIX 进程组、只 Kill 直接子进程 `git.exe`），
  响应 `504 {"error":…,"category":"timeout"}`。与克隆的 `JUST_EDIT_GIT_CLONE_TIMEOUT`（默认 10 分钟）各算各的。
- **凭据的进程可见性（可选收紧）**：走 `credential.helper` 时，用户名 / 口令 / host 是挂在**这一条 git 的进程环境**里的，
  git 自己起的子进程都会继承 —— 包括仓库里的 hook（`pre-push`、`post-checkout`…）。触发它得先能往这个仓库的
  `.git/hooks` 里写东西（那种权限已经能读进程内存），所以**默认不禁用**：禁 hook 会连带废掉 git-lfs 的 `pre-push`。
  想在部署侧彻底断掉这条路，设 `JUST_EDIT_GIT_DISABLE_HOOKS=1`（`true` / `yes` / `on` 同义）：带凭据的命令一律加
  `-c core.hooksPath=<一个不存在的目录>`，实测（alpine 镜像 git 2.56）正常时 `pre-commit` 会跑、加这条后 hook 不跑
  且命令照常成功（`rc=0`、不报错）。不带凭据的命令不受影响。
- **低速看门狗**：自动给走网络的 git 命令加 `-c http.lowSpeedLimit=1024 -c http.lowSpeedTime=N`，
  N 来自 `JUST_EDIT_GIT_LOW_SPEED`（默认 **30 秒**；`0` = 关闭，这时只有硬超时兜底；填负数或认不出的值按默认 30 秒并警告一行）。
  看门狗与截止时间都只挂在真会走网络的命令上（判据是第一个真子命令：`fetch` / `pull` / `push` / `clone` /
  `ls-remote` 这类；`git status`、`git -c user.name=… commit` 不加）。
  看门狗触发时回 `502 / network`，正文是 git 原话（`fatal: unable to access …: Operation too slow. Less than 1024 bytes/sec transferred the last N seconds`）。

## 单文件 diff：`GET /api/git/diff`

只读接口，给「Git 改动文件」列表逐行看差异用。它**不进单飞锁**（不与远端操作 / 提交互相挡）、
不加硬超时（不走网络），也不在 `op-status` 的历史里留痕。

`GET /api/git/diff?path=<稿件相对路径>[&staged=1]`，守卫顺序：方法 → 是否 Git 仓库 → 参数。

成功 `200`，恰好十个字段：

```json
{"ok":true,"file":"ch01.md","target":"HEAD","staged":false,"untracked":false,
 "binary":false,"truncated":false,"bytes":0,"truncatedBytes":0,"diff":""}
```

| 字段 | 含义 |
| ---- | ---- |
| `file` | 纯稿件相对路径（`\` 与多余空白已归一），永不拼 `:HEAD` / `:INDEX` |
| `target` | `HEAD` = 工作区 vs 上一次提交（缺省口径）；`INDEX` = vs 暂存区（`staged=1`）。未跟踪文件也回 `HEAD` |
| `staged` | 与 `target` 一致：`true` ⇔ `INDEX`。`staged` 只认 `1`，其它写法（缺省 / `0` / 空 / `yes`）按 `false` |
| `untracked` | porcelain 里是 `??` 的文件为 `true`，此时 diff 由服务端拼（`--- /dev/null` / `+++ b/<path>` / `@@ -0,0 +1,N @@`，末尾无换行按 git 写法补 `\ No newline at end of file` 且这半行计入 N；空文件只给两个文件头） |
| `binary` | 内容含 NUL → `true`，此时 `diff` 恒为 `""`，`bytes` 是给不了的那份内容的真实字节数 |
| `truncated` / `bytes` / `truncatedBytes` | diff 超过 `200 KiB`（`maxGitDiffBytes`）按字节截断：保留**头部**，截断点退到 UTF-8 字符边界；`bytes` 是脱敏后、截断**前**的字节数，`truncatedBytes` 是被丢掉的字节数（没截断时恒为 0） |
| `diff` | unified diff 文本；无改动 = `""`（仍 200）。已按 `redactCred` 脱敏（`https://user:token@` → `https://***@`） |

错误分支（都用现成文案，不新造句子）：非 GET → `405 "GET only"`；非仓库 → `400 "当前稿件目录不是 Git 仓库"`；
缺 / 只含空白的 path → `400 "missing ?path="`；穿越出根 → `400 "path escapes root"`；
`.just-edit/`、`.git/` 任意写法 → `400 "reserved path"`；根外符号链接 → `400 "path escapes root"`；
git pathspec magic（`:(exclude)…`、`!x`、以 `-` 或 `/` 开头、含 CR/LF/NUL、超 1024 B）→
`400 "文件路径不合法（…）：<path>"`；稿件不在盘上 → `404 "manuscript not found"`；
git 自身失败 → 走上面的分类表（`{"error","category"}`）。
交给 git 的 pathspec 一律带 `:(literal)` 前缀，`?path=*.md` 只会拿到这一个名字的稿件，不会把全仓库的 diff 捞出来。

## 现场与日志接口：`GET /api/git/op-status`、`GET /api/logs`

两个都是只读、无副作用、非 GET → `405 "GET only"`；启用登录时同样要带 `Authorization: Basic …`。

`GET /api/git/op-status`（无参数，非仓库也 200）返回远端操作的现场与最近结果，**不含仓库地址、不含凭据**
（`remote` 只是远端名，如 `origin`）：

```json
{
  "active": {
    "kind": "push", "remote": "origin", "branch": "main",
    "phase": "push", "line": "Receiving objects: 42%",
    "log": ["…最近 12 行输出，最后一行也进 line…"],
    "elapsedMs": 15234, "sinceLineMs": 8123, "timeoutMs": 300000,
    "startedAt": "2026-12-19T15:20:00+08:00"
  },
  "recent": [
    {"kind": "pull", "remote": "origin", "branch": "main",
     "startedAt": "2026-12-19T15:10:00+08:00", "durationMs": 4211, "phase": "pull",
     "ok": false, "status": 504, "category": "timeout", "brief": "…被中止前 git 的最后一行（脱敏 + 压成一行）…"}
  ],
  "cloneActive": false,
  "cloneElapsedMs": 0
}
```

- 一次都没跑过也 200：`active` 是 `null`、`recent` 是 `[]`（不是缺字段）。
- `phase` 是当前这一步的名字（一开始就是操作种类，如 `push`），`log` 是最近的输出尾巴、**最多 12 条**（`line` = 最后一行），
  `elapsedMs` / `sinceLineMs` = 已用 / 距今多久没新输出，`timeoutMs` = **这次生效的上限**（`0` = 不限，不是「没配」）。
- `recent` 封顶 **20 条**（`remoteHistSize`），成功与失败都记，**也含克隆的结果**（`kind:"clone"`）；
  `brief` 是脱敏后压成一行的输出尾巴，git 什么都没输出时是 `（无输出）`。
- `cloneActive` 恒在；`cloneElapsedMs` 只在克隆真的在跑时出现。克隆的进度细节不在这份里 ——
  **克隆现场在 `/api/git/clone-status`，远端操作现场在这里，两份状态、两个接口**，各自独立轮询。

`GET /api/logs` 返回内存环形缓冲里的最近服务器日志（来源就是 std log 的输出：`[boot] [git] [http] [auth] [api] [frp]`
这些标签行、以及 frpc 转发过来的行）：

```json
{
  "lines": [{"seq": 42, "at": "2026-12-19 15:20:01.482", "text": "[git] push 开始：remote=origin 分支=main …"}],
  "latest": 42,
  "level": "info",
  "kept": 400
}
```

- `?since=<seq>`：只回 `seq` **大于**游标的行；下一次把响应里的 `latest` 带回去就是增量轮询。负数按 `0`（= 全部）。
- `?limit=`：最多回多少行，**默认取环形缓冲大小 400**（`logRingSize`），**夹到 ≤ 500**；非正数或认不出按默认。
  超限时保留**最新**的 N 行（截尾不截头）。
- `kept` = 缓冲大小（**400** 行），`level` = 当前日志级别名（`quiet|error|info|debug`）。
- `at` 用服务器**本地时间**，格式 `2006-01-02 15:04:05.000`，与 std log 行首时间戳同口径（一行不会出现两个时区）。
- 每一行入库前过一次脱敏：URL 里的 `user:token@` 一律抹成 `***@`，令牌不会顺着这个接口漏出去。
- 空缓冲也是 200：`{"lines":[],"latest":0,"level":"…","kept":400}`。

## frp 隧道状态接口 `GET /api/frp/status`


`GET /api/frp/status`（无参数）返回：

```json
{
  "ok": true,
  "unprotected": true,
  "frpc": {
    "enabled": true,
    "phase": "connected",
    "note": "已连上 frps",
    "guard": "pdeathsig",
    "configPath": "/etc/frp/frpc.toml",
    "binPath": "/usr/bin/frpc",
    "running": true,
    "pid": 42,
    "connected": true,
    "runID": "20261214T080000Z-1234",
    "proxies": ["hermes-webui"],
    "readyProxies": ["hermes-webui"],
    "lastError": "… connect to server error: dial tcp 1.2.3.4:7000 …",
    "startedAt": "2026-12-14T08:00:00Z",
    "uptimeSeconds": 123,
    "recentLog": [
      "2026-12-14 16:00:00.000 [I] [client/service.go:312] try to connect to server..."
    ]
  },
  "admin": {
    "url": "http://127.0.0.1:7500/api/status",
    "reachable": true,
    "status": "",
    "connections": []
  }
}
```

`phase` 取值：`off`（未配置）/ `bad-config` / `no-frpc` / `starting` / `connecting` / `connected` / `exited`。
`guard` 是退出兜底方式：`pdeathsig` = 已给 frpc 设了 `PR_SET_PDEATHSIG`（Linux，主进程被 `kill -9` 也会被收，见上一节），
`signals-only` = 只靠信号收（Windows / macOS）。
顶层的 `unprotected` 恒为布尔：`true` = 「配了 frpc 隧道」且「登录未启用」，也就是 `/api/*` 完全没有鉴权
（口径 = `frpc.enabled && !authEnabled`，与启动日志里那两句 `[boot] 警告` 同一件事；`bad-config` / `no-frpc` / `exited`
这些「配了但没连上」的相位也算 `true`，因为配置随时可能被修好并连上）。前端只在隧道 `connected` 或 `running` 时
把顶栏徽标切进警示态（`.frp-status.risk`），文案 `隧道已开但未启用登录：/api/* 任何人可读可写`，
修法（`-login` / `-password` 或 `JUST_EDIT_LOGIN_USER` / `JUST_EDIT_LOGIN_PASS`）写在徽标 title 与详情弹窗里；
登录一开，这个字段回 `false`，警示自动收起。这个字段只说「有没有鉴权」，不下发用户名或口令。
前端每 6 秒轮询一次（标签页在后台时不轮询）；顶栏徽标显示 `frp 已连通 · N 条代理` / `frp 未连通` /
`frp 已退出` / `frp 未安装` / `frp 配置无效`，点它可以看完整详情与最近 25 行 frpc 日志。

连线判定的依据是 frpc 自己的日志行（`login to server success`、`proxy added: [...]`、
`[...] start proxy success`、`connect to server error`），按 frpc 0.7x 的输出格式实现。
若 frpc 配置里带 `webServer.addr` / `webServer.port`（旧版叫 `adminAddr` / `adminPort`），状态里会多出
`admin`：本服务会去调 frpc 自身的 `GET /api/status`。frpc 0.7x 的该接口只返回 `{}`，所以 `status` 为空、
连线仍以日志判断为准；较老的 frpc 才会给出 per-proxy 的 `lastErr` / 流量。
