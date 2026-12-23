# jsunit —— 前端 JS 自测层（纯 Node，零 npm 依赖）

这一层在总文档里的位置：它怎么进 CI、覆盖率怎么算怎么卡见 [../DEVELOP.md](../DEVELOP.md)；被测的是 [../static/js](../static/js) 里的纯逻辑，界面行为由于只能真浏览器里测，交给 [../e2e/README.md](../e2e/README.md)。

跑法：

```powershell
node --test jsunit/markdown.test.cjs jsunit/annotations.test.cjs jsunit/app-gitops.test.cjs   # 直接跑
.\build.ps1 -Target jstest                                         # 走构建脚本（等价）
```

```bash
node --test "jsunit/*.test.cjs"   # Node ≥ 22 支持 glob 写法
./build.sh jstest
```

## 覆盖率（自动生成 + 卡下限）

```powershell
# 一步到位（build.ps1 / build.sh 的 jstest 目标就是这么做的）
$env:NODE_V8_COVERAGE = 'coverage-js-raw'
node --test --experimental-test-coverage jsunit/markdown.test.cjs jsunit/annotations.test.cjs jsunit/app-gitops.test.cjs
node jsunit/coverage.cjs coverage-js-raw --write     # 聚合 + 下限检查，低于下限退出码非 0
```

`coverage.cjs` 读的是 V8 精确覆盖率原始数据，按「行」重新聚合：口径是**只统计有内容的行**，
一行只要有任何字符落在 `count>0` 的最内层执行区间里就算覆盖。本机实测 `markdown.js` 行 / 函数都是 100%，
`annotations.js` 行 33.94%（未覆盖的就是 `textNodes` / `absOffset` / `rangeFromSelection` / `wrapRange`
这些 DOM 路径，由 `e2e/` 浏览器层补到 100%）。产物 `coverage-js.json` 已 gitignore，
`e2e/run.cjs` 会读它并给出两层合并后的「合计」列。

下限写在 `coverage.cjs` 顶部的 `FLOORS` 里。加用例把数字抬上去之后，记得同步把下限提上去——
它的价值是「删用例 / 跳过用例时会变红」，不是数字好看。

## 这一层测什么

只测**纯字符串进、纯字符串出**的规则：

- `static/js/markdown.js`：块级结构（标题 / 段落 / 围栏代码块 / 引用 / 有序无序列表 / 分割线）、
  行内语法（粗体 / 斜体 / 粗斜体 / 删除线 / 行内代码）、转义、`<br>` 规则、链接分类
  （外链带 `target=_blank rel=noopener`、`#锚点`、相对链接打 `data-md-link`）、
  以及安全边界：带可疑 scheme 的写法（`javascript:` / `data:` / `vbscript:` / `livescript:` / `file:` /
  `gopher:` / `blob:` / `chrome:` / `ftp:`，大小写都算）不生成 `<a>` 也不生成 `<img>`，整段按字面文本显示；
  `http(s)` / `mailto` / `tel` / `//host` 仍旧正常出外链。另一条钉的是「正文里出现裸 `\u0000`」：
  渲染器内部用 `\u0000<序号>\u0000` 给行内代码占位，正文里的 NUL 先一对一换成 `U+FFFD` 才不会撞车，
  用例同时断言**输出长度不变**（标注偏移就是靠长度对齐的）。
- `static/js/annotations.js` 里不依赖 DOM 的部分：`annIdFromEvent` 的命中判定（向上找 `.ann` 祖先、
  不越过容器）、`textLength` 的 **UTF-16 码元**计数口径（这就是标注偏移的定义本身，
  服务端契约也按这个口径存）、`renderAnnotations` 对畸形 `range` 的容忍。
- `static/js/app.js` 里不依赖 DOM 的部分（`app-gitops.test.cjs`）：app.js 在文件末尾把这几个纯函数
  挂到 `window.JE`（`opView` / `gitHint` / `gitErrText` / `diagActiveText` / `diagRecentHtml` /
  `logRowText` / `fmtDur` / `fmtAt` / `clipText`）。最要紧的是 `opView`：把 `GET /api/git/op-status`
  的快照折算成对话框里那几行时，「这份现场算不算我刚点的这一次」要看发起前记下的 `recent.length`
  基准 + 操作种类（`kind`）——判错一次，界面就会拿上一轮失败留下的现场冒充本轮，比什么都不显示更坑。
  远端操作失败时按 `category` 追加的那句中文指引、「本轮… ｜ 停在：第几步」这类文案，
  以及诊断面板三块的文案（recent 表逐字段 `esc()`、日志行「正文自带时间戳就不再拼一份」）也钉在这里。

顺带一提：装了 `app.js` 之后，`coverage.cjs` 的表里会多出 `app.js` 一行（这一层只碰得到它的纯函数，
百分之二十几）；**它的下限不在这里**，写在 `e2e/run.cjs` 顶部的 `JS_COV_FLOORS`（浏览器层实测），
`coverage.cjs` 的 `FLOORS` 里刻意不给 app.js 设线。

## 为什么不引 jsdom / Playwright

这个项目的原则是零第三方依赖，测试也一样：

- 假 DOM（jsdom）用来测选区与 `Range.surroundContents` 等于自证 —— 浏览器对 Selection、
  TreeWalker、代理对的真实行为它复现不了。需要真 DOM 的行为全部在 `e2e/` 里用真浏览器跑。
- Playwright / Puppeteer 要 npm 包 + 下载浏览器内核，而 `e2e/` 已经用 Node 内置的 `WebSocket`
  直连 Chrome DevTools Protocol 覆盖了同一批场景（19 条），没有引入依赖的必要。

## 怎么加用例

新建 `jsunit/<模块>.test.cjs`：

```js
const test = require('node:test');
const assert = require('node:assert/strict');
const { loadGlobals } = require('./load.cjs');

const MD = loadGlobals('markdown.js').MD;   // 取脚本挂到 window 上的全局
test('规则名', function () {
  assert.equal(MD.render('**粗**'), '<p><strong>粗</strong></p>');
});
```

`loadGlobals(name)` 用 `node:vm` 把 `static/js/<name>` 执行在一个只含 `window` 的空上下文里，
所以脚本只能测到它不碰 DOM 的部分。要测的行为一旦涉及 `document` / `Selection` / `getBoundingClientRect`，就挪到 `e2e/run.cjs` 里去，别在这里造假 DOM。

第二个参数 `loadGlobals(name, stubs)` 是给「脚本自己最后一行碰了一下 DOM」用的（`app-gitops.test.cjs`）：
`app.js` 那个 IIFE 收尾就有 `document.addEventListener('DOMContentLoaded', init)`，不给一个空壳它连装都装不完，
`window.JE` 也就挂不上来。所以那里传的是 `{ window: { MD: MD }, document: { addEventListener: function () {} } }`：

- `window` 里预置 `MD`：浏览器里 `markdown.js` 先于 `app.js` 加载，`app.js` 的 `esc()` 走的就是
  `window.MD.escapeHtml`，按同样顺序装，「recent 表会不会把 git 原话当 HTML 插进去」才测得到真话；
- `document` 只有 `addEventListener` 一个空函数，没有任何节点、没有任何行为。
  **别拿这个口子去测带 DOM 的逻辑** —— 那正是「在这里造假 DOM」，一律归 `e2e/`。
