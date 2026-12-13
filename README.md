# just-edit

面向长篇书稿的 Web 在线编辑与审阅工具。单二进制 Go HTTP 服务（零第三方依赖），
托管静态前端 + 提供文件读写、审阅标注、上传、导出与 Git 版本管理的 REST 接口，
适合放在远端做在线改稿 / 协作审阅。

## 功能

- 加载稿件：列出稿件根目录（`-root`）下的 `.md/.markdown/.txt`，下拉加载，前端渲染成类 Word 正文。
- 编辑 / 预览：一键切换，`Ctrl+S` 原子保存（先写 `.tmp` 再 `rename`）。
- 查找替换：`Ctrl+F` 面板，支持 查找下一个 / 替换 / 全部替换。
- 审阅标注：在预览区选中文字，按 批注 / 高亮 / 增补建议 / 删除标记 / 替换 五类打标注；
  右侧面板可 定位 / 标记解决 / 重新打开 / 删除；标注持久化到 `.just-edit/`，重新打开自动还原高亮。
- 一键导出：导出 JSON（含偏移、原文、批注、状态）或导出 MD（正文 + 末尾审阅批注索引）。
- 上传稿件：把本地 `.md/.json/.txt` 上传到指定子目录，支持重命名与同名覆盖（对应 `POST /api/upload`）。
- Git 版本管理：当稿件根目录本身是 git 仓库时，可在网页上 查看仓库状态、新建分支、切换分支、提交变更
  （对应 `/api/git/*`；通过系统 `git` 命令执行，不经 shell，分支/文件名做白名单校验）。

## 目录结构

```
just-edit/
  main.go
  go.mod
  Makefile
  .gitignore
  samples/demo.md
  static/
    index.html
    css/style.css
    js/markdown.js       轻量 Markdown 渲染器（自研，无外部库）
    js/annotations.js    审阅标注引擎（绝对文本偏移定位 / 还原）
    js/app.js            交互装配：加载/编辑/查找替换/标注/导出/上传/Git
```

## 运行

```bash
# 本地预览
go run . -root ./samples -addr :8080
# 浏览器打开 http://localhost:8080

# 编译部署
go build -o just-edit .
./just-edit -root /srv/books -addr 0.0.0.0:8080
```

也可用 `make run` / `make build`。远端暴露请务必前置 Nginx/Caddy 做 HTTPS + 鉴权；
代码已内置 CORS 与路径穿越防护，但没有账号体系，请勿裸奔到公网。

## Git 使用

- 启动时自动探测 `-root` 是否位于 git 工作树内，日志会打印 `gitRepo: true/false`。
- 若是仓库，顶栏 Git 菜单可用；若否，相关操作会提示“当前稿件目录不是 Git 仓库”。
- 建议把 `.just-edit/` 加入 `.gitignore`（本仓 `.gitignore` 已包含），避免标注文件混入稿件提交。

## 标注定位机制（关键）

标注以“渲染后纯文本序列的绝对字符偏移 `{start,end,text}`”存储，偏移只与可见文字有关、
与是否已被 `<span>` 包裹无关，因此同一稿件内容不变时可稳定还原。若在编辑器里大改了正文，
其后标注可能错位（基础版未做 diff 自动对齐，保留 `text` 字段供二次校正）。

## 接口一览

| 方法     | 路径                                        | 说明                                     |
| -------- | ------------------------------------------- | ---------------------------------------- |
| GET      | /healthz                                    | 健康检查                                 |
| GET      | /api/files                                  | 列出稿件                                 |
| GET/POST | /api/file?path=                             | 读取 / 保存稿件正文                      |
| GET/POST | /api/annotations?path=                      | 读取 / 覆盖标注                          |
| POST     | /api/annotations/add / update / delete      | 单条增改删                               |
| GET      | /api/export/json?path= /api/export/md?path= | 导出审阅结果                             |
| POST     | /api/upload                                 | 上传 MD/JSON/TXT（dir/rename/overwrite） |
| GET      | /api/git/status / branches                  | 仓库状态 / 分支列表                      |
| POST     | /api/git/branch / checkout / commit         | 新建分支 / 切换 / 提交                   |
