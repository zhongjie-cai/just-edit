# just-edit

[![CI](https://github.com/zhongjie-cai/just-edit/actions/workflows/ci.yaml/badge.svg)](https://github.com/zhongjie-cai/just-edit/actions/workflows/ci.yaml)
[![Coverage Status](https://coveralls.io/repos/github/zhongjie-cai/just-edit/badge.svg?branch=main)](https://coveralls.io/github/zhongjie-cai/just-edit?branch=main)
![Go 覆盖率](https://img.shields.io/badge/Go%20coverage-100.0%25-brightgreen)
![JS 覆盖率](https://img.shields.io/badge/JS%20coverage-86.8%25-green)

面向长篇书稿的 Web 在线编辑与审阅工具。单二进制 Go HTTP 服务（仅用标准库，零第三方依赖），
前端静态资源通过 `//go:embed static` 打进二进制，**运行时不需要携带 `static/`**。
提供文件读写、审阅标注、上传、导出与 Git 版本管理的 REST 接口，
适合放在远端做在线改稿 / 协作审阅。

## 文档怎么分

- **README（这份）**：功能一览、怎么跑起来与配置、容器部署、登录、安全边界、CI 与覆盖率徽章。
- **[API.md](API.md)**：接口参考——每条 REST 接口的入参、响应形状、下载头，以及统一的状态码与错误语义。
- **[DESIGN.md](DESIGN.md)**：界面与机制的设计取舍（标注怎么点、偏移定位、Markdown 子集与链接分类、主题配色、Git 凭据流转、frp 实现细节）。
- **[DEVELOP.md](DEVELOP.md)**：开发向内容（测试六层、覆盖率怎么生成与卡线、徽章守护、构建脚本目标、目录结构）。
- 各测试层自己的约定在子目录里：[`e2e/README.md`](e2e/README.md)（无头浏览器端到端怎么跑、怎么加用例）、
  [`jsunit/README.md`](jsunit/README.md)（Node 里怎么测前端 JS、覆盖率下限怎么卡）。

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
  标注持久化到 `.just-edit/`（一篇稿件一个 JSON，文件名按稿件路径转义加哈希后缀，规则见 API.md），重新打开自动还原高亮。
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
  机制与限制见 [DESIGN.md](DESIGN.md) 的「Git 登录与凭据」。
- 克隆到当前目录：已配好 Git 账户、而当前稿件目录**还不是**仓库时，Git 菜单里会多出「克隆 (clone)…」，
  填一个 `http(s)` 仓库地址就把该仓库装进**稿件根目录本身**（`.git` 直接建在根目录下，不会多套一层同名子目录），
  用的就是刚才那份账户；目录里已有的稿件不会被覆盖（同名冲突时 git 会拒绝检出并列出清单）。
  克隆过程中对话框会显示进度：第几步、百分比、git 的最新原话、最近几条输出，以及「已用多久 / 上限多久」；
  关掉对话框也会把这份进度镜像到状态栏。见「Git 使用」。
- frp 隧道（可选）：`-frpc-config` / `JUST_EDIT_FRPC_CONFIG` 指定 frpc 配置文件后，启动时自动拉起
  `frpc -c <配置>`，并在后台验证有没有连上 frps；顶栏常驻状态徽标，`GET /api/frp/status`
  持续给出连线状态与最近日志；just-edit 退出时会把 frpc 一起收掉（Linux 上连 `kill -9` 也收，
  见下文「frp 隧道（可选）」）。
- 服务器日志与 Git 现场：服务把「自己刚才干了什么」写清楚 —— 每条 git 命令、每次远端操作的开始 / 结束与用时、
  慢请求、登录被拒各记一行（URL 里的 `user:token@` 一律脱敏成 `***@`）。最近 400 行留在内存里，
  网页上 Git 菜单 →「服务器日志 / 诊断…」就能看到，不用进容器、不用 `docker logs`；
  正在跑的远端操作另有现场（第几步、git 最后一行输出、多久没新东西、已用 / 上限）与最近 20 次操作的结论
  （成功与否、状态码、分类、用时）。级别用 `-log-level` / `JUST_EDIT_LOG_LEVEL`（默认 info）、
  要不要额外写一份文件用 `-log-file` / `JUST_EDIT_LOG_FILE`，见「运行」；
  「点了推送没反应」怎么查见「Git 使用」末尾那一节。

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

| 参数           | 对应环境变量            | 默认值  | 说明                                                                                                                       |
| -------------- | ----------------------- | ------- | -------------------------------------------------------------------------------------------------------------------------- |
| `-root`        | `JUST_EDIT_ROOT`        | `.`     | 稿件根目录：所有读写都被限制在该目录内                                                                                     |
| `-addr`        | `JUST_EDIT_ADDR`        | `:8080` | 监听地址，如 `:8080` 或 `0.0.0.0:8080`                                                                                     |
| `-frpc-config` | `JUST_EDIT_FRPC_CONFIG` | 空      | frpc 配置文件路径；留空 = 不启用 frp 隧道                                                                                  |
| `-login`       | `JUST_EDIT_LOGIN_USER`  | 空      | 登录用户名                                                                                                                 |
| `-password`    | `JUST_EDIT_LOGIN_PASS`  | 空      | 登录口令；与用户名**都非空**才启用登录，见「登录」                                                                         |
| `-log-level`   | `JUST_EDIT_LOG_LEVEL`   | `info`  | 日志级别：`quiet` / `error` / `info`（默认）/ `debug`；`debug` 会记下每条 git 命令与每个 HTTP 请求（含前端轮询）           |
| `-log-file`    | `JUST_EDIT_LOG_FILE`    | 空      | 非空时在 stderr 之外**再追加写一份**日志文件，超过 2 MiB 轮转成 `<文件>.1`；留空 = 只写 stderr（容器里就是 `docker logs`） |

```bash
# 只用环境变量
JUST_EDIT_ROOT=/srv/books JUST_EDIT_ADDR=0.0.0.0:8080 ./just-edit

# 参数会覆盖环境变量（这里 root 来自环境变量，addr 来自参数）
JUST_EDIT_ROOT=/srv/books ./just-edit -addr :9090

# 登录也可以用参数；长期部署建议还是走环境变量（参数会进 shell 历史与进程列表）
./just-edit -root /srv/books -login 编辑 -password 'p@ss 词'
```

环境变量为空或只有空白视为"未设置"，于是落到默认值。启动日志的 `[boot]` 行会写清每项配置的来源与当前生效值，便于排查：

```
[boot] 日志：级别 info，写到 stderr，最近 400 行可通过 /api/logs 回看，慢请求阈值 1s
[boot] root: /srv/books (env JUST_EDIT_ROOT)
[boot] config: addr=:9090 (flag), frpcConfig=(off) (default)
[boot] login required (HTTP Basic, user=编辑, 用户名来自 flag, 口令来自 env JUST_EDIT_LOGIN_PASS)
[boot] git：git version 2.45.2；运行用户 uid=0 gid=0；稿件目录 /srv/books 属主 uid=1023 gid=100
[boot] 提示：稿件目录属主 uid=1023 与本进程 uid=0 不一致 —— 这正是 git 报「detected dubious ownership」的原因。…
[boot] git 现场：分支=main 远端=[origin→https://github.com]
[boot] git 时限：克隆 10 分 0 秒（JUST_EDIT_GIT_CLONE_TIMEOUT）｜远端操作 5 分 0 秒（JUST_EDIT_GIT_REMOTE_TIMEOUT）｜低速看门狗 低于 1024 B/s 且 30 s 就断（JUST_EDIT_GIT_LOW_SPEED）
[boot] just-edit v1.2.0 listening on http://localhost:9090 (root: /srv/books, gitRepo: true)
```

Git 那几行是**启动自检**：git 版本、运行用户 uid/gid 与稿件目录属主（两者不一致时顺带说明 dubious ownership 已自动处理，见「容器 / NAS 上要用 git」）、
当前分支与远端 host（只到 host，不带凭据），以及三类时限的当前生效值。`git` 不在 PATH 里时会明确记一行警告 ——
以前这里是静默的：Git 菜单整个是死的，日志里却一个字都没有。

启动时还会自动创建 `<root>/.just-edit/`（标注落盘目录），并打印版本、根目录与 `gitRepo` 探测结果。
`root` 单独占一行，因为它是**唯一能让服务读错整个文件系统的参数**：`-root`（或 `JUST_EDIT_ROOT`）解析后如果落在
文件系统根上（`/`、`C:\`），服务直接 `logErrorf` + 退出码 1，不给启动 —— 那种配置等于把整块盘当稿件目录，
`/api/file?path=etc/passwd` 就能读。容器镜像已经带 `WORKDIR /opt/data`，正常部署应当显式写 `-root /opt/data`。

另有三个可选环境变量用于预置 Git 凭据（只驻留内存、不落盘）：
`JUST_EDIT_GIT_USER` / `JUST_EDIT_GIT_PASS` / `JUST_EDIT_GIT_HOST`，详见 [DESIGN.md](DESIGN.md) 的「Git 登录与凭据」。
`git commit` 还需要**提交身份**（`user.name` / `user.email`），可以用 `JUST_EDIT_GIT_EMAIL`（必需）与
`JUST_EDIT_GIT_NAME`（可省：留空会自动用登录账户名，没有账户时用 email 的 @ 前缀）预置，也可以在网页的
Git 菜单 →「提交身份…」里填，见「Git 使用」。
克隆还有个上限时长 `JUST_EDIT_GIT_CLONE_TIMEOUT`（默认 10 分钟；`10m` / `90s` / 裸秒数 `600` 都认，`0` = 不限），见「Git 使用」。
还有一个 `JUST_EDIT_FRPC_BIN`：`frpc` 不在 PATH 里时用它显式指定可执行文件路径，见「frp 隧道（可选）」。

下面四个**只有环境变量、没有对应命令行参数**（口径不变：环境变量 > 默认值），前三个是「远端操作别再没反应」这套护栏的旋钮，最后一个是凭据面收紧的开关：

| 环境变量                       | 默认值     | 说明                                                                                                                                                                                                                                                                                                                                           |
| ------------------------------ | ---------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `JUST_EDIT_GIT_REMOTE_TIMEOUT` | `5m`       | 一次远端操作（`fetch` / `pull` / `push` / `ls-remote`）的**总**上限；写法同克隆那份（`10m` / `90s` / `1h30m` / 裸秒数 `600`，`0` 或负数 = 不限）。到点**按进程组杀掉整组**（git 连它带起来的 `git-remote-http` / `git-lfs` 一起收），回 `504 / category=timeout`，正文写明上限是多少、怎么调                                                   |
| `JUST_EDIT_GIT_LOW_SPEED`      | `30`（秒） | git 自己的低速看门狗：只给**会走网络**的命令（`push` / `fetch` / `pull` / `ls-remote` / `clone`）加 `-c http.lowSpeedLimit=1024 -c http.lowSpeedTime=N`，`0` = 关闭（这时只剩上面的总时限兜底）。专治「TCP 连上了但对端不说话」，实测对照与它的分类见「push 点了没反应怎么排查」。`commit` / `status` 这类本地命令不带这组参数，也就不受它影响 |
| `JUST_EDIT_GIT_DISABLE_HOOKS`  | 关         | 开了之后，**带凭据**的 git 命令一律加 `-c core.hooksPath=<一个不存在的目录>`，也就是不跑仓库里的 hook。动机：凭据挂在那条 git 的进程环境里，git 起的子进程（含 `pre-push` / `post-checkout` 这类 hook）都会继承。默认关 —— 禁 hook 会连带废掉 git-lfs 的 `pre-push`，那是真会坏事的；只有在「谁能往 `.git/hooks` 写东西」这个威胁模型里才需要开。不带凭据的命令不受影响 |
| `JUST_EDIT_LOG_SLOW_MS`        | `1000`     | 超过这个毫秒数的请求一定记一行访问日志（轮询类接口也不例外）                                                                                                                                                                                                                                                                                   |

日志本身去哪看：最近 400 行始终留在内存环形缓冲里，`GET /api/logs?since=<seq>&limit=<n>` 按序号取增量；
正在跑的远端操作与最近 20 次的结论走 `GET /api/git/op-status`。网页上对应 Git 菜单 →「服务器日志 / 诊断…」，
命令行与排查步骤见「Git 使用」末尾那一节，接口字段见 [API.md](API.md)。

## 容器部署

`Dockerfile` 是多阶段构建：`devcontainers/go:1.27` 编译（`CGO_ENABLED=0 GOOS=linux GOARCH=amd64`）
→ `alpine:3.25` 运行，镜像内额外安装 `git`、`git-lfs` 与 `frp`（提供 `frpc`），
因此容器里可直接使用网页端 Git 功能与 frp 隧道。
二进制位于 `/opt/just-edit`，镜像里额外写了一行 `WORKDIR /opt/data`。配置仍要在 `docker run` 时给出：
追加命令行参数，或用 `-e JUST_EDIT_ROOT` / `-e JUST_EDIT_ADDR`。
只给卷挂载不给 `-root` 是最容易踩的写法（`-v /srv/books:/opt/data` 挂上了、进程却仍在读镜像里空的 `/opt/data`），
所以参数与卷挂载都别省。**万一连 `-root` 都省了、又恰好把根目录指到文件系统根（`/`），服务现在直接拒绝启动**
（记一行 `[boot]` 错误并以退出码 1 退出），不会开着开着把整块盘当稿件读。

版本号可在编译期注入：`--build-arg VERSION=x.y.z` 会走 `-ldflags "-X main.version=…"` 覆盖
`main.go` 里的 `var version`（启动日志、`/healthz` 返回的都是它）；不传 `VERSION` 就用源码里的默认值，
所以版本号只需要在 `main.go` 一处维护。本机编译同理：`go build -ldflags "-X main.version=1.2.3" .`。

```bash
docker build --build-arg VERSION=1.2.0 -t just-edit:1.2.0 .
# 想让版本号跟着 tag 走：docker build --build-arg VERSION="$(git describe --tags --always)" -t just-edit .

# 常规跑法：稿件目录挂到 /opt/data，启动参数直接追加在镜像名后面
docker run -d --name just-edit -p 8080:8080 \
  -v /srv/books:/opt/data just-edit:1.2.0 -root /opt/data -addr 0.0.0.0:8080

# 等价的另一种写法：用环境变量配置（命令行参数优先级更高）
docker run -d --name just-edit -p 9090:9090 \
  -e JUST_EDIT_ROOT=/opt/data -e JUST_EDIT_ADDR=0.0.0.0:9090 \
  -v /srv/books:/opt/data just-edit:1.2.0

# 想让私有远端免手工登录，可在启动时预置凭据（只进进程内存，不落盘）
docker run -d --name just-edit -p 8080:8080 \
  -e JUST_EDIT_GIT_USER=octocat -e JUST_EDIT_GIT_PASS=ghp_xxxxx -e JUST_EDIT_GIT_HOST=github.com \
  -e JUST_EDIT_GIT_EMAIL=octocat@example.com \
  -v /srv/books:/opt/data just-edit:1.2.0

# NAS / 容器上建议再带两样：日志额外写一份到卷里（超过 2 MiB 轮转成 .1，docker logs 之外还能翻历史），
# 以及把一次远端操作的上限放宽（克隆大仓库、或出口慢时 5 分钟不够用）
docker run -d --name just-edit -p 8080:8080 \
  -e JUST_EDIT_GIT_EMAIL=octocat@example.com \
  -e JUST_EDIT_LOG_FILE=/opt/data/.just-edit/server.log \
  -e JUST_EDIT_GIT_REMOTE_TIMEOUT=30m \
  -v /srv/books:/opt/data just-edit:1.2.0

# 顺带把 frp 隧道也带进容器：frpc 配置只读挂进来（镜像里已带 frpc）
docker run -d --name just-edit -p 8080:8080 \
  -v /srv/books:/opt/data -v /srv/frp/frpc.toml:/opt/frpc.toml:ro \
  just-edit:1.2.0 -root /opt/data -addr 0.0.0.0:8080 -frpc-config /opt/frpc.toml

# 离线分发：导出镜像归档，换机器用 docker load 读入
docker save -o just-edit.v1.2.0.tar just-edit:1.2.0
```

务必用卷挂载 `-v` 到 `/opt/data`，否则稿件与标注会随容器销毁而丢失。

### 容器 / NAS 上要用 git：属主不一致会被 git 拒绝（已自动处理）

NAS 的卷挂进容器后，卷里目录的属主 uid（群晖 / 威联通常见是 1023、1000）几乎总与镜像里运行用户的 uid 不一致。
git 2.35.2 起有「可疑所有权」保护，遇到这种不一致就直接拒绝干活，哪怕目录读写权限完全开放：

```
fatal: detected dubious ownership in repository at '/opt/data'
To add an exception for this directory, call:

	git config --global --add safe.directory /opt/data
```

从 **v1.2.0** 起本程序自己处理这件事：每条 git 命令都自带 `-c safe.directory=<-root 的绝对路径>`；
如果 `-root` 在某仓库的子目录里、git 点的是上层那个工作树根，就按**它自己报出的那个路径**再补一条并重试一次（日志里会写明）。
刻意**不用** `safe.directory=*` —— 那等于把这条保护整个关掉。

如果你更想从部署侧解决，把容器跑成与卷属主同一个用户最干净（不必改 git 配置，也不用依赖上面的处理）：

```bash
# 先看卷属主：ls -ln /srv/books 取那个 uid:gid
docker run -d --name just-edit -p 8080:8080 --user 1023:100 \
  -v /srv/books:/opt/data just-edit:1.2.0 -root /opt/data
```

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
  `filename*` 里只留 RFC 5987 `attr-char` 允许的字符，其余一律百分号编码 —— 这里以前漏了一个 `%`：
  稿件名 `a%20b.md` 会被浏览器按百分号解码成 `a b.md`（下载名和真稿不一致，带 `'` 的名字同理）。
  现在 `%` 自身会被写成 `%25`，`it's.md` 写成 `it%27s.md`，名字里有什么就下载什么。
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
  这只管**字符串**层；根里如果本来就有一根指向根外的符号链接（Obsidian / 同步盘这类布局真会这么放），
  字符串看着完全正常，读写的却是别人的文件。所以现在还有第二层：`/api/file`（读写）、`/api/upload`
  与稿件列表都会把路径 `EvalSymlinks` 解析到最近能解析的一段再比一次物理位置，落在根外一律
  `400 "path escapes root"`（实测修之前 `?path=link.md` 能把根外文件原样读出来）。
  守卫只看「解析出来确实在根外」这一种证据，名字本身不合法或权限读不动时不抢先定罪，
  仍旧交给后面的读写给出 404 / 500。
- 以 `.` 开头的目录**整棵**不进稿件列表（`filepath.SkipDir`）。以前只按文件名过滤，目录照走：
  一是把 `.git/objects` 这类上万文件的目录每次都遍历一遍，二是隐藏目录**里面**的文件会当稿件冒出来
  （`.obsidian/README.md`、`.git/objects/visible.md` 都这么露过）。同一个夹具 A/B（6004 个文件的稿件根
  bind mount 进容器，`.git/objects` 里 6000 个文件）：修之前一次 `/api/files` **7.5–7.8 秒**且列表里多两篇
  假稿件，修之后 **28–51 毫秒**、列表只剩真正的 `a.md`；同样的夹具放在容器本机卷上（文件系统快得多）
  则是 34–59 ms → 19–34 ms。稿件根自己名字带 `.` 不受影响（那它就是内容本身）。
- 请求体硬上限：`POST /api/file` 正文 64 MiB、`POST /api/upload` 整个 multipart 请求体 32 MiB，
  超过一律 `413`（`body too large (limit 64 MiB)` / `upload too large (limit 32 MiB)`），**不会**截断后照样回 `ok`。
  注意磁盘本身没有配额，长期写满仍要靠部署侧（容器卷 / 分区限额）兜。
- `.just-edit/` 与 `.git/` 是保留目录：`/api/file`（读写）与 `/api/upload`（落点）指到它们内部一律
  `400 reserved path`。前者是免得绕过标注接口直接覆写标注存储；后者是新的 —— 稿件根往往就是个仓库
  （克隆功能直接把 `.git` 建在根上），而 `.git/config` 里可能存着用户自己写进远端地址的 `user:token@`：
  实测修之前 `GET /api/file?path=.git/config` 会把那个令牌原样读出来。Git 功能走的是 git 命令本身，
  不经过文件接口，所以拦掉这一对读写不削任何功能；名字像但不是的（`.gitignore`、`.github/`）照旧能用。
- 上传与保存不会把「没落盘」报成成功：`POST /api/upload` 的 `Close()` 不再挂在 `defer` 上 ——
  磁盘满、SMB/NFS 断开这类延迟写入错误往往到 `Close` 才报出来，以前被吞掉，界面收到 `ok`、
  盘上却是个不完整甚至 0 字节的稿件；现在这种情形回 `500 写入未落盘: <原话>`。
  `POST /api/file` 保存后复核文件失败时也不再静默报 0 字节，而是按请求体长度报告并记一行警告。
- 写稿件走的是**同目录不重名临时文件 → `Sync` → `Chmod 0644` → `rename`**（`/api/file` 与 `/api/upload` 同一套）。
  两条老毛病就此断掉：①以前保存用固定的 `<名>.md.tmp`，两个人（或前端重试）同时存同一篇会争同一个临时文件，
  谁后 `rename` 谁覆盖前者写的内容；②以前上传是直接 `os.Create(正式名)` 再拷，中途失败（磁盘满、上传被掐）
  就在稿件目录里留下一个**半截的目标文件**，把原来那篇完整的稿件盖掉。现在任何一步失败都只删自己的临时文件，
  目标稿件一字不动，界面拿到 500。临时文件名带随机后缀（`os.CreateTemp`，`O_CREATE|O_EXCL`），
  所以「预先在稿件目录放一个 `x.md.tmp` 把写入引到别处」也走不通。标注文件同样改成原子写。
- Git 分支名 / 远端名白名单：允许 中英文 / 数字 / `_ - / .`，禁止空格、`..` 以及以 `-` 开头，
  无法把 URL 或额外参数直接塞给 git。`/api/git/commit` 的 `files` 列表现在也逐条按 git 自己的 pathspec 语法校验：
  以 `-` / `:` / `!` / `/` 开头（会被当成选项、pathspec magic 或仓库绝对路径）、含 `.` / `..` 段、
  含换行或 NUL、空串、超 1024 字节 → `400`，并明确说清是哪一条。这里防的不是 shell 注入（参数一直是 argv 直传），
  而是「参数被 git 解释成别的东西」—— 例如 `files:["-A"]` 会把「只提交这几个文件」悄悄变成「提交全部」。
- Git 凭据（登录）只保存在**服务器进程内存**：不写文件、不写 `.git/config`、不进日志，重启或「清除」即失效。
  但令牌会从浏览器明文 POST 到服务进程，因此公网访问**必须**走 HTTPS 反代；建议使用最小权限、可短期过期的
  Personal Access Token，用完点「清除凭据」或直接重启服务。
- 所有 git 调用都设 `GIT_TERMINAL_PROMPT=0`，git 不会卡在服务器终端的用户名 / 密码提示上；缺凭据时直接报错给前端。
  带凭据执行时会临时清空机器上已配的 credential helper（如 Git Credential Manager），改用本程序自带的一次性助手。
  凭据是挂在**那一条 git 的进程环境**里传进去的，git 自己起的子进程都会继承 —— 包括仓库里的 hook。
  触发它得先能往这个仓库的 `.git/hooks` 写东西（那种权限已经能读进程内存），所以默认不禁 hook
  （禁掉会连带废掉 git-lfs 的 `pre-push`）；真要断这条面就设 `JUST_EDIT_GIT_DISABLE_HOOKS=1`，
  带凭据的命令一律加 `-c core.hooksPath=<一个不存在的目录>`。另外凭据里含 CR / LF / NUL 会被直接 `400`：
  git 的凭据协议按行传值，带换行等于把一条记录劈成两半。
- 远端 URL 里内嵌的 `user:token@` 在 `/api/git/remotes` 与 git 输出里都会被改写成 `***@`，防止令牌被显示或复制。
- 日志与现场是**只读的诊断口**，不是后门：`GET /api/logs`（内存里最近 400 行）与 `GET /api/git/op-status`
  （正在跑的远端操作 + 最近 20 次的结论）都落在 `/api/*` 下，启用登录后同样要登录才读得到；
  两者都不含仓库地址与凭据，写进环形缓冲的每一行还要再过一次脱敏（`://user:token@` → `://***@`）作为兜底。
- 日志里会带上**完整的 git 命令行**，包括 `commit -m` 的提交信息（超 300 字节截断）—— 这是故意留的现场，
  「那次到底提交了什么」值得有一行证据；命令行里的账号 / 令牌会被改写成 `***@`。登录被拒只记来源 IP、方法、路径与用户名，**口令绝不进日志**。
- 同一时刻只允许**一个** Git 操作：远端操作撞上正在跑的克隆或另一条远端操作，直接回 `409 / category=busy`
  （克隆那侧同样是 409，只是正文不带 `category`）。这不是怕并发慢，而是两个远端操作会互相抢 `index.lock`，
  也会把界面上的进度数字搅混（见「Git 使用」）。`commit`（`add` + `commit` 算一次）、`checkout`、`branch`
  现在也在同一把锁里：它们不联网，以前没人管，于是「点了提交」与「点了推送」可以同时跑，
  现场表现是一句看不懂的 `Unable to create '.git/index.lock': File exists`。本地操作也进
  `GET /api/git/op-status` 的现场与最近结果。
- 服务端不会因为一个 handler  panic 就把整个服务带走：中间件链上有一层 recover，客户端拿到
  `500 {"error":"internal server error"}`（不带 stack），panic 值与调用栈只进服务器日志，访问日志照常记这条 500。
  停止服务也不再是硬砍：`Ctrl-C` / `SIGTERM` / `SIGHUP`（`docker stop`、systemd）先 `Shutdown`
  给在途请求最多 5 秒收尾（超时也照序收），再收 `frpc`，最后退出 0 —— 以前是信号一到就 `os.Exit`，
  隧道进程有概率变成孤儿。
- **多人同时动同一篇稿件**是什么行为，说清楚比假装解决更有用：稿件正文是「读 → 编辑 → 整篇写回」，
  服务端**不做**正文版本合并，后保存的赢（`saved_bytes` 之后各自复核磁盘）；标注侧则有 `savedAt` 水位，
  四条写接口都能带 `ifSavedAt`，对不上直接 `409` 让前端提示重载。前端另有 1.2 秒防抖与「未保存」状态提示，
  但**没有自动保存**，也没有跨标签页锁。真要多人同时审阅同一篇，建议一人一篇（本工具的定位就是轮流审阅 +
  导出交给下一位）；正文级的协同编辑（OT / CRDT）不在本项目的范围内。
- frp：`frpc` 的配置文件由你自己放在 `-root` 之外，服务只按路径读它；`/api/frp/status` 与日志里的
  `token=` / `secretKey=` / `password=` 一律脱敏成 `***`，也不会调用 frpc 的 `/api/config`。
  但要注意 **隧道本身会把服务暴露出去**：`/api/*` 没有鉴权，用 frp 发布前请确认 frps 侧有访问控制
  （`stcp` / `https` 带鉴权 比直接开 `tcp` 端口安全）。这一条现在不再只写在文档里：
  启动时如果发现「配了 frpc 隧道 + 登录没开」或「登录没开 + 监听地址不是回环」，`[boot]` 会各打一行警告
  （说清谁能碰到 `/api/*`、怎么用 `-login` / `-password` 修），`/api/frp/status` 顶层也恒带布尔
  `unprotected`，顶栏的 frp 徽标据此变成**警示态**（深浅主题都可读、点进去写着他法），登录一开就自动收起。
- 界面是桌面优先，CSS 未做移动端 / 平板适配；主题只换配色，不改布局（窄屏下工具栏会自动换行）。

## Git 使用

- 启动时自动探测 `-root` 是否位于 git 工作树内（`git rev-parse --is-inside-work-tree`），
  日志会打印 `gitRepo: true/false`；`-root` 是仓库的**子目录**同样算 true。
- 若是仓库，顶栏 Git 菜单可用；若否，相关操作会提示“当前稿件目录不是 Git 仓库”。
- **克隆 (clone)**：菜单项只在「已配好 Git 账户」且「当前稿件目录不是仓库」时出现（服务端有同样的守卫）。
  对话框里填远程地址（**只接受 `http(s)://` 的完整地址**：`file://`、`git://`、`ssh://`、scp 式
  `git@host:path`、以及地址里带账号或口令的都会被拒绝）与可选分支，随后用已配置的账户抓取并检出。
  仓库落在**稿件根目录本身**：`<root>/.git`，不会变成 `<root>/仓库名/…`；分支留空时用远端默认分支，
  远端有多个分支又没有默认指针时会要求填分支名。已有稿件不会被悄悄覆盖：真有同名文件时 git 拒绝检出
  （409，响应里带那份文件清单），此时 `.git` 保留，可以继续 fetch / 切换处理。
  接口细节见 [API.md](API.md) 的 `/api/git/clone`，为什么不用 `git clone .` 见 [DESIGN.md](DESIGN.md)。
- **克隆看得到进度、也有上限**：对话框里显示当前步骤（配置远端 / 抓取远端 / 读取分支 / 检出）、
  git 给的百分比与最新一行、最近几条输出，还有「已用 N 分 N 秒 ｜ 上限 10 分 0 秒」；超过 8 秒没有新东西时
  会补一句「已经 N 秒没有新输出」，这样「网络卡死」与「还在收对象」看得出区别。整个克隆最长跑
  `JUST_EDIT_GIT_CLONE_TIMEOUT`（默认 10 分钟；`10m` / `90s` / 裸秒数 `600` 都认，`0` = 不限），
  到点回 `504` 并说明怎么调大 —— 不会永远转圈。同一时间只允许一个克隆（第二个请求直接 409）。
- **提交要有身份**：`git commit` 需要 `user.name` 与 `user.email`。容器里通常两者都没配，git 会直接报
  `Author identity unknown … unable to auto-detect email address`。两种办法：
  ① 网页 Git 菜单 →「提交身份…」填一次（只存在服务器内存里；提交时以 `-c user.name=… -c user.email=…`
  传给那一条 git 命令，**不改仓库配置也不改全局配置**；两个字段都留空即清除，回到 git 原生行为）；
  ② 部署时用环境变量：`JUST_EDIT_GIT_EMAIL` 必需，`JUST_EDIT_GIT_NAME` 可省（见「容器部署」）。
  name 留空时按「登录账户名 → email 的 @ 前缀」自动补；**email 不会替你猜**（猜错要改写历史才能修）。
  没设身份又去提交时，服务端不会丢给你一行天书，而是先给一段中文指引再附 git 的原话（`400 / identity`）。
- **远端操作同样有护栏（推送不再是「点了没反应」）**：`fetch` / `pull` / `push` / `ls-remote` 共用三层保护 ——
  ① **单飞**：同一时刻只允许一个 Git 操作（克隆、以及 `commit` / `checkout` / `branch` 这些只动本地的也算），撞上直接回 `409 / category=busy`，正文会说是谁在跑、已经跑了多久；
  ② **硬超时** `JUST_EDIT_GIT_REMOTE_TIMEOUT`（默认 5 分钟）：到点按**进程组** SIGKILL，把 git 连它带起来的
  `git-remote-http` / `git-lfs` 一起收掉，回 `504 / category=timeout`，正文写明上限是多少、怎么调；
  ③ **低速看门狗** `JUST_EDIT_GIT_LOW_SPEED`（默认 30 秒，`0` = 关闭）：让 git 自己识别「连上了但不说话」，
  回的是 git 原话（分类 `network` / 状态 `502`）。
  每次远端操作的成败都会记 `[git]` 日志行（开始：远端 / 分支 / 上限 / 有没有凭据；完成或失败：用时 + 输出尾部，全部脱敏），
  现场与最近 20 次结论走 `GET /api/git/op-status`（没在跑时 `active` 就是 `null`，`cloneActive` / `cloneElapsedMs`
  单独标出有没有克隆在跑）；克隆的 `GET /api/git/clone-status` 一字未改。
- 建议把 `.just-edit/` 加入 `.gitignore`，避免标注文件混入稿件提交。

### push 点了没反应怎么排查（NAS / 容器）

先记住一件事：**这通常不是权限问题**。NAS 容器里最典型的形态是「到远端的 TCP 建得起来，但对端不吐字节」——
git / curl 默认**不设**低速限制，所以它可以一直等（实测 60 秒还在等），浏览器与反向代理先放弃连接，
而服务器日志一行都不打，容器里还留着 `git`、`git remote-http`、`git-remote-http` 三个不退的进程。
现在缺的三样都补上了：护栏（上限 + 低速看门狗 + 单飞）、现场（正在跑的那次到哪一步）、日志（每条 git 命令与每个请求）。

起手点在网页：Git 菜单 →「服务器日志 / 诊断…」。三块内容对应三个问题：
**现场** = 是哪条命令、卡在哪一步、git 最后一行说了什么、多久没有新输出、已用与上限各多久；
**recent 表** = 最近 20 次操作各自的结果（`category` / 状态码 / 用时 / 输出尾巴）；
**日志** = `[git]`、`[http]`、`[boot]` 这些带标签的行。

访问日志的口径也值得知道，否则会被「怎么没有这一行」绕住：轮询类接口（`/healthz`、`/api/auth-status`、
`/api/frp/status`、`/api/git/clone-status`、`/api/git/op-status`、`/api/logs`）在**又快又正常**时不记，
免得每台开着的页面每几秒一条、把有用的行冲走；但只要慢（超过 `JUST_EDIT_LOG_SLOW_MS`，默认 1 秒）或状态码非 2xx 就一定记。
`/api/git/{clone,fetch,pull,push,ls-remote}` 一定记**两条**：「开始」一条、「结束」一条 ——
只记结束那条的话，卡住的请求在日志里是完全隐形的，而这正是以前查不到现场的原因。

不进容器、不开 `docker logs` 也能查（启用登录时带 `-u`；`/api/logs` 与 `/api/git/op-status` 都在 `/api/*` 里，要登录）：

```bash
curl -s -u '编辑:口令' localhost:8080/api/git/op-status               # 现场 + 最近 20 次结论（有 jq 就接 `| jq`）
curl -s -u '编辑:口令' 'localhost:8080/api/logs?limit=200'            # 最近日志；带 &since=<seq> 只取新增的
docker logs just-edit 2>&1 | grep -E '\[git\]|\[http\]|\[auth\]'     # 宿主机上看同一批行
```

看 `[git]` 行里的「上限=」与「remote=」，再对 recent 表里那一次的 `category`：

| category   | 状态 | 说明什么                                                             | 下一步                                                                                               |
| ---------- | ---- | -------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------- |
| `timeout`  | 504  | 跑满了 `JUST_EDIT_GIT_REMOTE_TIMEOUT`，进程组已被整组杀掉            | 远端只是慢就调大上限（`-e JUST_EDIT_GIT_REMOTE_TIMEOUT=30m`）；host 根本到不了就去查容器网络         |
| `network`  | 502  | git 自己报了连不上 / 不说话（含低速看门狗那句 `Operation too slow`） | 在容器里复现一次：`docker exec just-edit git ls-remote <地址>`；DNS、出网、代理都算这一类            |
| `busy`     | 409  | 前一个 Git 操作还在跑（很可能就是上次卡住的那次）                    | 看现场里的 `kind` / `phase` / `elapsedMs` 决定等不等；那条操作跑满上限会自己被中止，进程不会一直挂着 |
| `auth`     | 401  | 凭据不对或过期                                                       | 网页 Git 菜单重新登录一次账户                                                                        |
| `conflict` | 409  | 远端拒收（`non-fast-forward`、被 reject 等）                         | 先 `fetch` / `pull` 再推                                                                             |

顺带一条对外行为变化：被信号杀掉的 git 常常一个字都没输出，以前错误响应的正文就是空字符串（界面上是一条空白提示）；
现在会补一句进程结果（`[git 没有输出任何信息] 进程结果：…`），正文不再为空。除此之外，成功响应仍是 `{ok,output}`，
其余分类与状态码都没变（见 [API.md](API.md)）。

要更细的现场就开 debug：`-e JUST_EDIT_LOG_LEVEL=debug` 会把**每条 git 命令**与**每个 HTTP 请求**（含前端轮询）都记一行；
想留住历史再给一个落在卷里的文件：`-e JUST_EDIT_LOG_FILE=/opt/data/.just-edit/server.log`（超过 2 MiB 自动轮转成 `.1`）。

一条实测对照，能说明「上限」与「看门狗」为什么要分开配：同一个「连上但不说话」的远端，不设低速限制 60 秒还在等；
把 `JUST_EDIT_GIT_LOW_SPEED` 设成 `5`，5 秒就回
`fatal: unable to access …: Operation too slow. Less than 1024 bytes/sec transferred the last 5 seconds`。
所以默认 30 秒的看门狗负责**快速失败**，5 分钟的 `JUST_EDIT_GIT_REMOTE_TIMEOUT` 负责**兜底并确保进程不留存**。

## frp 隧道（可选）

服务只在内网监听、要靠 frp 发布出去时，可以让它顺手把 frp 客户端带起来：
`-frpc-config /path/to/frpc.toml`，或环境变量 `JUST_EDIT_FRPC_CONFIG=/path/to/frpc.toml`。留空 = 不启用。
启动过程与「退出不留孤儿隧道」的实现细节见 [DESIGN.md](DESIGN.md)；`/api/frp/status` 的字段与取值见 [API.md](API.md)。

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
