# just-edit

[![CI](https://github.com/zhongjie-cai/just-edit/actions/workflows/ci.yaml/badge.svg)](https://github.com/zhongjie-cai/just-edit/actions/workflows/ci.yaml)
[![Coverage Status](https://coveralls.io/repos/github/zhongjie-cai/just-edit/badge.svg?branch=main)](https://coveralls.io/github/zhongjie-cai/just-edit?branch=main)
![Go 覆盖率](https://img.shields.io/badge/Go%20coverage-100.0%25-brightgreen)
![JS 覆盖率](https://img.shields.io/badge/JS%20coverage-75.6%25-yellowgreen)

面向长篇书稿的 Web 在线编辑与审阅工具。单二进制 Go HTTP 服务（仅用标准库，零第三方依赖），
前端静态资源通过 `//go:embed static` 打进二进制，**运行时不需要携带 `static/`**。
提供文件读写、审阅标注、上传、导出与 Git 版本管理的 REST 接口，
适合放在远端做在线改稿 / 协作审阅。

## 文档怎么分

- **README（这份）**：功能一览、怎么跑起来与配置、容器部署、登录、安全边界、接口与状态码、CI 与覆盖率徽章。
- **[DESIGN.md](DESIGN.md)**：界面与机制的设计取舍（标注怎么点、偏移定位、Markdown 子集与链接分类、主题配色、Git 凭据流转、frp 实现细节）。
- **[DEVELOP.md](DEVELOP.md)**：开发向内容（测试五层、覆盖率怎么生成与卡线、徽章守护、构建脚本目标、目录结构）。

## 功能

- 加载稿件：递归列出稿件根目录（`-root`）下的 `.md/.markdown/.txt`（跳过文件名以 `.` 开头的条目，按路径排序），
  下拉加载，前端渲染成类 Word 正文。
- 登录（可选）：提供用户名与口令（参数 `-login` / `-password`，或环境变量 `JUST_EDIT_LOGIN_USER` / `JUST_EDIT_LOGIN_PASS`），
  打开主界面就会先弹登录框；没登录时所有 `/api/*` 一律 401，任何稿件内容都拿不到，界面也是死的。
  实现是 HTTP Basic，见「登录」。
- 稿件间跳转：预览区里指向另一篇稿件的**相对链接**（`[第二章](ch02.md)`、`[回目录](../index.md)`）
  就地打开那篇稿件，不会跳去 HTTP 服务的根路径；下拉框左右还有「上一个 / 下一个」按钮，
  按列表顺序在稿件之间跳，见 [DESIGN.md](DESIGN.md) 的「预览里的链接与稿件跳转」。
- 编辑 / 预览：一键切换；`Ctrl+S` 原子保存（先写 `.tmp` 再 `rename`）。有未保存改动时标题显示 `路径 *`，
  离开页面前浏览器会提醒。
- 查找替换：`Ctrl+F` 面板（打开时自动切到编辑态），支持 查找下一个 / 替换 / 全部替换。
- 界面主题：顶栏「主题」下拉可切 跟随系统 / 浅色 / 深色，选择记在浏览器 `localStorage`，刷新后保持；
  选「跟随系统」时会随系统深浅即时切换，见 [DESIGN.md](DESIGN.md) 的「界面主题与配色」。旁边的「菜单透明度」滑块调标注条的半透明程度，同样记住。
- 审阅标注：在预览区选中文字，按 批注 / 高亮 / 增补建议 / 删除标记 / 替换 五类打标注；
  选中的同时选区下方浮出一条横排标注条（五个类型关键字），点一下就直接落标注，位置跟着选区走且不盖住选中的文字；
  选区之后就算丢了也不影响落点，见 [DESIGN.md](DESIGN.md) 的「标注怎么点最省事（含触摸屏）」。
  审阅人取顶栏输入框（默认 `me`；已登录 Git 时会自动填成 Git 用户名），会写入标注的 `author` 字段；
  右侧面板每条标注可 定位 / 修改 / 标记解决 / 重新打开 / 删除，点击正文中的标注可定位到右侧卡片；
  标注持久化到 `.just-edit/`，重新打开自动还原高亮。
- 新建 / 上传稿件：弹窗新建稿件（可带子目录路径，缺扩展名自动补 `.md`，写入 `# 文件名` 骨架）；
  把本地 `.md/.markdown/.txt/.json` 上传到指定子目录，支持重命名与同名覆盖（同名已存在且未勾选覆盖返回 409）。
- 一键导出：导出 JSON（含偏移、原文、批注、状态）或导出 MD（正文 + 末尾审阅批注索引，
  开头插一行 `<!-- just-edit export | file | time -->` 便于溯源）。
- Git 版本管理：当 `-root` 位于某个 git 工作树内时（含工作树的子目录，且 PATH 里能找到 `git`），
  可在网页上 查看仓库状态（当前分支 / 改动清单 / 最近 5 条提交）、新建分支（可指定基点、可选立即切换）、
  切换分支、提交变更（可 `git add -A` 全部改动或按文件勾选）。
  对应 `/api/git/*`，通过 `exec.Command` 调系统 `git`（不经 shell），分支名做白名单校验。
- Git 登录与远端操作：「Git ▾ → Git 登录（凭据）…」手动填 用户名 + 密码 / Personal Access Token
  （可限定 host），随后即可在网页上 抓取 / 拉取 / 推送（`fetch` / `pull [--rebase]` / `push [-u]`），
  并用「测试登录」（`git ls-remote`）验证凭据是否可用。凭据只在服务器内存里、绝不落盘，
  机制与限制见下文「Git 登录与凭据」。
- frp 隧道（可选）：`-frpc-config` / `JUST_EDIT_FRPC_CONFIG` 指定 frpc 配置文件后，启动时自动拉起
  `frpc -c <配置>`，并在后台验证有没有连上 frps；顶栏常驻状态徽标，`GET /api/frp/status`
  持续给出连线状态与最近日志；just-edit 退出时会把 frpc 一起收掉（Linux 上连 `kill -9` 也收，
  见下文「frp 隧道（可选）」）。

## 环境要求

Go 1.27 及以上（`go.mod` 声明 `go 1.27.1` + `toolchain go1.27.4`）。
Git 功能需要运行环境里存在 `git` 可执行文件；不需要时可以不装，服务照常工作。
frp 隧道同理：没装 `frpc` 也不会影响服务，只是隧道起不来并把原因写进状态（见「frp 隧道（可选）」）。

## 运行

```bash
# 本地预览（指向你的稿件目录）
go run . -root /path/to/books -addr :8080
# 浏览器打开 http://localhost:8080

# 编译部署
go build -o just-edit .
./just-edit -root /srv/books -addr 0.0.0.0:8080
```

配置有三个来源，**优先级：命令行参数 > 环境变量 > 默认值**（`-h` 会把当前生效的默认值直接打印出来，
唯一的例外是 `-password`：它的默认值刻意留空，免得 `just-edit -h` 把环境变量里的口令打印出来）：

| 参数           | 对应环境变量            | 默认值  | 说明                                      |
| -------------- | ----------------------- | ------- | ----------------------------------------- |
| `-root`        | `JUST_EDIT_ROOT`        | `.`     | 稿件根目录：所有读写都被限制在该目录内    |
| `-addr`        | `JUST_EDIT_ADDR`        | `:8080` | 监听地址，如 `:8080` 或 `0.0.0.0:8080`    |
| `-frpc-config` | `JUST_EDIT_FRPC_CONFIG` | 空      | frpc 配置文件路径；留空 = 不启用 frp 隧道 |
| `-login`       | `JUST_EDIT_LOGIN_USER`  | 空      | 登录用户名                                |
| `-password`    | `JUST_EDIT_LOGIN_PASS`  | 空      | 登录口令；与用户名**都非空**才启用登录，见「登录」 |

```bash
# 只用环境变量
JUST_EDIT_ROOT=/srv/books JUST_EDIT_ADDR=0.0.0.0:8080 ./just-edit

# 参数会覆盖环境变量（这里 root 来自环境变量，addr 来自参数）
JUST_EDIT_ROOT=/srv/books ./just-edit -addr :9090

# 登录也可以用参数；长期部署建议还是走环境变量（参数会进 shell 历史与进程列表）
./just-edit -root /srv/books -login 编辑 -password 'p@ss 词'
```

环境变量为空或只有空白视为"未设置"，于是落到默认值。启动日志的第一行会写清每项配置的来源，便于排查：

```
config: root=/srv/books (env JUST_EDIT_ROOT), addr=:9090 (flag), frpcConfig=/etc/frp/frpc.toml (flag)
login required (HTTP Basic, user=编辑, 用户名来自 flag, 口令来自 env JUST_EDIT_LOGIN_PASS)
```

启动时还会自动创建 `<root>/.just-edit/`（标注落盘目录），并打印版本、根目录与 `gitRepo` 探测结果。

另有三个可选环境变量用于预置 Git 凭据（只驻留内存、不落盘）：
`JUST_EDIT_GIT_USER` / `JUST_EDIT_GIT_PASS` / `JUST_EDIT_GIT_HOST`，详见 [DESIGN.md](DESIGN.md) 的「Git 登录与凭据」。
还有一个 `JUST_EDIT_FRPC_BIN`：`frpc` 不在 PATH 里时用它显式指定可执行文件路径，见「frp 隧道（可选）」。

## 容器部署

`Dockerfile` 是多阶段构建：`devcontainers/go:1.27` 编译（`CGO_ENABLED=0 GOOS=linux GOARCH=amd64`）
→ `alpine:3.25` 运行，镜像内额外安装 `git`、`git-lfs` 与 `frp`（提供 `frpc`），
因此容器里可直接使用网页端 Git 功能与 frp 隧道。
二进制位于 `/opt/just-edit`。镜像既不写 `CMD` 也不写 `ENV`，所以配置要在 `docker run` 时给出：
追加命令行参数，或用 `-e JUST_EDIT_ROOT` / `-e JUST_EDIT_ADDR`。
若都不给，`-root` 会落到默认值 `.`，而运行阶段没有 `WORKDIR`，等于把 `/` 当稿件根目录 —— 参数与卷挂载都别省。

版本号可在编译期注入：`--build-arg VERSION=x.y.z` 会走 `-ldflags "-X main.version=…"` 覆盖
`main.go` 里的 `var version`（启动日志、`/healthz` 返回的都是它）；不传 `VERSION` 就用源码里的默认值，
所以版本号只需要在 `main.go` 一处维护。本机编译同理：`go build -ldflags "-X main.version=1.2.3" .`。

```bash
docker build --build-arg VERSION=1.0.0 -t just-edit:1.0.0 .
# 想让版本号跟着 tag 走：docker build --build-arg VERSION="$(git describe --tags --always)" -t just-edit .

# 常规跑法：稿件目录挂到 /opt/data，启动参数直接追加在镜像名后面
docker run -d --name just-edit -p 8080:8080 \
  -v /srv/books:/opt/data just-edit:1.0.0 -root /opt/data -addr 0.0.0.0:8080

# 等价的另一种写法：用环境变量配置（命令行参数优先级更高）
docker run -d --name just-edit -p 9090:9090 \
  -e JUST_EDIT_ROOT=/opt/data -e JUST_EDIT_ADDR=0.0.0.0:9090 \
  -v /srv/books:/opt/data just-edit:1.0.0

# 想让私有远端免手工登录，可在启动时预置凭据（只进进程内存，不落盘）
docker run -d --name just-edit -p 8080:8080 \
  -e JUST_EDIT_GIT_USER=octocat -e JUST_EDIT_GIT_PASS=ghp_xxxxx -e JUST_EDIT_GIT_HOST=github.com \
  -v /srv/books:/opt/data just-edit:1.0.0

# 顺带把 frp 隧道也带进容器：frpc 配置只读挂进来（镜像里已带 frpc）
docker run -d --name just-edit -p 8080:8080 \
  -v /srv/books:/opt/data -v /srv/frp/frpc.toml:/opt/frpc.toml:ro \
  just-edit:1.0.0 -root /opt/data -addr 0.0.0.0:8080 -frpc-config /opt/frpc.toml

# 离线分发：导出镜像归档，换机器用 docker load 读入
docker save -o just-edit.v1.0.0.tar just-edit:1.0.0
```

务必用卷挂载 `-v` 到 `/opt/data`，否则稿件与标注会随容器销毁而丢失。

## 登录

启用方式是**同时**提供用户名与口令，参数和环境变量两条路都通（优先级仍是参数 > 环境变量）：

```bash
# 环境变量（长期部署推荐：口令不进 shell 历史、也不出现在进程列表里）
JUST_EDIT_LOGIN_USER=编辑 JUST_EDIT_LOGIN_PASS='p@ss 词' ./just-edit -root /srv/books

# 命令行参数（临时试一下最顺手；注意上面那句提醒）
./just-edit -root /srv/books -login 编辑 -password 'p@ss 词'
```

- 两项**都非空**才启用；只提供其中一个会打一行警告并按「未启用」运行 —— 半套配置等于谁也进不来，
  明确提醒比静默锁死好。用户名两侧空格会被清掉、口令不清（空格可能就是口令的一部分），
  登录框里的用户名也按同样口径先 trim 再送，免得「复制粘贴多带一个空格」只换来一句令人困惑的「用户名或口令不对」；
  用户名与口令按 **UTF-8** 比较，中文可用。
  一个细节：环境变量按「只有空白视为未设置」的通用口径会裁掉两侧空白，**参数值不裁** ——
  所以口令前后带空格时用 `-password ' 口令 '`（用 `-login` 时用户名前后空格无所谓，反正会被清掉）。
  `just-edit -h` 只打印 `-password` 的参数说明，绝不打印它的值，包括来自环境变量的那个。
- 启用后走 **HTTP Basic**（`Authorization: Basic …`），保护范围是**所有 `/api/*`**。只有三处豁免：
  `/healthz`（存活探针，不含稿件数据）、`/api/auth-status`（前端要先问「这台服务器要不要登录」），
  以及静态前端本身（登录框就是前端的一部分，静态资源里没有稿件内容）。
  也就是：不登录看得到界面壳子，但一篇稿件的正文都拿不到。
- 缺凭据或凭据不对 → `401 {"error":"login required"}`。`WWW-Authenticate: Basic` 挑战**只对导航请求发**
  （`Sec-Fetch-Mode: navigate`，或 `Accept` 里要 `text/html`）：这样在地址栏直接打开 `/api/…` 时浏览器照样弹原生登录框，
  而页内 `fetch` 只拿到状态码 —— 带挑战的 401 会让 Chrome 去弹它自己的认证框，弹不出来时（无头、或页面不允许）
  `fetch` 的 Promise 永远不 settle，前端那句「用户名或口令不对」和「登录已失效」的兜底就全都写不出来。
  凭据比较用 `crypto/subtle` 定长时间，不给「靠时间差枚举用户名」留口子；用户名与口令都不写日志、不落盘，
  只在进程内存里活一份。
- 前端流程：页面加载后先 `GET /api/auth-status`，`required=true` 就把登录遮罩挂上，
  并且**在这之前不做任何初始化**（不绑事件、不加载稿件列表），所以不登录界面就是死的。
  登录成功后 `Basic …` 只存在内存变量里（不进 `localStorage` / `sessionStorage`），此后每次后台调用都带上；
  任何接口回 401 都会把遮罩挂回并清空凭据。**刷新页面需要重新登录**是有意取舍：
  共用电脑的场景下，把口令留在浏览器里比多输一次更糟。
- 导出（JSON / MD）走 `fetch` + blob 下载，不再用页面导航 —— 导航带不上 `Authorization` 头。
  下载名按 RFC 5987 同时发两条：`filename*=UTF-8''…` 是真名，`filename="…"` 只是给老浏览器的 ASCII 兜底
  （非 ASCII / 空格 / 分号 / 引号换成下划线）。所以 `第一章;稿件.md` 这种名字既不会乱码也不会在分号处被截断。
- 跨源联调也带得上凭据：CORS 的 `Access-Control-Allow-Headers` 是 `Content-Type, Authorization`。
- Basic 是**可逆的 base64，不是加密**：它挡误闯，不挡窃听。公网部署请前置 HTTPS 反代，
  或者用本项目的 frp 隧道（见「frp 隧道（可选）」）把端口收在本地。
  会话 / cookie / token / 多用户 / 失败次数限制这些**刻意没做**，需要的话得另开一轮设计。

## 安全与限制

- 默认**没有账号体系**（可选手动开启登录，见「登录」：只有单组用户名口令 + HTTP Basic，没有会话与多用户）。
  CORS 是 `Access-Control-Allow-Origin: *`（只放通 GET/POST/OPTIONS 与 `Content-Type, Authorization`），
  便于局域网内前端联调；远端暴露请务必前置 Nginx/Caddy 做 HTTPS + 鉴权，请勿裸奔到公网。
- 路径穿越已防护：`resolve()` 把相对路径限制在 `-root` 之内，上传接口再用 `filepath.Base` 剥离任何目录成分；
  前端解析预览里的相对链接时只承认服务器列出的稿件路径，`../` 越不出根目录。
- 请求体硬上限：`POST /api/file` 正文 64 MiB、`POST /api/upload` 整个 multipart 请求体 32 MiB，
  超过一律 `413`（`body too large (limit 64 MiB)` / `upload too large (limit 32 MiB)`），**不会**截断后照样回 `ok`。
  注意磁盘本身没有配额，长期写满仍要靠部署侧（容器卷 / 分区限额）兜。
- `.just-edit/` 是保留目录：`/api/file`（读写）与 `/api/upload`（落点）指到它内部一律 `400 reserved path`，
  标注文件只能通过标注接口改，避免绕过校验直接覆写标注存储。
- Git 分支名 / 远端名白名单：允许 中英文 / 数字 / `_ - / .`，禁止空格、`..` 以及以 `-` 开头，
  无法把 URL 或额外参数直接塞给 git。注意 `/api/git/commit` 的 `files` 列表直接交给 `git add --`，
  目前**不做**白名单校验。
- Git 凭据（登录）只保存在**服务器进程内存**：不写文件、不写 `.git/config`、不进日志，重启或「清除」即失效。
  但令牌会从浏览器明文 POST 到服务进程，因此公网访问**必须**走 HTTPS 反代；建议使用最小权限、可短期过期的
  Personal Access Token，用完点「清除凭据」或直接重启服务。
- 所有 git 调用都设 `GIT_TERMINAL_PROMPT=0`，git 不会卡在服务器终端的用户名 / 密码提示上；缺凭据时直接报错给前端。
  带凭据执行时会临时清空机器上已配的 credential helper（如 Git Credential Manager），改用本程序自带的一次性助手。
- 远端 URL 里内嵌的 `user:token@` 在 `/api/git/remotes` 与 git 输出里都会被改写成 `***@`，防止令牌被显示或复制。
- frp：`frpc` 的配置文件由你自己放在 `-root` 之外，服务只按路径读它；`/api/frp/status` 与日志里的
  `token=` / `secretKey=` / `password=` 一律脱敏成 `***`，也不会调用 frpc 的 `/api/config`。
  但要注意 **隧道本身会把服务暴露出去**：`/api/*` 没有鉴权，用 frp 发布前请确认 frps 侧有访问控制
  （`stcp` / `https` 带鉴权 比直接开 `tcp` 端口安全）。
- 界面是桌面优先，CSS 未做移动端 / 平板适配；主题只换配色，不改布局（窄屏下工具栏会自动换行）。

## 接口一览

`/healthz` 返回 `{"status":"ok","version":"…"}`（版本号取自 `main.go` 里的包级 `version`，构建脚本会用
`-ldflags "-X main.version=…"` 覆盖它，见 [DEVELOP.md](DEVELOP.md) 的「构建脚本」）。所有接口的错误响应统一是 `{"error":"…"}`
（`application/json; charset=utf-8`），细节见下面的「错误与状态码约定」。
启用登录后（见「登录」），下表里除 `/healthz` 与 `/api/auth-status` 之外每一条都要带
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
| GET  | /api/git/cred-status              | —                                                              | 是否已加载凭据；只回显 `username` / `host` / `source`，绝不回显密码 |
| POST | /api/git/cred                     | `{"username","password","host"}`                               | 手动登录：凭据只存内存；`host` 留空 = 对所有 host 生效              |
| POST | /api/git/cred-clear               | —                                                              | 清除内存中的凭据                                                    |
| GET  | /api/git/remotes                  | —                                                              | 远端列表（URL 内嵌的账号 / 令牌已脱敏为 `***@`）                    |
| POST | /api/git/fetch                    | `{"remote","prune":bool}`                                      | `git fetch [--prune] <remote>`                                      |
| POST | /api/git/pull                     | `{"remote","branch","rebase":bool}`                            | `git pull [--rebase] <remote> [branch]`；成功后前端会重新加载稿件   |
| POST | /api/git/push                     | `{"remote","branch","setUpstream":bool}`                       | `git push [--set-upstream] <remote> [branch]`                       |
| POST | /api/git/ls-remote                | `{"remote"}`                                                   | 测试登录：返回远端分支列表，用于验证凭据可用                        |
| GET  | /api/frp/status                   | —                                                              | frp 隧道状态：进程 / 连线 / 代理 / 最近日志（不含 token）           |

### 错误与状态码约定

- **统一形状**：错误一律 `{"error":"…"}`；git 失败还多带一个 `category`。未注册的 `/api/...` 不再掉进
  静态兜底，而是 `404 {"error":"unknown api endpoint"}`（`application/json`，照样带 CORS 三件套）。
- **登录**：启用后缺 / 错凭据 → `401 {"error":"login required"}`，并带 `WWW-Authenticate: Basic realm="just-edit"`。
  判定发生在所有 handler 之前，所以 401 时不会有半套状态、也不会执行任何 git / 磁盘写。
- **守卫顺序统一**：方法 → 是否 Git 仓库 → 参数。25 条接口全部有方法守卫，误用方法在任何状态下都是 `405`，
  文案只有 `GET only` / `POST only` / `GET/POST only` 三种。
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
| `usage` | 400 | nothing to commit / usage: / not a git repository / does not appear to be a git repository / no such remote |
| `unknown` | 500 | 其余一律保留 500 |

  认不出就落 `500 / unknown`，宁可多报也不误判；这张表就是对外契约的一部分（`git_test.go` 里有表驱动用例钉住，
  改它要同步 `api_test.go` 的契约用例与本节）。另外：凭据三接口与「是不是仓库」无关（非仓库也能设 / 看 / 清），
  `/api/git/status` 在非仓库下仍是 200 `{"isRepo":false}`。
- **frpc**：`/api/frp/status` 的 `phase` 恒在 `off|bad-config|no-frpc|starting|connecting|connected|exited` 内
  （连 `startFrpc` 都没跑过的挂载也是 `off`），`proxies` / `readyProxies` / `recentLog` 永远是数组不会缺席；
  配了管理接口时 `admin` 恒定 8 个键 `url` `reachable` `httpStatus` `status` `reconnecting` `connections` `error` `note`，
  不可达时补零值，前端不必按存在性分支。一次进程生命周期里只拉一份 frpc（重复的启动请求会被忽略，见「frp 隧道」）。

## Git 使用

- 启动时自动探测 `-root` 是否位于 git 工作树内（`git rev-parse --is-inside-work-tree`），
  日志会打印 `gitRepo: true/false`；`-root` 是仓库的**子目录**同样算 true。
- 若是仓库，顶栏 Git 菜单可用；若否，相关操作会提示“当前稿件目录不是 Git 仓库”。
- 建议把 `.just-edit/` 加入 `.gitignore`，避免标注文件混入稿件提交。

## frp 隧道（可选）

服务只在内网监听、要靠 frp 发布出去时，可以让它顺手把 frp 客户端带起来：
`-frpc-config /path/to/frpc.toml`，或环境变量 `JUST_EDIT_FRPC_CONFIG=/path/to/frpc.toml`。留空 = 不启用。
启动过程与「退出不留孤儿隧道」的实现细节见 [DESIGN.md](DESIGN.md)。

### 状态接口与顶栏徽标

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

### 注意

- frpc 配置里通常有 `auth.token`、代理的 `secretKey`：这些值不会出现在 `/api/frp/status`、前端或日志里
  （`token=` / `secretKey=` / `password=` 以及 URL 内嵌凭据都会被改写成 `***`）。
  本服务也不会去读 frpc 的 `/api/config`——那个接口会把完整配置连 token 一起吐出来。
- 一次进程生命周期里只拉一份 frpc：`startFrpc` 发现已经有一个在被监督就直接返回（不会多拉一份，
  也不会覆盖句柄、把前一个变成没人收的孤儿）。要重连就重启本服务（`stopFrpc` 之后再 `startFrpc` 才走得通）。
- 别把 `frpc.toml` 放进 `-root` 里面，否则它会被稿件接口当文件读到。
- 给 frpc 开 `webServer` 时把 `webServer.addr` 保持 `127.0.0.1`，别把管理端口暴露到公网。
- 改 frpc 配置要重启服务才生效（本程序不做配置热加载）。

## License

Apache-2.0，见 [LICENSE](LICENSE)。
