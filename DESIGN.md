# 设计与实现说明

界面交互、标注定位、Markdown 渲染、Git 凭据与 frp 隧道这些地方的**取舍和坑**记录在这里。
怎么用、怎么部署、接口与状态码见 [README.md](README.md)；测试与构建见 [DEVELOP.md](DEVELOP.md)。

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

落盘位置：`<root>/.just-edit/<稿件相对路径的可读转义>.<hash8>.annotations.json`。
转义是百分号式（`/` → `%2F`，`< > : " \ | ? *`、`%`、空格与控制字符 → `%XX`，中文原样保留），
第一段命中 Windows 保留名时转义首字节（`CON.md` → `%43ON.md.…`），前缀超过 64 字节按字符边界截断；
`hash8 = sha256(小写化的相对路径) 前 4 字节十六进制`。例：`a/b.md` → `a%2Fb.md.5a05f1b2.annotations.json`。

前缀可逆（`%` 自身已转义），
`a/b.md` → `a%2Fb.md` 与 `a__b.md` → `a__b.md` 必然不同名；哈希后缀兜住两件事：
超长路径被截断后仍可区分，以及大小写不敏感卷上 `A.md` 与 `a.md` 本来就是同一篇稿件（哈希按小写算，两者仍归一个文件）。
旧编码的文件**不会失联**：读侧先试新名，没有就兜底读旧名并记一行日志；任何一次成功写盘都落到新名并删掉旧文件
（新名在 `.annotations.json` 前恒有一段 `.<hash8>`，与旧名可证不相等，不会误删刚写的文件）。
读取时会容忍文件开头的 UTF-8 BOM，手工用 Windows 编辑器改过标注文件也不会解析失败。
写盘走「同目录不重名临时文件（`os.CreateTemp`）→ `Write` → `Close` → `Chmod 0644` → `rename`」，
中途失败只清自己的临时文件，原 JSON 一字不动（进程被杀、磁盘满都不会留下半截标注文件）。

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

## 正文水位：为什么是内容哈希而不是时间戳

稿件正文的并发保护走乐观锁：读时给 `X-Content-Hash`（正文 SHA-256 的小写 hex），保存时带 `If-Content-Hash`，
不符就 `409` 且不写盘。选内容哈希有两个理由：一是它对「外部编辑器改了一个字节」一定敏感，时间戳不是
（本项目实测：连续写入里有相当比例的 mtime 原样不动，拿它当水位会偶发漏判）；
二是哈希跨进程、跨机器都成立，时间戳只在同一台机器的时钟上有意义。
写成功后响应直接回新哈希，客户端不必为拿水位再读一次文件。
「写完复核失败」这种兜底情形下 `contentHash` 是空串而不是猜测值：那一刻对盘上内容没有把握，
而假哈希会被客户端当成真水位存进下一轮，等于把错误锁进乐观锁本身；空串是明确的「不知道」，
客户端据此退化为不带比对的保存。
标注侧的水位用文件 mtime（`savedAt`），与正文水位是两套独立机制：改正文不会让标注写入失败，
写标注也不会让正文保存失败（`integration_test.go` 里钉着这条隔离）。

## 预览支持的 Markdown 子集

自研渲染器（`js/markdown.js`）覆盖长篇书稿够用的子集，**无第三方库**：

- 支持：1–6 级标题、粗体 / 斜体 / 粗斜体、`~~删除线~~`、行内代码、围栏代码块（带语言标记）、
  引用、无序列表（`- * +`）、有序列表、分割线、链接（外链带 `target="_blank" rel="noopener"`，
  相对链接见下一节）、图片、段落、行尾两个空格换行。
- 行内代码的内容**不做任何二次解析**：`` `a * b * c` ``、`` `[x](y.md)` `` 都按字面显示，
  不会被拆成粗体或链接（围栏代码块同理，块内一律转义）。
- 不支持：表格、任务列表、脚注、嵌套 / 多级列表。需要时请改写正文或扩展该渲染器。

## 预览里的链接与稿件跳转

正文里的 `[文字](href)` 按 href 分四类处理：

- **可疑协议**：不在下面白名单里、又带 scheme 的写法（`javascript:` / `data:` / `vbscript:` /
  `livescript:` / `file:` / `blob:` …，大小写都算）**不生成链接，也不生成图片**，整段按字面文本显示。
  这一层必须在渲染器里挡：`app.js` 虽然会拦住稿件内链接的左键点击，但中键点击、Ctrl+点击和
  「复制链接地址」都不经过它，浏览器会自己按 `href` 行动。
- **外链**（`http:` / `https:` / `mailto:` / `tel:` / `//host`）：新窗口打开，带 `rel="noopener"`。
  `ftp:` 不在外链白名单里，按「字面文本显示」那一档处理：主流浏览器已经移除或弱化 `ftp` 支持，
  点了多半只是打不开，而「能点开的陌生地址」本身就是钓鱼面；后端本来就不接受 `ftp://` 的仓库地址，
  前后端口径一致。
- **NUL 字符**：渲染前把正文里的 `\u0000` 一对一换成 `U+FFFD`（渲染器内部拿 `\u0000<序号>\u0000`
  给行内代码占位，正文里的裸 NUL 会在还原时被当成占位符）。替换严格等长，所以
  **标注偏移不受影响**；预览里看到的是替换符，而不是一个隐形又会影响选区的字符。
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

## Git 登录与凭据

私有 HTTPS 远端（GitHub / GitLab / Gitea 等）要推送或拉取，就得给 git 一份账号 / 令牌。
本工具采用「网页手动登录 + 服务器内存态凭据」的做法，顶栏「Git ▾」里有四个入口：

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

## 提交身份：为什么用 `-c` 而不是 `git config`

`git commit` 需要作者身份（`user.name` + `user.email`）。容器里几乎必然没有：镜像里没有 `~/.gitconfig`，
卷里的仓库通常也没写 local 配置，于是 git 直接报
`Author identity unknown … unable to auto-detect email address (got 'root@079ffc90967f.(none)')` ——
一行对使用者毫无 actionable 信息的天书。

做法：内存里存一份**提交身份**（`gitIdentity`，与凭据同样不落盘），提交时给那一条命令加
`-c user.name=… -c user.email=…`。设置入口两个：网页 Git 菜单 →「提交身份…」，
或环境变量 `JUST_EDIT_GIT_EMAIL`（必需）与 `JUST_EDIT_GIT_NAME`（可省；只给 name 不给 email 会在启动日志里
警告并忽略 —— 归因靠 email，我们不给它编一个）。

`name` 与 `email` 不是一回事，所以补法也不同：**email 是归因地址**（GitHub 之类还会拿它把提交关联到账号），
猜错了只能改写历史修，所以必须由人来给；**name 只是提交里的显示名**，怎么改都不影响归因，
于是允许留空，按「登录账户名 → email 的 @ 前面那段」补，`nameSource`（`explicit` / `account` / `email-prefix`）
随 `cred-status` 回给界面，让用户看得见这次到底用了谁的名字。
存的时候**存原始值**（留空就是空），到用的时候才补：这样他后来换了登录账户，提交里的名字会跟着变，
而不是把补出来的那一份冻在内存里。

顺带说明为什么不走 git 自带的 `GIT_AUTHOR_NAME` / `GIT_AUTHOR_EMAIL`：实测只给这两个不够，
git 会改报 `Committer identity unknown`，要作者 + 提交者**四个**变量才凑齐；而 `-c user.name/user.email`
一次把两边都定下来，所以这里只有两个环境变量要填。

为什么不选别的几条路：

- **`git config --global`**：写的是容器里的全局状态，换镜像 / 换容器就没了，而且会**改变同一容器里所有仓库**
  的 git 行为。用户只想要这一次提交，不该收到一个看不见的持久副作用。
- **写仓库 local 配置（`git config user.email …`）**：那是往用户稿件树里的 `.git/config` 动手脚 —— 超出本程序
  声明的写入面（稿件正文 + `.just-edit/`），而且会被他同步 / 打包 / 提交走，事后很难发现。
- **替他造一个身份**（比如拿登录用户名拼 `xxx@users.noreply.github.com`）：登录身份是**认证**用的，
  未必是**作者**（机器账号 / CI token 很常见）；拼出来的邮箱会把工作归到错的地址上，
  而提交作者一旦写下就只能改写历史来修。宁可让他填一次。
- **不报错、静默失败**：git 自己就会失败，我们做的是把它的失败**翻译**成能照着做的指引：
  分类成 `400 / category:"identity"`，`error` 前面拼一段中文（网页在哪填、服务器上怎么配、容器里用哪两个环境变量），
  后面照旧附上 git 的原话（脱敏 + 截断后的同一份文本）。

字段规则之所以收紧（`name` 禁换行 / 引号 / 尖括号 / 反斜杠，`email` 要求恰好一个 @ 且无空白），
是因为这些值会进 git 的 config 解析器；不做 RFC 级邮箱校验，内网常见 `编辑@git.local` 这种形状也要能用。

验证方式（真跑，不是推理）：容器里把仓库属主留成 root、进程降到 uid 12345（顺带复现 dubious ownership），
`HOME` 下没有 gitconfig：不带身份提交 → 拿到上面那条 400 与中文指引；
`POST /api/git/ident` 设好之后提交 → 200，`git log -1 --format="%an <%ae>"` 是 `张三 <zhangsan@example.com>`；
`grep user.name .git/config` 什么都没有（证明没往盘上写）；两个字段清空后再提交 → 又回到指引那条。
另外单独跑三种预置组合（同样是 uid 12345、无 gitconfig）：
① 只给 `JUST_EDIT_GIT_EMAIL`（没有账户）→ 提交成功，作者是 `only-prefix <only-prefix@example.com>`（email 前缀）；
② 给账户 + 只给 email → 作者是 `caizh <caizh@example.com>`（账户名），`cred-status` 里 `nameSource:"account"`，
`.git/config` 里 `user.name` 出现 0 次；
③ 只给 name 不给 email → 启动日志给出警告并忽略，提交仍走「缺身份」那条 400 指引；
④ 只给 email 预置 + 在网页里把 name 填上 → `nameSource:"explicit"`，作者是填的那一份。
（同一批里还量过只给 `GIT_AUTHOR_NAME/EMAIL` 不够：git 改报 `Committer identity unknown`。）

## 容器里的「可疑所有权」（dubious ownership）

git 2.35.2 起会比对**仓库属主的 uid** 与当前进程 uid，不一致就直接拒绝干活：
`fatal: detected dubious ownership in repository at '/opt/data'`。NAS 把卷挂进容器时这几乎是必然 ——
卷里目录的属主是设备自己的 uid（群晖 / 威联通常见 1023、1000），镜像里的运行用户是另一个；
**这条看的不是权限**，所以「我在 NAS 上已经给了读写权限」并不能绕过它。

做法（`git.go` 的 `safeDirArgs` / `dubiousOwnershipPath` / `runGitCmd`）：

- 每条 git 命令都自带 `-c safe.directory=<rootDir 的绝对路径>`，作用范围就是操作者自己配的那个稿件根。
  **不用 `safe.directory=*`**：那等于把这条保护整个关掉，而这台机器上跑的往往是一台公网可达的服务。
  也不用 `git config --global --add safe.directory …`：那会改容器里的全局配置，换容器 / 换镜像就没了，
  还会污染同一容器里的其它 git 操作。
- `-root` 是某仓库的**子目录**时（README 里说这种情况也算 `gitRepo: true`），git 点的是上层那个工作树根，
  只白名单 `rootDir` 不够。于是解析 git 自己给出的文案里的路径（`… in repository at '<路径>'`），
  按**它点名的那一个**再补一条并重试一次 —— 一次为限，且路径来自 git 的输出而不是用户输入，
  不会变成「让请求方指定任意路径加白名单」的口子。
- 补救发生时打一行日志（只写路径，不写凭据），部署侧能看出「为什么第二次才成功」。
- `runGit` 与 `runGitAuth` 都汇到 `runGitCmd`，所以启动探测（`rev-parse --is-inside-work-tree`）、
  状态面板、fetch / pull / push、克隆与凭据助手用的都是同一套参数，不存在「某条路忘了加」。

验证方式（不靠猜）：在一个 Linux 容器里把目录属主留成 root、权限 `777`，用 `setpriv --reuid=12345` 跑：
裸 `git rev-parse --is-inside-work-tree` 复现上面那句 fatal；换成 `just-edit` 同一 uid 启动，
日志即 `gitRepo: true`，`/api/git/status` 能给出 `branch` / `changes` / `recent`。
同一 uid 下跑克隆（远端用不可达的 `.invalid`）也走完 `init` + `remote add` + `fetch`，失败后 `.git` 被撤销。
部署侧更干净的替代办法是把容器跑成卷属主那个用户（`--user 1023:100`），见 README「容器部署」。

## 单文件 diff：只读、不动仓库

`GET /api/git/diff?path=…[&staged=1]` 给「改动清单里点一行看差异」用，三条口径是刻意的：

- **不进单飞锁、不加硬超时**：护栏（`remoteOps`）保护的是「会改仓库或要走网络」的命令，diff 两条都不占；
  它也不往 `op-status` 的历史里写条目，否则看 diff 会把「刚才那次 push 成没成」的现场冲掉。
- **交给 git 的 pathspec 一律带 `:(literal)` 前缀**：HTTP 侧的 `resolve` 只管路径归属，管不到 git 的
  pathspec glob —— 不加这一层，`?path=*.md` 会把整个仓库的 diff 捞出来，还谎报 `file=*.md`。
  同一份校验也用于提交接口的 `files`（`safeGitPathspec`）。
- **未跟踪文件由服务端自己拼 diff**：git 对未跟踪文件不出 diff，界面却恰恰最需要看它（新写的稿件）。
  拼的是标准形状（`--- /dev/null` / `+++ b/<path>` / `@@ -0,0 +1,N @@`），末尾无换行按 git 的写法补
  `\ No newline at end of file` 并把这半行计入 N —— 不替用户补换行（那等于悄悄改稿件），
  也不省掉它（否则前端会把最后一行当完整行回写，多出一个字节）。
- **脱敏先于截断，截断保留头部**：diff 正文先过 `redactCred`（稿件里贴了带令牌的 URL 也会被抓走），
  再按 200 KiB 截断；保留头部是因为 diff 从上往下读才有意义（`capGitOut` 那种「留尾部」对日志合适、对 diff 不合适）；
  截断点落在 UTF-8 字符中间时整字符退掉，保证 JSON 里不出现半截字符。
  `bytes` 给的是脱敏后、截断前的总量，另配 `truncatedBytes` 说明被丢掉多少，界面一句「另有 N 字节未显示」就够。

## 克隆：为什么不是 `git clone .`

需求是「把远程仓库装进当前工作目录」，而这个目录就是 `-root`（稿件根）。直觉写法 `git clone <url> .` 在这里几乎必挂：
`-root` 基本不可能为空（启动时就会建 `<root>/.just-edit/` 存标注，用户也早有稿件），git 直接拒绝
`destination path '.' already exists and is not an empty directory`；就算成功，`.git` 也在根目录里 ✓ —— 但它一次都不肯帮忙。

所以走等价的四步，效果一样且更安全：

1. `git init`（`.git` 直接落在 `-root` 下，正是要求的「克隆后的根目录就是当前工作目录」）；
2. `git remote add <remote> <url>`（`remote` 默认 `origin`，名字走 `safeRemoteName` 白名单）；
3. `git fetch --prune --progress <remote>` —— 这一步 `useAuth=true`，所以网页里配好的那份内存凭据
   会被一次性 credential helper 喂给 git，与 pull / push 完全同一条路径；`--progress` 是被显式要求的，
   见下一节；
4. `git branch -r` 选分支（指定 > 远端默认指针 `origin/HEAD -> …` > 唯一分支；多分支又没默认值就要求用户指定），
   再 `git checkout -b <分支> --track <remote>/<分支>`。

关键取舍：

- **已有稿件优先于「克隆成功」**。第 4 步如果与目录里已有文件同名冲突，git 会拒绝检出并列出清单
  （`would be overwritten` → 归类 409 / conflict）。我们不做 `--force`、不做 `reset --hard`：
  悄悄把用户的稿子盖掉是不可接受的失败方式。
- **回滚分两种现场**。前三步失败时工作目录里还没被写入任何仓库文件，于是删掉刚建的 `.git`，
  现场回到克隆前（响应里写明「已撤销」）；`checkout` 失败时仓库已经 init + fetch 好了，
  删 `.git` 只会让现场更难查，所以保留，让用户在 Git 菜单里继续 fetch / 切换。
- **绝不覆盖已有仓库**：进入 handler 时先 `os.Stat(<root>/.git)`，存在就 409（哪怕启动时 `git rev-parse`
  探测说不是仓库 —— 例如空壳 `.git`）。`undoGitInit` 只在「本次自己 init」的路径上调用。
- **地址校验是安全边界**，不只是体验：`ext::sh -c …` 是 git 的扩展传输，等于让服务端执行任意命令；
  `file://` 会把机器上任意本地仓库拷进可下载的稿件目录；地址里带 `user:token@` 会把口令写进日志与 `.git/config`。
  因此只承认显式 `http(s)://`，并在 authority 段拒绝 `@`；scp 式 `git@host:path` 与 `ssh://` 直接被拒 ——
  本程序的凭据路径本来就只支持 HTTPS（见「Git 登录与凭据」）。
- 成功后把 `isGitRepo` 置 true（与启动探测同一个变量），菜单里「克隆」收起，`fetch / pull / push` 才真的可用；
  前端随后重取稿件列表 —— 克隆带进来的稿件是新生效的内容。

## 克隆进度与超时

大仓库、慢网络、被防火墙半死的远端，都会让「点开始克隆之后什么都看不到」变成最难用的一种失败：
用户既不知道有没有成功，也不知道要不要再等。所以克隆有一条**可见的**进度与**确定的**上限。

- **进度从 git 的输出来，不猜**。`fetch` 显式加 `--progress`：git 只在「stderr 是终端」时默认打百分比，
  我们收的是管道，不加就没有任何进度文本（实测同一个本地远端：不加 `--progress` 时百分比行数 0，
  加上 22 行）。进度行按 `\r` 与 `\n` 双分隔切段，只把**最后落下的那段**当当前进度 ——
  否则界面会堆满同一步的覆写历史。
- **stdout 也喂给进度**（只转行、不进「完整 stderr 文本」那份缓冲）：「Initialized empty Git repository…」
  「Switched to a new branch…」这类每一步的说明，不同 git 版本 / 平台会写到不同的流上
  （本机 Windows git 2.33 的 `git init` 就把它写在 **stdout**）。两路都收，界面才与平台无关。
- **状态放内存，前端轮询**（`GET /api/git/clone-status`，800ms 一次）而不是 SSE / WebSocket：
  这个服务对外只有一问一答的 JSON，加流式通道要处理 flush、断线重连、登录头怎么带，
  还容易被中间的反代缓冲成「看不到进度」。克隆进度一秒才变一次，轮询够用且实现面小得多。
  快照字段：`active / done / attempt / phase / percent / line / log[] / elapsedMs / sinceLineMs / timeoutMs / error`。
  里面**没有**仓库地址（地址里可能带用户粘贴过的凭据痕迹），也没有 git 命令行细节。
- `attempt` 是一次克隆的序号：前端在发起前先读一次，之后只渲染 `attempt` 比它大的现场。
  这样「上一轮克隆留下的输出」不会在新请求被服务端**校验阶段**（400 / 409）挡掉时冒充本轮进度。
  收尾时前端还会再读一次状态：一两秒就失败的克隆，轮询周期内来不及看到，但「停在哪一步 + git 原话」必须看到。
- **对话框关掉也继续**：POST 还在挂着的时候轮询照常，进度会镜像到状态栏，等它结束刷新稿件列表。
  同一进程同时只允许一个克隆（进度只有一份；并发会显示出一锅粥的数字）→ 第二条 POST 直接 409。
- **上限**：`JUST_EDIT_GIT_CLONE_TIMEOUT`，默认 10 分钟；写 `10m` / `90s` / `1h30m` 或裸秒数 `600` 都认，
  这份预算是**整次克隆**一份（`begin` 时就定死截止点，各步只拿剩余时间；预算耗尽后下一步连进程都不起）——
  否则「最长 10 分钟」会变成最坏 5 × 10 分钟，跟用户理解的不是一回事。
  `0` 或负数 = 不限。实现是 `exec.CommandContext`，到点杀进程，错误里带 `context.DeadlineExceeded`，
  上层据此回 **504** 并在文案里写清「超过多久未结束、怎么调」。
  超时后的回滚与「普通失败」同一策略：`checkout` 之前删掉刚建的 `.git`，`checkout` 阶段保留（东西已经抓下来了）。
- 抓取失败时进度状态里也留着 git 的原话（`Could not resolve host` / `The remote end hung up unexpectedly`），
  所以就算响应还没到，用户看到的也是 git 说了什么，而不是一个转圈的按钮。

## frp 隧道：启动时发生了什么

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

## frp 隧道：退出时不留孤儿（Linux / 容器）

frpc 是本进程的子进程。Linux 下有两层保证，覆盖「正常退出」与「被强杀」两种情况：

1. **信号（主动收）**：收到 SIGINT / SIGTERM（Ctrl+C、`docker stop`、systemd）/ SIGHUP（终端断开）后，
   次序固定为 `http.Server.Shutdown`（在途请求最多 `gracefulShutdownTimeout` = 5 秒收尾，超时也照序走，
   宁可掐掉一个卡死的请求也不留一个不肯退的进程）→ 等监听 goroutine 收摊 → 给 frpc 发 **SIGTERM**
   （frpc 自己处理它，隧道干净断开，frps 侧不会留半开连接），2 秒内没退再 `Kill` → `os.Exit(0)`。
   日志里的 `frpc terminated by SIGTERM (pid …)` 表示子进程已确认退出。
   `ListenAndServe` 在 goroutine 里跑；Shutdown 之后必须等 `<-serveDone` 再跑清理，
   否则监听可能还没停进程就退出了，
   「监听到底起没起」在测试里也会变成取决于调度器的问题。
2. **内核兜底（PDEATHSIG）**：拉起 frpc 时设 `prctl(PR_SET_PDEATHSIG, SIGTERM)`，主进程一消失
   （`kill -9`、OOM killer、崩溃都算）内核就立刻给 frpc 发 SIGTERM。实现细节见 `frpc_guard_linux.go`。
3. 服务自身启动失败（例如端口被占）时也会先收 frpc 再退出，不会留下「服务没起来、隧道却在跑」。

`/api/frp/status` 的完整字段与取值见 [API.md](API.md)；其中 `guard` 字段说明当前兜底强度：`pdeathsig`（Linux，含第 2 条）/ `signals-only`（其它平台）。
Windows / macOS 不做额外兜底，只有第 1、3 条生效：直接强杀主进程（`taskkill /F`、`Stop-Process -Force`）
仍可能留下 frpc，需要手工清理 `taskkill /IM frpc.exe /F`；
Linux 下用 `pkill frpc`。
