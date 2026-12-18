# jsunit —— 前端 JS 自测层（纯 Node，零 npm 依赖）

这一层在总文档里的位置：它怎么进 CI、覆盖率怎么算怎么卡见 [../DEVELOP.md](../DEVELOP.md)；被测的是 [../static/js](../static/js) 里的纯逻辑，界面行为由于只能真浏览器里测，交给 [../e2e/README.md](../e2e/README.md)。

跑法：

```powershell
node --test jsunit/markdown.test.cjs jsunit/annotations.test.cjs   # 直接跑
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
node --test --experimental-test-coverage jsunit/markdown.test.cjs jsunit/annotations.test.cjs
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
  以及一条安全边界：带可疑 scheme 的写法（`javascript:` / `data:` / `vbscript:` / `livescript:`，
  大小写都算）不生成 `<a>` 也不生成 `<img>`，整段按字面文本显示。
- `static/js/annotations.js` 里不依赖 DOM 的部分：`annIdFromEvent` 的命中判定（向上找 `.ann` 祖先、
  不越过容器）、`textLength` 的 **UTF-16 码元**计数口径（这就是标注偏移的定义本身，
  服务端契约也按这个口径存）、`renderAnnotations` 对畸形 `range` 的容忍。

## 为什么不引 jsdom / Playwright

这个项目的原则是零第三方依赖，测试也一样：

- 假 DOM（jsdom）用来测选区与 `Range.surroundContents` 等于自证 —— 浏览器对 Selection、
  TreeWalker、代理对的真实行为它复现不了。需要真 DOM 的行为全部在 `e2e/` 里用真浏览器跑。
- Playwright / Puppeteer 要 npm 包 + 下载浏览器内核，而 `e2e/` 已经用 Node 内置的 `WebSocket`
  直连 Chrome DevTools Protocol 覆盖了同一批场景（15 条），没有引入依赖的必要。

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
所以脚本只能测到它不碰 DOM 的部分。要测的行为一旦涉及 `document` / `Selection` / `getBoundingClientRect`，
就挪到 `e2e/run.cjs` 里去，别在这里造假 DOM。
