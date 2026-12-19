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
| GET  | /api/files                        | —                                                              | 列出稿件；遍历出错时响应额外带 `warning`                            |
| GET  | /api/file?path=                   | —                                                              | 读取稿件正文（`text/markdown`）；指向 `.just-edit/` → 400           |
| POST | /api/file?path=                   | 原始 Markdown 文本（≤ 64 MiB，超出 413）                       | 保存正文：先写 `.tmp` 再 `rename`，返回 `saved_bytes`               |
| GET  | /api/annotations?path=            | —                                                              | 读取全部标注，响应带 `savedAt` 水位                                 |
| POST | /api/annotations?path=            | `{"annotations":[…],"ifSavedAt":"…"}`                          | 整表覆盖：必须带 `annotations`，逐条校验，水位对不上 → 409          |
| POST | /api/annotations/add?path=        | 单条 Annotation JSON                                           | 新增单条；校验 `type`/`status`/`range` 与稿件存在，缺 `id` 服务端生成 |
| POST | /api/annotations/update?path=&id= | `{"type","author","note","status","range"}`（可只给一个）      | 只改第一条命中，刷新 `updated_at`，返回改后整条                     |
| POST | /api/annotations/delete?path=&id= | —                                                              | 删除单条                                                            |
| GET  | /api/export/json?path=            | —                                                              | 下载 `<名>.annotations.json`                                        |
| GET  | /api/export/md?path=              | —                                                              | 下载 `<名>.reviewed.md`（正文 + 批注索引）                          |
| POST | /api/upload                       | `multipart/form-data`：`file` + `dir` + `rename` + `overwrite` | 上传 `.md/.markdown/.txt/.json`；同名已存在且未覆盖 → 409           |
| GET  | /api/git/status                   | —                                                              | 非仓库返回 `{"isRepo":false}`；否则 `branch` / `changes` / `recent` |
| GET  | /api/git/branches                 | —                                                              | 分支列表（非仓库返回 400）                                          |
| POST | /api/git/branch                   | `{"name","from","checkout"}`                                   | 新建分支（`from` 可空 = 当前 HEAD，`checkout` 可选立即切换）        |
| POST | /api/git/checkout                 | `{"name"}`                                                     | 切换分支（前端切换后会自动刷新文件列表）                            |
| POST | /api/git/commit                   | `{"message","files":[...],"all":bool}`                         | 提交；`all=true` 或 `files` 为空时用 `git add -A`                   |
| GET  | /api/git/cred-status              | —                                                              | 是否已加载凭据；只回显 `username` / `host` / `source`，绝不回显密码；另带 `identitySet` / `name` / `email` / `nameSource`（提交身份，不是秘密；`name` 是**真正会用的那一份**） |
| POST | /api/git/cred                     | `{"username","password","host"}`                               | 手动登录：凭据只存内存；`host` 留空 = 对所有 host 生效              |
| POST | /api/git/cred-clear               | —                                                              | 清除内存中的凭据                                                    |
| POST | /api/git/ident                    | `{"name?","email"}`                                              | 设 / 清**提交身份**：`email` 必需，`name` 可省（用时补）；两者皆空 = 清除 |
| GET  | /api/git/remotes                  | —                                                              | 远端列表（URL 内嵌的账号 / 令牌已脱敏为 `***@`）                    |
| POST | /api/git/fetch                    | `{"remote","prune":bool}`                                      | `git fetch [--prune] <remote>`                                      |
| POST | /api/git/pull                     | `{"remote","branch","rebase":bool}`                            | `git pull [--rebase] <remote> [branch]`；成功后前端会重新加载稿件   |
| POST | /api/git/push                     | `{"remote","branch","setUpstream":bool}`                       | `git push [--set-upstream] <remote> [branch]`                       |
| POST | /api/git/ls-remote                | `{"remote"}`                                                   | 测试登录：返回远端分支列表，用于验证凭据可用                        |
| POST | /api/git/clone                    | `{"url","branch"?,"remote"?}`                                  | 把远程仓库克隆进**稿件根目录本身**（`.git` 直接在根目录下）；`remote` 默认 `origin`，`branch` 留空 = 远端默认分支 |
| GET  | /api/git/clone-status             | —                                                              | 克隆进度快照：`{active,done,attempt,phase,percent,line,log[],elapsedMs,sinceLineMs,timeoutMs,error}`；非仓库也照样 200 |
| GET  | /api/frp/status                   | —                                                              | frp 隧道状态：进程 / 连线 / 代理 / 最近日志（不含 token）           |

### 错误与状态码约定

- **统一形状**：错误一律 `{"error":"…"}`；git 失败还多带一个 `category`。未注册的 `/api/...` 不再掉进
  静态兜底，而是 `404 {"error":"unknown api endpoint"}`（`application/json`，照样带 CORS 三件套）。
- **登录**：启用后缺 / 错凭据 → `401 {"error":"login required"}`。`WWW-Authenticate: Basic` 挑战只给**导航请求**
  （地址栏直接打开 `/api/…`），页内 `fetch` 只拿状态码 —— 带挑战的 401 会让 Chrome 去弹原生认证框，
  弹不出来时 fetch 永不返回。判定发生在所有 handler 之前，所以 401 时不会有半套状态、也不会执行任何 git / 磁盘写。
- **守卫顺序统一**：方法 → 是否 Git 仓库 → 参数。28 条接口全部有方法守卫，误用方法在任何状态下都是 `405`，
  文案只有 `GET only` / `POST only` / `GET/POST only` 三种。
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
  指到 `.just-edit/`（含目录本身，以及 `./`、`../`、反斜杠、大小写各种写法）→ `400 "reserved path"`。
- **大小**：`/api/file` 正文 > 64 MiB、`/api/upload` 整个请求体 > 32 MiB → `413`，且不写盘、不截断。
- **标注**：`type` ∈ `comment|highlight|insert|delete|replace`、`status` ∈ `open|resolved`、
  `range` 必须 `start >= 0 && end > start`，否则 `400`（整表覆盖时文案带条目下标 `annotations[i]: …`）。
  偏移是前端 JS 的 UTF-16 码元下标，服务端只做形状校验、**不**按字节比对正文。显式 `id` 重复 → `409 "duplicate id"`，
  留空则生成 `ann_<unixnano>`。标注文件读不动（手改坏 JSON 等）一律 `500 "annotations file unreadable: …"`，
  写操作绝不覆写、两个导出接口也绝不降级成「没有标注」（三处文案逐字相同），把文件修好即恢复。
  `update` / `delete` 对从来没有标注文件的稿件返回 `404` 且不凭空创建；`delete` 只删第一条同 id
  （响应 `{ok,removed,count,savedAt}`），`update` 返回 `{ok,annotation,savedAt}`。
  `savedAt` 是标注文件 mtime 的 **RFC3339Nano** 水位：写请求可带 `ifSavedAt`，对不上 →
  `409 "annotations changed concurrently, reload first"`（前端已接上：409 只提示重新加载、不覆盖本地编辑，
同时在侧栏标题挂出「标注未保存」，免得看着卡片还在就以为存上了；重新加载稿件后该提示自动收起）。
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

  认不出就落 `500 / unknown`，宁可多报也不误判；这张表就是对外契约的一部分（`git_test.go` 里有表驱动用例钉住，
  改它要同步 `api_test.go` 的契约用例与本节）。另外：凭据三接口与「是不是仓库」无关（非仓库也能设 / 看 / 清），
  `/api/git/status` 在非仓库下仍是 200 `{"isRepo":false}`。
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
  配了管理接口时 `admin` 恒定 8 个键 `url` `reachable` `httpStatus` `status` `reconnecting` `connections` `error` `note`，
  不可达时补零值，前端不必按存在性分支。一次进程生命周期里只拉一份 frpc（重复的启动请求会被忽略，见「frp 隧道」）。

## frp 隧道状态接口 `GET /api/frp/status`


`GET /api/frp/status`（无参数）返回：

```json
{
  "ok": true,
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
前端每 6 秒轮询一次（标签页在后台时不轮询）；顶栏徽标显示 `frp 已连通 · N 条代理` / `frp 未连通` /
`frp 已退出` / `frp 未安装` / `frp 配置无效`，点它可以看完整详情与最近 25 行 frpc 日志。

连线判定的依据是 frpc 自己的日志行（`login to server success`、`proxy added: [...]`、
`[...] start proxy success`、`connect to server error`），按 frpc 0.7x 的输出格式实现。
若 frpc 配置里带 `webServer.addr` / `webServer.port`（旧版叫 `adminAddr` / `adminPort`），状态里会多出
`admin`：本服务会去调 frpc 自身的 `GET /api/status`。frpc 0.7x 的该接口只返回 `{}`，所以 `status` 为空、
连线仍以日志判断为准；较老的 frpc 才会给出 per-proxy 的 `lastErr` / 流量。
