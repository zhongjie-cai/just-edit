# 开发说明

面向改代码的人：怎么跑测试、覆盖率怎么算怎么卡、`build.ps1` / `build.sh` 的目标、仓库里每个文件是什么。
运行与配置见 [README.md](README.md)，接口与状态码见 [API.md](API.md)，界面与机制的取舍见 [DESIGN.md](DESIGN.md)。
两个测试层各自还有更细的约定写在子目录里：[`e2e/README.md`](e2e/README.md)、[`jsunit/README.md`](jsunit/README.md)。

## 构建脚本（build.ps1 / build.sh）

Windows 用 `build.ps1`，Linux / macOS 用 `build.sh`，两边目标、版本号来源、产物命名完全一致。

版本号只有一处真值 —— `main.go` 里的 `var version`。脚本把它读出来，同一份值同时喂给
`go build -ldflags "-X main.version=…"`、`docker build --build-arg VERSION`、镜像 tag 和归档文件名，
所以不会出现「镜像 tag 写 1.4.0、二进制里印的还是 1.3.0」。临时换版本号用 `-Version` / `-V`
（脚本会提醒它与 `main.go` 不一致，且不会去改源码）。

| 目标     | 做什么                                                                                         | 产物                                     |
| -------- | ---------------------------------------------------------------------------------------------- | ---------------------------------------- |
| `check`  | `gofmt -l` 有无未格式化文件 + `go vet ./...`                                                   | —                                        |
| `test`   | 单元测试 + 语句覆盖率（自动带 `-gcflags=all=-l`）                                              | `coverage.out`（已 gitignore）           |
| `jstest` | 前端 JS 自测（`node --test jsunit/*.test.cjs`）                                                | —                                        |
| `e2e`    | 浏览器端到端（`node e2e/run.cjs`，无头 Chrome/Edge）                                           | —（临时目录跑完自动清理）                |
| `local`  | 按当前平台编译                                                                                 | `dist/just-edit-v<版本>-<goos>-<goarch>` |
| `linux`  | `CGO_ENABLED=0` 交叉编译 linux/amd64                                                           | `dist/just-edit-v<版本>-linux-amd64`     |
| `docker` | `docker build --build-arg VERSION=…`                                                           | 镜像 `just-edit:<版本>`                  |
| `save`   | `docker save`（本地没这个镜像时先构建）                                                        | `dist/just-edit.v<版本>.tar`             |
| `all`    | check + test + local + linux + docker + save（不给目标时就是它；不含 `e2e`，它要本机有浏览器） |                                          |

```powershell
.\build.ps1                                       # check + test + local + linux + docker + save
.\build.ps1 -Target check,test                    # 只做检查 + 单元测试与覆盖率
.\build.ps1 -Target jstest                        # 只跑前端 JS 自测（纯 Node，不开浏览器）
.\build.ps1 -Target e2e                           # 只跑浏览器端到端（本机要有 Chrome/Edge）
.\build.ps1 -Target check,linux                   # 只做检查与编译
.\build.ps1 -Target docker,save -Version 1.2.0 -Image registry.example.com/just-edit
.\build.ps1 -Target docker,save -DryRun           # 干跑：只打印将要执行的命令
```

```bash
./build.sh                                        # 同上，全跑
./build.sh check test                             # 只做检查与单元测试
./build.sh jstest                                 # 只跑前端 JS 自测（纯 Node，不开浏览器）
./build.sh e2e                                    # 只跑浏览器端到端（本机要有 Chrome/Chromium）
./build.sh check linux                            # 只做检查与交叉编译
./build.sh docker save -V 1.2.0 -i registry.example.com/just-edit
./build.sh -n docker save                         # 干跑
```

产物统一落在 `dist/`（已 gitignore），脚本末尾会直接打印换机器部署要用的 `docker load` / `docker run` 命令。
两个小提醒：Windows 上若报「running scripts is disabled」，用 `powershell -ExecutionPolicy Bypass -File .\build.ps1`
或先 `Set-ExecutionPolicy -Scope Process Bypass`；`build.sh` 提交后保留可执行位
（`git update-index --chmod=+x build.sh`），否则就写成 `bash build.sh`。

## 测试与覆盖率

测试分六层：Go 单元层（每个 `.go` 一份同名 `_test.go`）、API 契约层（`api_test.go` / `api_helpers_test.go`）、
跨模块集成层（`integration_test.go`）、**模糊测试层**（`pathguard_fuzz_test.go`，见下）、
前端 JS 自测层（`jsunit/`）、浏览器端到端层（`e2e/`）。
Go 三层合计 **635 个 Test**（Windows 侧实测跑 635 条；Linux 侧 643 条 —— `frpc_guard_linux_test.go` 的 3 条与
`frpc_guard_other_test.go` 的 2 条、`childproc_unix_test.go` 那一组（12 条 vs 6 条）、`pathcase_unix_test.go` 与
`symlink_unix_test.go`（各 1 条，只在非 Windows 侧跑）按 build tag 互斥，见本节末尾「平台分界」）：
Windows 与 Linux 两侧整包语句覆盖率都是 **100.0%**（两侧的差异分支靠参数化处理，
`gitExec` 里「按进程组杀」与「只 Kill 直接子进程」两路在两侧各钉一次）。
JS 自测层 **65 个 test**（`markdown` 20 + `annotations` 6 + `app-gitops` 39：纯字符串进、纯字符串出的规则），
e2e 层 **23 条用例**（真浏览器点真界面）。
用例总数就数 `-v` 输出里顶层的 `--- PASS/FAIL/SKIP`（缩进的子测试不计）：

```powershell
go test -count=1 -gcflags=all=-l -v ./... | Select-String '^--- (PASS|FAIL|SKIP)' | Measure-Object
```

```bash
go test -count=1 -gcflags=all=-l -v ./... | grep -c '^--- \(PASS\|FAIL\|SKIP\)'
```

跑法（脚本已固化关键参数）：

```powershell
.\build.ps1 -Target check,test        # Windows
```

```bash
./build.sh check test                 # Linux / macOS
```

手工就是这两条：

```
go test -count=1 -gcflags=all=-l -coverprofile=coverage.out ./...
go tool cover -func=coverage.out      # 逐函数百分比；coverage.out 已被 gitignore
```

- **`-gcflags=all=-l` 不是可选的**：mock 库底下是 gomonkey，靠改写函数入口的机器码打桩。
  调用点一旦被内联，桩就不生效，测试会打到真实实现（真的去跑 git、真的联网、真的起 frpc）。
  `go vet` 不会提醒这件事，所以两个构建脚本里都把参数写死了。
- **mock 库**：`github.com/zhongjie-cai/gomocker/v2` —— 全仓库唯一的外部依赖，且只在测试里出现，
  生产代码仍然只用标准库。常用写法：

  ```go
  m := gomocker.NewMocker(t)

  m.Stub(exec.LookPath).Returns("/usr/bin/git", nil).Once()      // 只定返回值：不比参数、不校验次数
  m.Mock(runGit).Expects("rev-parse", "--is-inside-work-tree").  // 严格：逐参数比对 + 结束时核对调用次数
      Returns("true", "", nil).Once()
  m.Mock(startFrpc).NotCalled()                                  // 断言绝不被调用
  m.Stub(now).Returns(fixedNow).Times(3)                         // 固定时间，断言才可复现
  ```

  `gomocker.Anything()` / `gomocker.Matches(func(v T) bool)` 放宽或自定义单个参数；
  `gomocker.GeneralSideEffect` / `gomocker.ParamSideEffect` 在桩里做副作用或把参数取出来断言。
  每段必须以 `Once()` / `Twice()` / `Times(n)` 或 `NotCalled()` 收尾，否则下一个 `Mock/Stub` 直接 Fatalf；
  同一个函数不要混用 `Mock` 与 `Stub`。变参函数用 `Mock` 时，`Expects` 要按展开后的实际参数逐个写。

- **写用例的几条硬规矩**（新增用例照做）：不用 `t.Parallel()`（打桩改的是进程内机器码，必须串行）；
  改过 `rootDir` / `isGitRepo` / `gitCredStore` / frpc 状态等包级变量的用例用 `t.Cleanup` 还原；
  临时目录用 `t.TempDir()`、环境变量用 `t.Setenv()`、handler 用 `httptest.NewRecorder()` + `httptest.NewRequest()`；
  任何用例都不许真的执行 git / frpc 或联网，也不许留后台 goroutine（`startFrpc` 那两个监督 goroutine
  靠把 `(*exec.Cmd).Wait` 与 `time.Sleep` 打桩成「门」来确定性收干净）。
- **Windows 的时间戳是惰性的**：标注的并发水位 `savedAt` 就是标注文件的 mtime，而本机实测连续
  3000 次 `WriteFile` + `Stat` 有 **1303 次读到与上一次完全相同的 mtime**（Linux 上 0 次）。
  于是 `saveAnnotations` 写完之后会把 mtime 显式推到「比上一次更靠后」（`stampAfterWrite`：取
  `max(now, 上次水位+1ms)`；显式 `Chtimes` 之后 `Stat` 立刻可见，两个平台都验过），
  `annotations_test.go` 里连写 200 次钉死它。不这么做的话「别处改过一次 → 409」那条契约用例会在
  Windows CI 上偶发红。写盘走「不重名临时文件 + rename」，水位语义不变（rename 之后照样 stampAfterWrite），那 200 次连写的回归锁照绿。
- **平台分界（两侧都要跑才算完整）**：`frpc_guard_other.go` 与它的测试带 `//go:build !linux`；
  `frpc_guard_linux.go`（PDEATHSIG 那套）与它的测试带 `//go:build linux`，只在 Linux 编译。
  子进程那半边也一样分：`childproc_unix.go` 带 `//go:build !windows`（`Setpgid` + 按进程组 `kill(-pgid)`、
  经 `/proc` 枚举孙进程、容器里 PID 1 才需要的收尸 `reapAdoptedZombies`、`dirOwner` 读 uid/gid），
  `childproc_windows.go` 带 `//go:build windows` —— 那边没有 POSIX 进程组，`childSysAttr` 返回 nil、
  超时只 `Kill` 直接子进程，枚举与收尸都是空实现。「一次普通 push 会在 `ps` 里留一个 `Z [git]`」只在 Linux 出现，
  所以 Linux 侧不是可选项。两个坑记着：收尸只在 `activeGitCmds == 0` 时做（否则会抢走 `exec` 正在等的退出状态，
  把无关的那次命令变成一句假错误），而 `reapPIDs` 只 wait **点名**的 pid，不用 `Wait4(-1)`，道理相同。
  路径比较也分一对：`pathcase_unix.go`（`//go:build !windows`，大小写敏感）与 `pathcase_windows.go`
  （`//go:build windows`，按 `EqualFold`）各给一份 `realWithin`。写成运行期 `if runtime.GOOS == "windows"`
  的话两侧各留一条永不执行的语句（打桩救不了这种），所以按 build tag 分文件，各自还有一份同名 `_test.go`
  钉自己的语义：Windows 侧必须接受 `c:\books` 与 `C:\BOOKS` 是同一条根（否则每次保存都被判成越界），
  unix 侧必须**拒绝**把 `/srv/books` 与 `/srv/Books` 混为一谈（否则错在放行方向上）。
  真符号链接的端到端用例在 `symlink_unix_test.go`（`//go:build !windows`）：Windows 上默认权限建不出符号链接，
  那一侧改由打桩 `filepath.EvalSymlinks` / `symlinkEscape` 钉同一条分支，两侧合起来才是完整证据。
  Linux 侧这样跑：

  ```bash
  docker run --rm -v "$PWD":/src -v je-modcache:/go/pkg/mod -w /src mcr.microsoft.com/devcontainers/go:1.27 \
    go test -count=1 -gcflags=all=-l -coverprofile=cov-linux.out ./...
  ```

  模糊测试层（`pathguard_fuzz_test.go`）钉的是三个**纯函数安全守卫**的不变量 —— 它们没有磁盘、
没有网络，随机字符串撞一次的成本几乎为零，而漏掉的就是「目录穿越」这一类一发不可收拾的问题：

| 目标 | 不变量 | 种子 |
| ---- | ------ | ---- |
| `FuzzResolveKeepsPathsInsideRoot` | 成功返回的绝对路径必在根内、不残留 `..` 段；失败只有 `empty path` / `path escapes root` 两种文案；且 resolve 认出的「保留目录内」路径 `inReservedDir` 必须同样拦住（两套守卫不能打架） | 32 |
| `FuzzInReservedDirNeverMissesReservedPrefix` | 字符串上确实落在 `.just-edit` / `.git` 之内时一定拦得住（大小写变体只会让它拦得更多，所以这个方向与平台无关） | 18 |
| `FuzzRealWithinContainment` | 自己算包含、自己下面的文件算包含、**同前缀的兄弟目录不算**（少了分隔符就是这条错）、空路径不算包含；两侧平台都成立，语料共用 | 11 |

跑法（种子在常规 `go test` 里就跑，覆盖率也计入；下面这条是真随机跑一轮）：

```bash
go test -gcflags=all=-l -run XnoneX -fuzz FuzzResolveKeepsPathsInsideRoot -fuzztime=60s
```

实测：三个目标各 fuzz 40 秒（36 worker）无崩溃、无新失败输入；输入里带 `\u0000`、`\u202e`（RTL 覆盖符）、
60 层 `../`、`%2e%2e`、`\\server\share`、中文与 500 字符超长名都没撞出问题。真撞出问题时 Go 会把输入落到
`testdata/fuzz/FuzzXxx/`，那份语料要一并提交，从此变成永久回归用例。
（`je-modcache` 是模块缓存卷；手边拉不到 `golang:1.27` 时用本地已有的 go1.27 镜像即可。）
  实测两侧每个函数都是 100.0%：Linux 跑得到 `frpc_guard_linux.go` 的 `startFrpcProcess`，
  Windows 跑得到 `frpc_guard_other.go` 的那份（两者按 build tag 互斥，各自不出现在对方的 cover 表里）。
  唯一一处天然的平台差异是「frpc 可执行文件叫什么名字」：`filepath.Separator` 是编译期常量，Linux 上 `== '\\'` 这条分支物理不可达，**打桩也救不了**（没有可拦截的调用入口），
  所以参数化成 `frpcBinNames(sep rune)`，`frpcFindBin` 传 `filepath.Separator`，
  测试再分别用 `'\\'` 和 `'/'` 各调一次，两个分支在一次跑测里都真的执行 —— 覆盖率的红线因此能钉在 100.0%。
  测试里凡是要真起子进程的地方都按 `runtime.GOOS` 选哑进程（Windows 用 `ping`，Linux 用 `/bin/true`），
  并在收尾用没被打桩的 `(*os.Process).Wait` 收尸，避免 Linux 上留僵尸。

- 分三层：每个 `.go` 一份同名 `_test.go` 是**单元层**（逐 handler / 逐函数打分支），
  `api_test.go` + `api_helpers_test.go` 是**API 契约层**（锁的就是 [API.md](API.md) 那套对外形状）——用 `httptest.NewServer(withRecovery(withCORS(withAuth(newMux(...)))))`
  （与 `main.go` 的链只差最外层的 `withAccessLog`：它只写日志、不改响应，所以契约层不挂它，它的行为在 `logging_test.go` 里单独锁；
  `withRecovery` 同理挂在 `recovery_test.go` 里锁，契约层不挂也不打桩，因为它是「炸了也不影响别人」的一层）起真服务打真路由表，锁「方法 × 状态码 × JSON 字段集合 × 错误语义」，
  并核对路由表与 `main.go` 源码不漂移
  （31 条接口 + `/` 兜底 + `/api/` 未知接口兜底，多一条或少一条都失败；清单、条数断言、逐路径探针表三处必须同长度）；
  契约层里凡是要核对**磁盘上文件名**的地方（`.just-edit/` 下的标注文件）都必须自己独立复刻一遍命名规则
  （见 `api_helpers_test.go` 的 `annotationNameContract`），绝不调用被测实现 —— 否则改名规则一漂移就自证通过。
  `integration_test.go` 是**跨模块场景层**，把「稿件文件 / 标注 / 导出 / 上传 / git / 登录」串成真实流程，
  核三处视图一致（响应 == 磁盘 == 再读一次）、并发写靠两套互不相干的水位挡住（正文 = 内容哈希 `If-Content-Hash`，标注 = mtime `ifSavedAt`）、
  以及「一个模块失败不污染另一个模块的数据」——每个坏路径用例都对整个稿件根做前后快照比对，
  多出或少掉任何一个文件都算失败。git / frpc 一律打桩，测试不联网、不真起进程。
- **登录这条契约单独锁**（`auth_test.go`）：单元层覆盖配置读取（两个环境变量都非空才启用、只配一个会警告并关闭、
  用户名 trim 而口令不 trim、UTF-8 凭据）、`Authorization` 各种畸形写法、定长时间比较、豁免路径与 401 形状；
  契约层用同一份 `apiPathsWant` 清单逐条断言「不带凭据 → 401 + `WWW-Authenticate`」「带对凭据 → 不再是 401」，
- **日志与远端操作的现场单独锁**（`logging_test.go` / `git_op_test.go`）：前者钉级别门（`quiet` / `error` / `info` / `debug`
  各出哪些行、认不出的级别退回 info 并警告）、内存环形缓冲（按行切、只留最近 400 行、每行入库前先过 `redactCred`、
  `?since=<seq>` 增量与 `limit` 夹到 500）、可选日志文件与 2 MiB 轮转、`/api/logs` 的字段集合，
  以及访问日志中间件「什么一定记、什么可以不记」（轮询类正常快速时不记；慢的与非 2xx 一定记；长时间操作记「开始」与「结束」两条）；
  后者钉 `JUST_EDIT_GIT_REMOTE_TIMEOUT` / `JUST_EDIT_GIT_LOW_SPEED` 的解析口径（`10m` / `90s` / 裸秒数 / `0` 与负数 / 认不出的写法回默认并警告）、
  哪些命令算「会走网络」从而带低速参数、单飞（`409 / category=busy`，克隆与远端操作互斥）、
  硬超时（`504 / category=timeout`、正文带上限与环境变量名）、`/api/git/op-status` 的形状与守卫，
  以及「git 失败但 stderr / stdout 全空」时正文也必须给一句结论。
  这批用例里真起本地 git 的只有三条：`TestGitExec_GuardFillsOpStatusFromRealGitOutput`（`file://` 远端、不联网）、`git_boot_test.go` 里那组读真仓库的启动自检，以及 `TestGitExec_RealHangGetsKillsWithPlatformNote` —— 后者在 127.0.0.1 上开一个「只接受连接、一个字节都不回」的监听，把现场那一幕搬进测试（不碰外网；Windows 侧因此不用 `t.TempDir`，见 `childproc_windows.go` 的注释）。其余一律打桩。
- **git 的命令行形状本身是契约**：`runGitCmd` 给每条 git 命令前置 `-c safe.directory=<rootDir>`
  （容器 / NAS 卷属主与镜像运行用户的 uid 不一致时，git 2.35.2+ 会拒绝干活），测试直接断被执行程序的 `Args`；
  「可疑所有权」文案里 git 点名的**别的**路径会补一条白名单并重试一次 —— 重试用例打桩 `runGitCmd`，
  断第二次多带了哪条；普通失败、以及「点名的就是 rootDir 自己」两种情况都断**不重试**（否则原地打转）。
  所以以后新增接口忘了纳入保护会被直接抓红。
- **前端 JS 自测层**（`jsunit/*.test.cjs`，跑法 `node --test jsunit/*.test.cjs`；夹具怎么造、window 空上下文怎么搭见 `jsunit/README.md`）：用 `node:vm` 把 `static/js`
  里的浏览器脚本装进一个只含 `window` 的空上下文，取出 `MD` / `Ann` 直接断言纯逻辑——Markdown 的块级与行内规则、
  转义、链接分类与危险协议白名单、行内代码不被二次解析、`renderAnnotations` 对畸形 `range` 的容忍、
  `textLength` 的 UTF-16 码元口径（标注偏移的定义本身）。这一层同样**零 npm 依赖**（不引 jsdom）：
  需要真 DOM / 真选区的行为不在这里测，交给 e2e，免得用假 DOM 自证。
- **JS 覆盖率也是自动生成的**，两个来源、同一口径（只统计有内容的行；空行不进分母）：
  `build.ps1 -Target jstest`（`./build.sh jstest`）除了跑用例，还会带上 `NODE_V8_COVERAGE`，
  然后由 `jsunit/coverage.cjs` 把 V8 精确覆盖率按行聚合、打印表并**卡下限**（低于下限这一步就失败），
  同时写出 `coverage-js.json`；`node e2e/run.cjs` 跑完后用 CDP 的 `Profiler.takePreciseCoverage`
  给出真实操作下 `static/js` 各文件的行覆盖率，并把 `coverage-js.json` 并进「合计」列
  （一行只要任一层执行到过就算覆盖），写出 `coverage-js-browser.json`（两个 JSON 都已 gitignore）。
  本机实测：**markdown.js 100.00%、annotations.js 100.00%**（jsunit 33.94% ∪ 浏览器 93.58%）、
  `app.js 66.76%`（剩下约 365 行是 git 各弹窗、上传、frp 状态面板、上一个/下一个稿件这些没点到的路径）。
  下限写在 `jsunit/coverage.cjs` 与 `e2e/run.cjs` 里，加用例抬高了数字就顺手把下限也提上去。
- **README 顶部的徽章**一共四枚：`CI` 是 GitHub Actions 原生状态；`Coverage Status` 是 **Coveralls 的实时徽章**
  （https://coveralls.io/github/zhongjie-cai/just-edit ）；`Go coverage` 与 `JS coverage` 是本地实测的精确数字，
  前者 = 整包语句覆盖率，后者 = `static/js` 三个文件按行加权的「合计」（jsunit 层与浏览器层取并集）。
  Coveralls 的数据由 CI 上传：`scripts/cover2lcov.cjs` 把 `coverage.out`（Go profile）和
  `coverage-js-browser.json`（JS 合并结果）转成标准 LCOV——Go 与 Node 都不出 LCOV，而现成的
  `gocov2lcov` 之类别的工具要在 CI 里 `go install`，不如自己写一个只用内置模块的（口径与
  `go tool cover -html` 一致：按块落行，块外的行不插桩）。两份 LCOV 各带 flag（`go-ubuntu` / `go-windows` /
  `js-ubuntu` / `js-windows`）以并行作业提交给 `coverallsapp/github-action@v2`，最后由 `coveralls-end` job
  发 `parallel-finished` 收尾，Coveralls 才把这次 build 显示出来。
  两枚手写数字的徽章会被 CI 核对：`node scripts/check-badges.cjs --go coverage.out`（test job）与
  `node scripts/check-badges.cjs --js coverage-js-browser.json`（e2e job），数字或颜色与实测不符就判红，
  并把可以照抄的新徽章行打印出来（阈值：≥95 brightgreen、≥85 green、≥70 yellowgreen、≥50 yellow，其余 orange）。
  容差分两档：Go 的 profile 是确定性的，必须逐位一致（±0.05）；JS 的数字来自浏览器 V8，CI 上的 Chrome / Edge 版本
  与操作系统都跟本机不同，行集会抖零点几个点，所以 JS 允许 ±1.0 —— 够抓到「徽章写错」与「覆盖率真跌了」，
  又不会因为 runner 换了个浏览器版本就变红。
- CI：`.github/workflows/ci.yaml` 在 `ubuntu-latest` 与 `windows-latest` 各跑一遍
  `gofmt -l` + `go vet` + `node --check static/js/*.js` + `node --test jsunit/*.test.cjs`（带覆盖率下限检查）+
  `go test -count=1 -gcflags=all=-l`，
  把覆盖率写进 step summary 并列出所有非 100.0% 的函数，闸门要求整包 = 100.0%（两个平台都是）。
- **浏览器端端到端测试**（`e2e/`，CDP 握手、夹具、怎么加用例与已知抖动都写在 `e2e/README.md`）：`node e2e/run.cjs` 自己起一份真 `just-edit` 二进制（临时稿件目录）
  加本机无头 Chrome / Chromium / Edge，用 Node 内置的 `WebSocket` 直接说 Chrome DevTools Protocol 点真实界面，
  零 npm 依赖、只连 127.0.0.1。**整套用例默认就开着登录跑**：服务带 `JUST_EDIT_LOGIN_USER` / `JUST_EDIT_LOGIN_PASS`
  （中文用户名 + 带空格的口令）起来，启动阶段先在真实表单里登录一次，所以每条用例都走带凭据的路径。
  23 条用例覆盖：首屏（遮罩 → 登录 → 列表填充）、加载稿件、选区标注条
  （出现 / 五个按钮文案 / 位于选区下方且不相交 / 换选区贴着新选区跟随 / `pointerdown` 不塌选区 /
  背景 alpha 与 `--menu-alpha` 一致 + 模糊）、点按钮落标注并同步顶栏类型、落盘与重载后还原、
  卡片「修改」（`created_at` 不变 `updated_at` 变）、标记解决与删除、编辑模式下不出标注条 + 保存写回磁盘
  （标题栏星号同时收回）、查找替换、主题与透明度（含 `localStorage` 与重载后仍生效）、
  并发保存被 409 挡下且侧栏显示「标注未保存」、导出（接口状态码与 `Content-Disposition` 的 RFC 5987 下载名、
  点按钮真的在下载目录落一份同名文件且**不发生页面导航**；`we;ird.md`、`第一章 稿件.md` 这种名字既不截断也不乱码，
  服务端只发 ASCII 兜底名、或干脆不发这个头时也有退路）、
  渲染安全（`javascript:` / `data:` / `vbscript:` 不成锚点也不成图片，按字面文本显示）与
  稿件内相对链接就地切稿件、登录对话框（遮罩挡住一切初始化、空提交与错口令各自的提示、
  未登录时页内 `fetch` 拿到**不带挑战头**的 401 并且 Promise 正常返回、用户名前后带空格也能登录、
  口令与 `Basic ` 头都不进 `localStorage` / `sessionStorage`）、凭据轮换（服务在同一端口重起换口令 →
  点一次「加载」就被 401 打回登录遮罩，再用新口令在真实表单里登录，正文 / 标注 / 状态栏全部恢复）、
  Git 克隆（没有 Git 账户时菜单里那一项藏着 → 在真实对话框里登录一次账户后露出；空地址不发请求；
  `file://` 被服务端 400 挡下并原样显示；不可达的 `https://…invalid` 走真 git，回 502、失败文案带「已撤销」，
  同时 Node 侧核对稿件根目录：没有 `.git` 残留、目录条目与用例开始前一字不差；清除凭据后菜单项又收起；
  克隆**进度**也被断言：被 400 挡下时进度区仍藏着，失败后进度区留着「本轮克隆：抓取远端 ｜ 已用 N 秒 ｜ 上限 10 分 0 秒」
  + 当前步骤 + git 原话 + 输出尾巴，Network 里能看到 `/api/git/clone-status` 被轮询过）、
  Git 远端操作的现场与「服务器日志 / 诊断」面板（菜单里那一项的文案与 title；面板三块「当前在跑的 Git 操作 /
  最近 Git 远端操作 / 服务器最近日志」都读真接口，recent 表里能看到上一条用例那次失败克隆（种类 / 远端 / 分类 / 用时）；
  日志区按 `?since=` 游标增量刷、自动滚到底、自动刷新可停、关掉模态必须停轮询；一次「跑满上限」的 push 用页内
  `fetch` 桩压成几秒（真等 5 分钟不现实），断言界面上「上限」「504」「timeout」的写法一字不差）、
  最后一条是全程零 console 错误。
   其中三条较新的用例钉的是这次的两个功能：正文水位（Node 侧直接改盘模拟「Obsidian 里改过」→ 保存被 409 拦下、
   盘上一字不动，弹窗三个出口各自的文案与后果，「仍要覆盖」不带水位重发，「载入服务器版本」前那次原生 confirm
   确实弹过，连续两次保存第二次不再 409，且这一轮没有多余的 `GET /api/file`）、上传带水位
   （说明行在「只挑文件、子目录与另存名都留空」时也要说话；水位 409 与「没勾覆盖」409 两句文案分开、都不动盘）、
   Git 单文件 diff（临时 `git init` + 一次基线提交：三列表头、整行可点、`+ / - / @@ / meta` 上色、
   diff 文本里的 `<script>` 与 `<img onerror>` 必须只是文本、3220 字符长行横向滚在块内不撑破布局、
   复制到剪贴板、深浅主题对比度 ≥ 4.5、只有切暂存区才带 `staged=1`、未跟踪 / 已删除 / 无差异三种状态文案，
   收尾把 `.git` 删干净）。
  跑法：`.\build.ps1 -Target e2e` / `./build.sh e2e`；需要 Node ≥ 21 与本机浏览器，
  `JE_E2E_BROWSER` 可强制指定浏览器可执行文件。已知抖动：无头页起手是未聚焦态，第一次程序化 `addRange`
  偶发不派发 `selectionchange`，脚本会重放同一段选区并把这件事记进观察记录，判定不受影响。
  CI 里的 `e2e` job 在 ubuntu（runner 自带 Chrome）与 windows（自带 Edge）各跑一次，失败会重跑一次再判红。
   两条跨平台的口径要记住：
   ① 用例 23 会在稿件根里临时 `git init`，收尾删 `.git` 时**必须按类型放权限**（目录 0777、文件 0666）——
   把目录也压成 0666 在 Windows 上看不出问题（NTFS 没有 Unix 执行位），在 Linux 上却让目录进不去，
   `rm` 直接 `Permission denied`，`.git` 与临时目录都删不干净；
   ② Linux 上 Chrome 的 `Browser.grantPermissions` 不接受 `clipboard-read` / `clipboard-write`，
   所以「复制 diff 文本」这一路在 Linux 只钉状态栏文案，读回剪贴板那步会记进观察记录并跳过
   （不是放宽断言，是那条能力在该平台不存在）。

## 目录结构

```
just-edit/                 全部 .go 都在同一个 package main，按职责分文件、不引子包
  README.md                使用与运维：跑起来、配置、登录、安全边界、接口与状态码、CI 与覆盖率徽章
  API.md                   接口参考：每条 REST 接口的入参 / 响应形状 / 下载头 / 状态码与错误语义
  DESIGN.md                设计与取舍：标注交互与定位、Markdown 渲染与链接分类、主题配色、Git 凭据流转、frp 实现
  DEVELOP.md               这份：测试六层、覆盖率怎么生成怎么卡线、徽章守护、构建脚本目标、目录结构
   HISTORY.md               留档：从上面四份文档里搬走的「实现经过、修前修后对照、版本更迭」原文。
                            它是**只写入**的归档：日常开发与改代码时不读它，也不把它的内容当作当前行为的依据；
                            当前行为一律以 README / API / DESIGN / DEVELOP 为准。
  main.go                  启动：参数/环境变量、日志装配（级别 / 文件 / 环形缓冲）、go:embed 静态资源、路由表、
                           withAccessLog(withRecovery(withCORS(withAuth(mux)))) 这条中间件链、
                            退出时的信号处理（Shutdown 上限 5s → 等监听 goroutine 收摊 → 收 frpc → Exit 0）、
                            `-root` 解析后落在文件系统根则拒绝启动、Git 仓库状态的失效与重探
   recovery.go              运行时兜底：withRecovery（handler panic → 500 JSON，stack 只进日志；头已发出就不二次发头；
                            http.ErrAbortHandler 原样上抛）+ recoveryWriter
  auth.go                  登录：-login / -password 与两个环境变量的优先级、HTTP Basic 中间件、/api/auth-status
  documents.go             稿件文件：数据模型（Range / Annotation）、目录列表（隐藏目录整棵 SkipDir、
                           根外符号链接不进列表）、读 / 写 / 上传（写盘 = 不重名临时文件 → Sync → Chmod → rename，失败不动原稿）；保留目录守卫 .just-edit 与 .git
  annotations.go           审阅标注：.just-edit/ 持久化读写（转义 + hash8 命名、旧编码读兜底与自动迁移、原子写）、增删改查接口（四条写接口都吃 ifSavedAt 水位、请求体卡 8 MiB）、导出 JSON / Markdown
  git.go                   Git：内存态凭据 + 自充一次性 credential helper + 状态 / 分支 / 提交 / 远端接口；
                           护栏三层 —— 单飞（409 busy：远端 + 克隆 + 本地 commit / checkout / branch 同一把锁）、
                           硬超时（504 timeout，到点按进程组杀整组）、低速看门狗，外加 GET /api/git/op-status 现场
  logging.go               日志基础设施：级别门（quiet/error/info/debug）、内存环形缓冲（最近 400 行，逐行脱敏）、
                           可选日志文件（超 2 MiB 轮转成 .1）、访问日志中间件、GET /api/logs
  childproc_unix.go        非 Windows（`//go:build !windows`）：Setpgid + 按进程组 SIGKILL、经 /proc 枚举孙进程、
                           容器 PID 1 的收尸（reapAdoptedZombies / reapPIDs）、目录属主 uid/gid（dirOwner）
  childproc_windows.go     Windows（`//go:build windows`）：没有 POSIX 进程组 → 只 Kill 直接子进程；
                           枚举与收尸是空实现，dirOwner 不报 uid/gid
  frpc.go                  frp 隧道监督：拉起 frpc、接管日志与连线判定、/api/frp/status、退出时收子进程
  frpc_guard_linux.go      Linux：带 PDEATHSIG 启动 frpc（fork 在永不退出的锁定线程上）
  frpc_guard_other.go      非 Linux：普通启动，退出只靠 SIGINT/SIGTERM/SIGHUP
  util.go                  小工具：JSON 响应、resolve() 路径解析（字符串层防穿越）、symlinkEscapeWith()
                           （物理层防穿越：往上找最近能 EvalSymlinks 的一段再比物理位置）、环境变量读取、地址显示
  pathcase_unix.go         非 Windows（`//go:build !windows`）：realWithin 按大小写**敏感**比物理路径
  pathcase_windows.go      Windows（`//go:build windows`）：realWithin 按大小写无关比（`c:\books` 与 `C:\BOOKS` 是同一条根）
  *_test.go                单元层：每个 .go 一份同名测试（util / main / documents / annotations / git /
                           git_http / git_clone / git_op / logging / frpc / frpc_guard_other / frpc_guard_linux / auth /
                           pathcase_unix / pathcase_windows）。
                           symlink_unix_test.go（`//go:build !windows`）用**真符号链接**端到端钉物理层守卫：
                           文件链、目录链、读写与上传、列表；Windows 侧建不出符号链接，同一条分支由
                           util_test.go / documents_test.go 打桩 `filepath.EvalSymlinks` / `symlinkEscape` 钉。
                           git_clone_test.go 与 git_op_test.go 没有同名的 .go，它们各锁一组行为：克隆 = 「四步流程 + 回滚现场 + 超时（504）+ 进度状态与
                           `clone-status` 接口」；git_op_test.go = 「单飞（409 busy：克隆 / 远端 / 本地 commit·checkout·branch 全在一把锁里，本地操作也进 op-status 历史）+
                           硬超时（504 timeout）+ `op-status` 现场形状 + 低速看门狗只加在会走网络的命令上」。
                           契约层：api_test.go +
                           api_helpers_test.go 用真 HTTP 打真路由表（挂 withCORS(withAuth(mux)) 链；生产链
                           最外层还多一层 withAccessLog，它只写日志、不改响应，所以契约层不挂它，
                           那部分用例在 logging_test.go 里）；集成层：integration_test.go 跨模块场景。
                           全部用 gomocker v2 打桩，见「测试与覆盖率」
   pathguard_fuzz_test.go   模糊测试层：resolve / inReservedDir / realWithin 三个纯守卫的不变量 + 种子语料
                            （32 / 18 / 11 条）；跑法与实测结论见「测试与覆盖率」里的模糊测试层一段
  scripts/                   仓库自己的小工具（只用 Node 内置模块）：check-badges.cjs 核对覆盖率徽章、
                             cover2lcov.cjs 把 Go profile 与 JS 合并结果转成 LCOV 交给 Coveralls
  jsunit/                    前端 JS 自测：load.cjs（用 node:vm 把浏览器脚本装进空 window）、
                             markdown.test.cjs / annotations.test.cjs / app-gitops.test.cjs（node --test，零 npm 依赖）、
                             coverage.cjs（把 NODE_V8_COVERAGE 聚合成行覆盖率并卡下限）、README.md（怎么跑、怎么写新测试）
  e2e/                       浏览器端到端：run.cjs（入口 + 23 条用例，走 CDP）、cdp.cjs（CDP 客户端与
                             端口 / 进程工具）、fixtures.cjs（夹具稿件）、README.md（怎么跑、怎么加用例）
  .github/workflows/       ci.yaml：ubuntu + windows 跑 gofmt / vet / node --check / node --test jsunit /
                           go test -gcflags=all=-l（卡整包覆盖率 = 100.0%），外加一个 e2e job 跑无头浏览器端到端
  go.mod                   唯一的第三方依赖只服务于测试（gomocker/v2 → gomonkey）；生产代码仍是纯标准库
  Dockerfile               多阶段构建（go:1.27 → alpine:3.25），镜像内含 git / git-lfs / frp；
                           ENTRYPOINT 固定为 /opt/just-edit，不设 ENV/CMD，配置靠 docker run 追加参数
  build.ps1              Windows 构建脚本：check / test / local / linux / docker / save，版本号取自 main.go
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
