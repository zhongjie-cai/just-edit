# just-edit

面向长篇书稿的 Web 在线编辑与审阅工具。单二进制 Go HTTP 服务（仅用标准库，零第三方依赖），
前端静态资源通过 `//go:embed static` 打进二进制，**运行时不需要携带 `static/`**。
提供文件读写、审阅标注、上传、导出与 Git 版本管理的 REST 接口，
适合放在远端做在线改稿 / 协作审阅。

## 功能

- 加载稿件：递归列出稿件根目录（`-root`）下的 `.md/.markdown/.txt`（跳过文件名以 `.` 开头的条目，按路径排序），
  下拉加载，前端渲染成类 Word 正文。
- 稿件间跳转：预览区里指向另一篇稿件的**相对链接**（`[第二章](ch02.md)`、`[回目录](../index.md)`）
  就地打开那篇稿件，不会跳去 HTTP 服务的根路径；下拉框左右还有「上一个 / 下一个」按钮，
  按列表顺序在稿件之间跳，见「预览里的链接与稿件跳转」。
- 编辑 / 预览：一键切换；`Ctrl+S` 原子保存（先写 `.tmp` 再 `rename`）。有未保存改动时标题显示 `路径 *`，
  离开页面前浏览器会提醒。
- 查找替换：`Ctrl+F` 面板（打开时自动切到编辑态），支持 查找下一个 / 替换 / 全部替换。
- 界面主题：顶栏「主题」下拉可切 跟随系统 / 浅色 / 深色，选择记在浏览器 `localStorage`，刷新后保持；
  选「跟随系统」时会随系统深浅即时切换，见「界面主题与配色」。旁边的「菜单透明度」滑块调标注条的半透明程度，同样记住。
- 审阅标注：在预览区选中文字，按 批注 / 高亮 / 增补建议 / 删除标记 / 替换 五类打标注；
  选中的同时选区下方浮出一条横排标注条（五个类型关键字），点一下就直接落标注，位置跟着选区走且不盖住选中的文字；
  选区之后就算丢了也不影响落点，见「标注怎么点最省事（含触摸屏）」。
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

配置有三个来源，**优先级：命令行参数 > 环境变量 > 默认值**（`-h` 会把当前生效的默认值直接打印出来）：

| 参数           | 对应环境变量            | 默认值  | 说明                                      |
| -------------- | ----------------------- | ------- | ----------------------------------------- |
| `-root`        | `JUST_EDIT_ROOT`        | `.`     | 稿件根目录：所有读写都被限制在该目录内    |
| `-addr`        | `JUST_EDIT_ADDR`        | `:8080` | 监听地址，如 `:8080` 或 `0.0.0.0:8080`    |
| `-frpc-config` | `JUST_EDIT_FRPC_CONFIG` | 空      | frpc 配置文件路径；留空 = 不启用 frp 隧道 |

```bash
# 只用环境变量
JUST_EDIT_ROOT=/srv/books JUST_EDIT_ADDR=0.0.0.0:8080 ./just-edit

# 参数会覆盖环境变量（这里 root 来自环境变量，addr 来自参数）
JUST_EDIT_ROOT=/srv/books ./just-edit -addr :9090
```

环境变量为空或只有空白视为"未设置"，于是落到默认值。启动日志的第一行会写清每项配置的来源，便于排查：

```
config: root=/srv/books (env JUST_EDIT_ROOT), addr=:9090 (flag), frpcConfig=/etc/frp/frpc.toml (flag)
```

启动时还会自动创建 `<root>/.just-edit/`（标注落盘目录），并打印版本、根目录与 `gitRepo` 探测结果。

另有三个可选环境变量用于预置 Git 凭据（只驻留内存、不落盘）：
`JUST_EDIT_GIT_USER` / `JUST_EDIT_GIT_PASS` / `JUST_EDIT_GIT_HOST`，详见「Git 登录与凭据」。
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

## 构建脚本（build.ps1 / build.sh）

Windows 用 `build.ps1`，Linux / macOS 用 `build.sh`，两边目标、版本号来源、产物命名完全一致。

版本号只有一处真值 —— `main.go` 里的 `var version`。脚本把它读出来，同一份值同时喂给
`go build -ldflags "-X main.version=…"`、`docker build --build-arg VERSION`、镜像 tag 和归档文件名，
所以不会出现「镜像 tag 写 1.2.0、二进制里印的还是 1.1.0」。临时换版本号用 `-Version` / `-V`
（脚本会提醒它与 `main.go` 不一致，且不会去改源码）。

| 目标     | 做什么                                       | 产物                                        |
| -------- | -------------------------------------------- | ------------------------------------------- |
| `check`  | `gofmt -l` 有无未格式化文件 + `go vet ./...` | —                                           |
| `local`  | 按当前平台编译                               | `dist/just-edit-v<版本>-<goos>-<goarch>`    |
| `linux`  | `CGO_ENABLED=0` 交叉编译 linux/amd64         | `dist/just-edit-v<版本>-linux-amd64`        |
| `docker` | `docker build --build-arg VERSION=…`         | 镜像 `just-edit:<版本>`                     |
| `save`   | `docker save`（本地没这个镜像时先构建）      | `dist/just-edit.v<版本>.tar`                |
| `all`    | 以上全部（不给目标时就是它）                 |                                             |

```powershell
.\build.ps1                                       # check + local + linux + docker + save
.\build.ps1 -Target check,linux                   # 只做检查与编译
.\build.ps1 -Target docker,save -Version 1.2.0 -Image registry.example.com/just-edit
.\build.ps1 -Target docker,save -DryRun           # 干跑：只打印将要执行的命令
```

```bash
./build.sh                                        # 同上，全跑
./build.sh check linux                            # 只做检查与交叉编译
./build.sh docker save -V 1.2.0 -i registry.example.com/just-edit
./build.sh -n docker save                         # 干跑
```

产物统一落在 `dist/`（已 gitignore），脚本末尾会直接打印换机器部署要用的 `docker load` / `docker run` 命令。
两个小提醒：Windows 上若报「running scripts is disabled」，用 `powershell -ExecutionPolicy Bypass -File .\build.ps1`
或先 `Set-ExecutionPolicy -Scope Process Bypass`；`build.sh` 提交后保留可执行位
（`git update-index --chmod=+x build.sh`），否则就写成 `bash build.sh`。

## 目录结构

```
just-edit/                 全部 .go 都在同一个 package main，按职责分文件、不引子包
  main.go                  启动：参数/环境变量、go:embed 静态资源、路由表、CORS、退出时的信号处理
  documents.go             稿件文件：数据模型（Range / Annotation）、目录列表、读 / 写 / 上传
  annotations.go           审阅标注：.just-edit/ 持久化读写、增删改查接口、导出 JSON / Markdown
  git.go                   Git：内存态凭据 + 自充一次性 credential helper + 状态 / 分支 / 提交 / 远端接口
  frpc.go                  frp 隧道监督：拉起 frpc、接管日志与连线判定、/api/frp/status、退出时收子进程
  frpc_guard_linux.go      Linux：带 PDEATHSIG 启动 frpc（fork 在永不退出的锁定线程上）
  frpc_guard_other.go      非 Linux：普通启动，退出只靠 SIGINT/SIGTERM/SIGHUP
  util.go                  小工具：JSON 响应、resolve() 路径解析（防穿越）、环境变量读取、地址显示
  go.mod
  Dockerfile               多阶段构建（go:1.27 → alpine:3.25），镜像内含 git / git-lfs / frp；
                           ENTRYPOINT 固定为 /opt/just-edit，不设 ENV/CMD，配置靠 docker run 追加参数
  build.ps1              Windows 构建脚本：check / local / linux / docker / save，版本号取自 main.go
  build.sh               Linux / macOS 构建脚本，与 build.ps1 行为一致（产物同样落在 dist/）
  LICENSE                Apache-2.0
  .gitignore
  static/                构建期源码，编译后已内嵌进二进制
    index.html           页面骨架：顶栏（主题下拉 + 菜单透明度滑块 + frp 状态徽标）/ 工具栏 / 编辑预览区 / 标注侧栏 / 弹窗根
    css/style.css        样式（桌面优先，无 @media 断点；颜色全走 CSS 变量，含深色主题）
    js/markdown.js       轻量 Markdown 渲染器（自研，无外部库；链接按 href 分成 外链 / 锚点 / 稿件内相对链接）
    js/annotations.js    审阅标注引擎（绝对文本偏移定位 / 还原）
    js/app.js            交互装配：加载/编辑/查找替换/标注（含选区标注条）/导出/新建/上传/稿件间跳转/Git（登录 + fetch/pull/push）/frp 状态
```

所有 `.go` 文件都在同一个 `package main` 里按职责分文件（没有子包、没有内部 API 边界）：
加接口时路由在 `main.go` 注册，实现放对应职责的文件；跨平台的子进程处理用 build tag 分文件。

## 安全与限制

- **没有账号体系**。CORS 是 `Access-Control-Allow-Origin: *`（只放通 GET/POST/OPTIONS 与 `Content-Type`），
  便于局域网内前端联调；远端暴露请务必前置 Nginx/Caddy 做 HTTPS + 鉴权，请勿裸奔到公网。
- 路径穿越已防护：`resolve()` 把相对路径限制在 `-root` 之内，上传接口再用 `filepath.Base` 剥离任何目录成分；
  前端解析预览里的相对链接时只承认服务器列出的稿件路径，`../` 越不出根目录。
- 请求体上限：保存正文 64 MiB（`io.LimitReader`），上传 `multipart` 32 MiB（`ParseMultipartForm`）。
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

## 标注怎么点最省事（含触摸屏）

选中文字之后有三条路，都不要求选区一直保持：

- **选区标注条**：在预览区选中文字，选区下沿浮出一条横排按钮：**批注 / 高亮 / 增补 / 删除 / 替换**，
  点哪个就把这段标成哪个类型，顶栏的类型下拉同步变成刚用的那个。条排在选区下方 8px，下方空间不够就翻到选区上方，
  横向跟着选区中心走并夹在视口内，任何情况下都不盖住正在选的文字；换选区、滚动、改窗口大小它都重新定位，
  选区滚出视口、按 Esc 或选到预览区之外才收起。右键（触摸屏上是长按）也走它：有选区时接管原生菜单、直接显示这条，
  没选区时不拦系统菜单，复制 / 查找那些照旧。
- **顶栏「添加标注」**：选完文字后就算去切类型下拉、点别的按钮，选区在视觉上消失了，
  标注还是会落在刚才那段文字上 —— 选中的瞬间就把 `{start,end,text}` 记了下来。
  此时按钮写成 **「添加标注（已选 N 字）」**，悬停能看到选中的是哪段；
  换稿件、切到编辑模式、改正文都会让这份快照作废，不会误标到别处。
  标注条上的按钮按下时特意不执行默认行为，所以选区不会被点掉；万一还是被点掉了，也退回这份快照。
- **改一条标注**：卡片上的「修改」打开弹窗，可改 类型 / 审阅人 / 批注内容（`updated_at` 会更新，
  `created_at` 保持原值）。标错了位置（选多、选少、选错段）也在这里改：先在预览区选中正确的那段文字
  （弹窗会挡住页面，所以要先选），再点「修改」→「范围换成刚选中的那段」→「保存修改」，不用删了重做；
  手边没有新选区时这个按钮只会给提示，不会乱换范围。
- **点正文里已有的标注**：定位到右侧对应卡片（原有行为）。

标注条是半透明的：面板色 + `backdrop-filter: blur(6px)`，默认 86% 不透明，后面就是正文，不必先关掉再看字。
按钮高 32px，手指点得着。触摸屏上这条靠 `selectionchange`：鼠标拖动选择、Windows 触摸屏长按拖动、
Android Chrome / Edge 的选择手柄都会触发；**iOS / iPadOS Safari 长按不派发 `contextmenu`**（它弹自己的菜单），
拖动选择则会派发 `selectionchange`（真机未实测）；那条万一不出来的话走顶栏「添加标注」，选区丢不丢都不影响。

## 标注定位机制（关键）

标注以“渲染后纯文本序列的绝对字符偏移 `{start,end,text}`”存储，偏移只与可见文字有关、
与是否已被 `<span>` 包裹无关，因此同一稿件内容不变时可稳定还原。若在编辑器里大改了正文，
其后标注可能错位（基础版未做 diff 自动对齐，保留 `text` 字段供二次校正）。

落盘位置：`<root>/.just-edit/<相对路径中的 / 替换为 __>.annotations.json`，
因此不同稿件（含子目录稿件）的标注互不干扰，也不会与稿件文件混在一起。
读取时会容忍文件开头的 UTF-8 BOM，手工用 Windows 编辑器改过标注文件也不会解析失败。

单条标注的数据结构：

```json
{
  "id": "ann_1751234567890_42",
  "type": "comment", // highlight | insert | delete | comment | replace
  "author": "me",
  "note": "这里的时态需要统一", // 批注内容 / 替换后文本
  "range": { "start": 128, "end": 141, "text": "选中时的原文" },
  "status": "open", // open | resolved
  "created_at": "2026-12-14T06:15:49Z",
  "updated_at": "2026-12-14T06:15:49Z"
}
```

## 预览支持的 Markdown 子集

自研渲染器（`js/markdown.js`）覆盖长篇书稿够用的子集，**无第三方库**：

- 支持：1–6 级标题、粗体 / 斜体 / 粗斜体、`~~删除线~~`、行内代码、围栏代码块（带语言标记）、
  引用、无序列表（`- * +`）、有序列表、分割线、链接（外链带 `target="_blank" rel="noopener"`，
  相对链接见下一节）、图片、段落、行尾两个空格换行。
- 不支持：表格、任务列表、脚注、嵌套 / 多级列表。需要时请改写正文或扩展该渲染器。

## 预览里的链接与稿件跳转

正文里的 `[文字](href)` 按 href 分三类处理：

- **外链**（`http:` / `https:` / `mailto:` / `tel:` / `//host`）：新窗口打开，带 `rel="noopener"`。
- **页内锚点**（`#xxx`）：走浏览器原生跳转。渲染器给的标题 id 是 `h-<行号>`（如 `#h-20`），
  所以正文里可以写 `[跳到某节](#h-20)`；按标题文字生成的锚点本工具不生成。
- **相对路径**：以当前稿件所在目录为基准解析成 `-root` 内的路径（`./`、`../`、子目录都支持，
  URL 编码的中文文件名会先解码，`\` 按 `/` 处理），命中稿件列表就在页面里加载那篇稿件 ——
  顶栏标题与稿件下拉跟着切，那篇稿件的标注也照常加载；没命中就在状态栏写
  `链接指向的稿件不存在：<解析后的路径>`，不会去请求服务上并不存在的 URL。
  解析只在 `-root` 内做：`../` 越不出根目录（越界的路径不可能出现在稿件列表里）。
  列表可能过期时（刚新建 / 刚上传的稿件）会先刷新一次列表再判定；
  当前稿件有未保存改动时会先弹确认，免得顺手一点就丢了改动。

不想点链接时，顶栏稿件下拉左右各有 **◀ / ▶** 按钮，按后端返回的顺序（路径字典序）在稿件之间跳，
走到两端就自动置灰。

> 图片 `![alt](src)` 的相对 `src` 目前仍按浏览器规则解析到服务地址下，而服务只托管前端静态资源，
> 所以稿件里的相对路径图片不会显示；真要支持得另加一个只读文件接口。

## 界面主题与配色

顶栏「主题」下拉三档：**跟随系统 / 浅色 / 深色**（默认跟随系统）。

- 颜色全部写在 CSS 变量里：浅色定义在 `:root`，深色定义在 `[data-theme="dark"]`，没有第二套样式表。
  `app.js` 只负责把选择解析成 `data-theme="light|dark"` 写到 `<html>` 上，
  同时更新 `<meta name="color-scheme">`，让浏览器原生部件（滚动条、下拉、复选框、日期控件）跟着换色。
- 「跟随系统」由 JS 读 `prefers-color-scheme: dark` 解析，并监听该媒体查询的变化：系统从亮切暗，界面即时跟上。
- 选择保存在浏览器 `localStorage`（键 `just-edit.theme`，取值 `auto` / `light` / `dark`），
  只对当前浏览器 + 站点生效，不写服务器、不进稿件目录；`index.html` 里有几行预涂脚本，
  在样式生效前就把 `data-theme` 打上，避免刷新时闪一下另一种配色。存储不可用（隐私模式）时退回跟随系统。
- 顶栏「菜单透明度」滑块管的是选区标注条：`app.js` 把值写成 CSS 变量 `--menu-alpha`（0.35–1.00，默认 0.86），
  条的背景取 `rgb(var(--panel-rgb) / var(--menu-alpha))`，再叠 `backdrop-filter: blur(6px)`，所以调低透明度后面正文还看得清。
  值存 `localStorage`（键 `just-edit.menuAlpha`，取 35–100 的百分数），`index.html` 的预涂脚本会先把变量打上，
  刷新时不会先闪一条完全不透明的条。只影响标注条这一处浮层，弹窗、菜单、顶栏都不跟着变。
- 深色下五种审阅标注改用半透明色块（`rgba(...)`），正文文字仍用主题前景色，保证高亮 / 增补 / 删除 / 替换 / 批注都可读。
- **改样式时请注意**：每个 `button` / `input` / `select` 都要显式写 `color`（已有全局兜底规则）。
  只设背景不设文字色时，深色模式的浏览器会拿原生控件的浅色文字去配浅底，出现"只见按钮框、看不见文字"。
  新增控件一律用变量（`var(--panel)` + `var(--ink)`），不要写死 `#fff`。

主要配色变量：`--bg` `--panel` `--panel-2` `--hover` `--line` `--ink` `--ink-soft` `--muted`
`--accent` `--accent-ink`（实心按钮上的文字）`--danger` `--paper` `--source-bg` `--code-bg`
`--panel-rgb` `--menu-alpha`（标注条的半透明底子）
`--c-highlight` `--c-insert` `--c-delete` `--c-replace` `--c-comment`。

## 接口一览

`/healthz` 返回 `{"status":"ok","version":"1.0.0"}`（版本号是 `main.go` 里的 `version` 常量）。

| 方法 | 路径                              | 请求                                                           | 说明                                                                |
| ---- | --------------------------------- | -------------------------------------------------------------- | ------------------------------------------------------------------- |
| GET  | /healthz                          | —                                                              | 健康检查 / 版本号                                                   |
| GET  | /api/files                        | —                                                              | 列出稿件；遍历出错时响应额外带 `warning`                            |
| GET  | /api/file?path=                   | —                                                              | 读取稿件正文（`text/markdown`）                                     |
| POST | /api/file?path=                   | 原始 Markdown 文本（≤ 64 MiB）                                 | 保存正文：先写 `.tmp` 再 `rename`，返回 `saved_bytes`               |
| GET  | /api/annotations?path=            | —                                                              | 读取全部标注                                                        |
| POST | /api/annotations?path=            | `{"annotations":[...]}`                                        | 用数组整体覆盖                                                      |
| POST | /api/annotations/add?path=        | 单条 Annotation JSON                                           | 新增单条；缺 `id` 时服务端生成 `ann_<unixnano>`                     |
| POST | /api/annotations/update?path=&id= | `{"note":"...","status":"open\|resolved"}`（字段可只给一个）   | 局部更新，并刷新 `updated_at`                                       |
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

## Git 使用

- 启动时自动探测 `-root` 是否位于 git 工作树内（`git rev-parse --is-inside-work-tree`），
  日志会打印 `gitRepo: true/false`；`-root` 是仓库的**子目录**同样算 true。
- 若是仓库，顶栏 Git 菜单可用；若否，相关操作会提示“当前稿件目录不是 Git 仓库”。
- 建议把 `.just-edit/` 加入 `.gitignore`，避免标注文件混入稿件提交。

## Git 登录与凭据

私有 HTTPS 远端（GitHub / GitLab / Gitea 等）要推送或拉取，就得给 git 一份账号 / 令牌。
本工具采用「网页手动登录 + 服务器内存态凭据」的做法，顶栏「Git ▾」里新增了四个入口：

| 菜单项            | 作用                                                                                |
| ----------------- | ----------------------------------------------------------------------------------- |
| Git 登录（凭据）… | 填 用户名 + 密码 / Personal Access Token（可限定 host），可「测试登录」「清除凭据」 |
| 抓取 (fetch)…     | `git fetch [--prune] <远端>`                                                        |
| 拉取 (pull)…      | `git pull [--rebase] <远端> [分支]`，成功后自动刷新稿件列表并重载当前稿件           |
| 推送 (push)…      | `git push [--set-upstream] <远端> [分支]`                                           |

「测试登录」跑的是 `git ls-remote --heads <远端>`，成功会把远端分支列回来，凭据对不对一眼可见。

### 登录后顺手填「审阅人」

`/api/git/cred-status` 会回显用户名，前端据此把顶栏「审阅人」自动填成 Git 用户名，省得每台机器手打一遍。
触发点有两处：页面加载时（容器里用 `JUST_EDIT_GIT_USER` + `JUST_EDIT_GIT_PASS` 预置凭据也算），以及登录点「保存」成功时。
填法很保守：**只填空框和没改过的默认值 `me`**，你自己写过的名字不会被覆盖；点「清除凭据」也不会把审阅人改回去。
另外它只影响标注的 `author` 字段，与 git 提交作者无关（提交仍用 `.git/config` 里的 `user.name` / `user.email`）。

### 凭据是怎么流转的

1. 浏览器把凭据 POST 到 `/api/git/cred`，服务进程把它放在**内存**里（一个受 mutex 保护的结构体）。
   不写任何文件、不写 `.git/config`、不进日志；`/api/git/cred-status` 只回显用户名与 host，绝不回显密码。
2. 执行 `fetch / pull / push / ls-remote` 时，服务把**自己**注入成 git 的一次性凭据助手：
   `git -c credential.helper= -c credential.helper=<本程序路径> …`。
   前一条 `-c` 会清空机器上已配的助手（例如 Git Credential Manager），否则它会抢先应答，
   网页里填的账号就被机器上已存的账号顶掉；后一条让本程序应答，`get` 时吐回凭据，
   `store` / `erase` 一律忽略，所以任何东西都不会被持久化。
3. 凭据通过**子进程环境变量**（`JUST_EDIT_GIT_USER` / `JUST_EDIT_GIT_PASS` / `JUST_EDIT_GIT_HOST`）传给
   助手子进程，不出现在命令行参数里；限定了 host 时，凭据不会被发往别的站点。
4. 所有 git 调用都带 `GIT_TERMINAL_PROMPT=0`：git 绝不会卡在服务器终端的账号 / 密码提示上，缺凭据就直接报错。
5. 远端 URL 里内嵌的 `user:token@` 会在 `/api/git/remotes` 与 git 输出里被改写成 `***@`。

### 注意

- 只支持 **HTTPS 的用户名 + 密码 / 令牌**。SSH 远端请让服务进程能访问 `ssh-agent` 或已配好的 deploy key，
  登录框对 SSH 无效。
- 凭据会经由 HTTP 明文传输，公网部署**必须**前置 HTTPS 反代；建议用最小权限、短期有效的 PAT，
  推送完点「清除凭据」或直接重启服务。
- git 仍以服务进程的身份运行：`.git/config`、上游跟踪等照常被 git 写入；拉取会改写工作树，
  前端在稿件有未保存改动时会先弹确认。
- 凭据未加载时不会注入助手，机器上原有的 GCM / ssh-agent 认证路径不受影响。

## frp 隧道（可选）

服务只在内网监听、要靠 frp 发布出去时，可以让它顺手把 frp 客户端带起来：
`-frpc-config /path/to/frpc.toml`，或环境变量 `JUST_EDIT_FRPC_CONFIG=/path/to/frpc.toml`。留空 = 不启用。

### 启动时发生了什么

1. 解析配置：**命令行参数 > 环境变量 > 空**。启动日志第一行带来源，如
   `frpcConfig=/etc/frp/frpc.toml (flag)`；没给就是 `frpcConfig=(off)`。
2. 校验路径：必须是存在的普通文件，否则状态置 `bad-config`，日志记 `frpc config invalid: …`，服务照常启动。
3. 找 `frpc` 可执行文件，顺序是：`JUST_EDIT_FRPC_BIN` → `PATH` → 进程当前目录 → 配置文件所在目录
   （Windows 下还会试 `frpc.exe`，所以把 `frpc.exe` 丢在工作目录里就能用）。都找不到 → 状态 `no-frpc`，
   日志记 `frpc not available: …`，服务照常启动 —— 隧道起不来绝不拖垮主服务。
4. 以 `frpc -c <配置绝对路径>` 拉起子进程：工作目录设成配置所在目录（配置里的相对路径才好解析），
   环境变量原样继承，不注入任何密钥。
5. **后台验证是否启动成功**：15 秒内看 frpc 日志有没有 `login to server success`，结论写进状态并打日志 ——
   `frpc startup check: ok …` / `not connected yet, still running` / `failed, process already exited`。
   建议配置里写 `loginFailExit = false`，连不上时 frpc 自己重试而不是退出。
6. frpc 的控制台输出被本进程接管（0.7x 写的是 stdout），逐行**镜像**进 just-edit 日志（前缀 `frpc: `），
   这样 `docker logs` / 终端里仍然看得到隧道发生了什么；同时留最近 60 行供前端展示。
7. just-edit 退出时会把 frpc 子进程一起收掉，不留孤儿隧道 —— 见下一节。

### 退出时不留孤儿隧道（Linux / 容器）

frpc 是本进程的子进程。Linux 下有两层保证，覆盖「正常退出」与「被强杀」两种情况：

1. **信号（主动收）**：收到 SIGINT / SIGTERM（Ctrl+C、`docker stop`、systemd）/ SIGHUP（终端断开）后，
   先给 frpc 发 **SIGTERM**（frpc 自己处理它，隧道干净断开，frps 侧不会留半开连接），2 秒内没退再 `Kill`。
   日志里的 `frpc terminated by SIGTERM (pid …)` 表示子进程已确认退出。
2. **内核兜底（PDEATHSIG）**：拉起 frpc 时设 `prctl(PR_SET_PDEATHSIG, SIGTERM)`，主进程一消失
   （`kill -9`、OOM killer、崩溃都算）内核就立刻给 frpc 发 SIGTERM。实现细节见 `frpc_guard_linux.go`。
3. 服务自身启动失败（例如端口被占）时也会先收 frpc 再退出，不会留下「服务没起来、隧道却在跑」。

`/api/frp/status` 的 `guard` 字段说明当前兜底强度：`pdeathsig`（Linux，含第 2 条）/ `signals-only`（其它平台）。
Windows / macOS 不做额外兜底，只有第 1、3 条生效：直接强杀主进程（`taskkill /F`、`Stop-Process -Force`）
仍可能留下 frpc，需要手工清理 `taskkill /IM frpc.exe /F`；本版本之前遗留的孤儿 frpc 也不会自动清理，
Linux 下用 `pkill frpc`。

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
- 别把 `frpc.toml` 放进 `-root` 里面，否则它会被稿件接口当文件读到。
- 给 frpc 开 `webServer` 时把 `webServer.addr` 保持 `127.0.0.1`，别把管理端口暴露到公网。
- 改 frpc 配置要重启服务才生效（本程序不做配置热加载）。

## License

Apache-2.0，见 [LICENSE](LICENSE)。
