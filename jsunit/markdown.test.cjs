// jsunit/markdown.test.cjs —— Markdown 渲染器的 JS 自测（node:test，零依赖）。
//
// 这一层负责「纯字符串进、字符串出」的规则：块级结构、行内语法、转义、链接分类，
// 以及一条安全钉桩：正文里写的 `[x](javascript:…)` 之类绝不能变成可点的锚点。
// 需要真 DOM 的东西（选区偏移、给正文包 span）不在这里，走 e2e/ 的真浏览器。

const test = require('node:test');
const assert = require('node:assert/strict');
const { loadGlobals } = require('./load.cjs');

const MD = loadGlobals('markdown.js').MD;

test('escapeHtml 把五个危险字符都换成实体', function () {
  assert.equal(MD.escapeHtml(`<a href="x">&'`), '&lt;a href=&quot;x&quot;&gt;&amp;&#39;');
  assert.equal(MD.escapeHtml('普通中文 & 符号'), '普通中文 &amp; 符号');
});

test('段落：空行分段，段内换行保留', function () {
  assert.equal(MD.render('a\nb\n\nc'), '<p>a\nb</p>\n<p>c</p>');
  assert.equal(MD.render(''), '');
  assert.equal(MD.render(null), '');
  assert.equal(MD.render(undefined), '');
});

test('CRLF 与裸 CR 都先归一成 LF，不产生空段落', function () {
  assert.equal(MD.render('a\r\nb\rc'), '<p>a\nb\nc</p>');
});

test('标题 1~6 级带行内解析，第七个 # 起不算标题', function () {
  const out = MD.render('# 一级 **粗**\n\n###### 六级');
  assert.match(out, /^<h1 id="h-0">一级 <strong>粗<\/strong><\/h1>/);
  assert.match(out, /<h6 id="h-2">六级<\/h6>$/);
  assert.equal(MD.render('####### 七级'), '<p>####### 七级</p>');
});

test('围栏代码块：lang 记在 data-lang，块内一律不解析、并整体转义', function () {
  const out = MD.render('```go\nfunc main() {\n  fmt.Println("<script>")\n}\n```\n');
  assert.match(out, /^<pre class="codeblock" data-lang="go"><code>/);
  assert.ok(out.includes('fmt.Println(&quot;&lt;script&gt;&quot;)'), '块内 HTML 必须被转义：' + out);
  assert.ok(!out.includes('<strong>'), '块内行内语法不该被解析');
});

test('围栏代码块里的 ** 与 # 不会打断代码，未闭合的围栏走到文件尾', function () {
  assert.match(MD.render('```\n**不是粗体**\n# 不是标题\n```'), /<code>\*\*不是粗体\*\*\n# 不是标题<\/code>/);
  // 没写结束围栏：内容仍然进 <pre>，不会被当段落吐出去
  const open = MD.render('```\nlet x = 1');
  assert.match(open, /^<pre class="codeblock" data-lang=""><code>let x = 1<\/code><\/pre>$/);
});

test('分割线认 --- *** ___ 与带空格写法；列表行不误判', function () {
  assert.equal(MD.render('---'), '<hr>');
  assert.equal(MD.render('* * *'), '<hr>');
  assert.equal(MD.render('___'), '<hr>');
  assert.ok(!MD.render('- 一项').includes('<hr>'));
});

test('引用：连续 > 行合成一个 blockquote，> 后只吃掉一个空格', function () {
  // 钉住现有口径：`>   x` 里的多余空格会保留（渲染时是段落内文本，不影响显示）
  assert.equal(MD.render('> 第一行\n>   第二行'), '<blockquote>第一行\n  第二行</blockquote>');
});

test('列表：- * + 三种无序、数字有序，列表项内做行内解析，遇到别的行就结束', function () {
  assert.equal(MD.render('- a\n* b\n+ c'), '<ul><li>a</li><li>b</li><li>c</li></ul>');
  assert.equal(MD.render('1. 一\n2. **二**'), '<ol><li>一</li><li><strong>二</strong></li></ol>');
  assert.equal(MD.render('- a\n\n段落'), '<ul><li>a</li></ul>\n<p>段落</p>');
});

test('行内：粗体、斜体、粗斜体、删除线、行内代码', function () {
  assert.equal(MD.render('**粗**'), '<p><strong>粗</strong></p>');
  assert.equal(MD.render('a *斜* b'), '<p>a <em>斜</em> b</p>');
  assert.equal(MD.render('***并粗***'), '<p><strong><em>并粗</em></strong></p>');
  assert.equal(MD.render('~~删~~'), '<p><del>删</del></p>');
  assert.equal(MD.render('`a < b`'), '<p><code>a &lt; b</code></p>');
  // 代码里的星号不该再被当粗体
  assert.equal(MD.render('`** literal **`'), '<p><code>** literal **</code></p>');
  // 代码里的链接语法也不该被当链接（渲染器注释里承诺过，实现补上后才成立）
  assert.equal(MD.render('`[x](y.md)`'), '<p><code>[x](y.md)</code></p>');
  // 一段里既有代码又有粗体：两边都按各自规则走
  assert.equal(MD.render('看 `a*b` 里的 **粗**'), '<p>看 <code>a*b</code> 里的 <strong>粗</strong></p>');
});

test('图片：alt、src、可选 title', function () {
  assert.equal(MD.render('![图一](img/a.png)'), '<p><img src="img/a.png" alt="图一"></p>');
  assert.equal(MD.render('![](img/a.png "标题")'), '<p><img src="img/a.png" alt="" title="标题"></p>');
});

test('链接分类：外链新窗口并加 rel=noopener，锚点页内，相对链接打 data-md-link', function () {
  assert.equal(
    MD.render('[站内](https://example.com/a)'),
    '<p><a href="https://example.com/a" target="_blank" rel="noopener">站内</a></p>'
  );
  assert.equal(MD.render('[mail](mailto:a@b.c)'), '<p><a href="mailto:a@b.c" target="_blank" rel="noopener">mail</a></p>');
  assert.equal(MD.render('[协议相对](//cdn.example.com/x)'), '<p><a href="//cdn.example.com/x" target="_blank" rel="noopener">协议相对</a></p>');
  assert.equal(MD.render('[本节](#h-0)'), '<p><a href="#h-0">本节</a></p>');
  assert.equal(MD.render('[二章](ch02.md)'), '<p><a href="ch02.md" data-md-link="1">二章</a></p>');
  assert.equal(MD.render('[带题](up/../index.md "回到上面")'), '<p><a href="up/../index.md" data-md-link="1" title="回到上面">带题</a></p>');
  // href 里带空格就不是链接，原样留成文本
  assert.equal(MD.render('[空格](a b.md)'), '<p>[空格](a b.md)</p>');
});

test('行尾两个空格 = <br>', function () {
  assert.equal(MD.render('第一行  \n第二行'), '<p>第一行<br>\n第二行</p>');
});

// ---------- 安全钉桩：正文里写的危险协议不能变成可点链接 ----------

test('危险协议链接不生成锚点，原文按文本显示（大小写绕过也挡）', function () {
  for (const src of [
    '[点我](javascript:alert(1))',
    '[点我](JavaScript:alert(1))',
    '[点我](JaVaScRiPt:alert(1))',
    '[点我](java\tscript:alert(1))',
    '[点我](data:text/html;base64,PHNjcmlwdD4=)',
    '[点我](vbscript:msgbox(1))',
    '[点我](livescript:alert(1))'
  ]) {
    const out = MD.render(src);
    assert.doesNotMatch(out, /href\s*=\s*["']?\s*(javascript|data|vbscript|livescript)\s*:/i, '输出了可点锚点：' + out);
    assert.ok(!out.includes('<a'), '不该出现 <a> 标签：' + out);
  }
  // 仍然是可见文本，用户能看出稿件里写了这么个东西
  assert.match(MD.render('[点我](javascript:alert(1))'), /点我/);
});

// ftp: 已从 SAFE_URL_RE 白名单里摘掉：它既进不了「外链（新窗口）」分支，
// 也会被 SCHEME_RE 判成可疑 scheme，最终按字面文本留在正文里。
test('ftp: 不再算外链：不生成可点锚点，可见文本一字不差且长度不变', function () {
  for (const src of [
    '[文件](ftp://files.example.com/x)',
    '[文件](FTP://files.example.com/x)' // 大小写也挡
  ]) {
    const out = MD.render(src);
    assert.doesNotMatch(out, /href\s*=\s*["']?\s*ftp\s*:/i, '输出了 ftp 外链：' + out);
    assert.doesNotMatch(out, /<a\s/i, '不该出现可点锚点：' + out);
    assert.ok(!out.includes('<a'), '不该出现 <a> 标签：' + out);
    assert.equal(out, '<p>' + src + '</p>', '整段该原样留成可见文本：' + out);
    // 镜像偏移钉桩：可见文本既不变短也不变长，只多出 <p></p> 这对标记
    assert.equal(out.length, src.length + '<p></p>'.length, '长度漂了：' + out);
  }
  // 图片侧同理：ftp 的 src 也不该渲染成 <img>
  const imgOut = MD.render('![图](ftp://files.example.com/a.png)');
  assert.ok(!imgOut.includes('<img'), 'ftp 不该生成 img：' + imgOut);
  assert.equal(imgOut, '<p>![图](ftp://files.example.com/a.png)</p>', 'ftp 图片写法应原样留成可见文本：' + imgOut);
});

test('scheme 表：可疑协议一律不成 href，正常协议照常是外链', function () {
  for (const scheme of ['javascript:', 'data:', 'vbscript:', 'file:', 'gopher:', 'ftp:', 'blob:', 'chrome:']) {
    const src = '[x](' + scheme + 'payload/a)';
    const out = MD.render(src);
    assert.doesNotMatch(out, /href\s*=/i, scheme + ' 生成了 href：' + out);
    assert.doesNotMatch(out, /<a\s/i, scheme + ' 生成了锚点：' + out);
    assert.equal(out, '<p>' + src + '</p>', scheme + ' 应整段按字面文本渲染：' + out);
    const img = MD.render('![x](' + scheme + 'payload/a)');
    assert.doesNotMatch(img, /src\s*=/i, scheme + ' 生成了 img src：' + img);
  }
  for (const href of [
    'http://example.com/a',
    'https://example.com/a',
    'mailto:a@b.c',
    'tel:+8613800000000',
    '//example.com/a' // 协议相对仍然走外链分支
  ]) {
    const out = MD.render('[x](' + href + ')');
    assert.equal(
      out,
      '<p><a href="' + href + '" target="_blank" rel="noopener">x</a></p>',
      '正常外链被误伤：' + out
    );
  }
});

test('原文里的裸 NUL 不会撞行内代码的占位符：等长换成 U+FFFD，偏移不漂', function () {
  const raw = 'a\u0000\u00001\u0000 b `x`';
  const clean = raw.replace(/\u0000/g, '\uFFFD');
  const out = MD.render(raw);
  assert.equal(
    out,
    '<p>a\uFFFD\uFFFD1\uFFFD b <code>x</code></p>',
    'NUL 该一对一换成 U+FFFD，行内代码照常还原：' + JSON.stringify(out)
  );
  assert.ok(!out.includes('\u0000'), '渲染输出里不该残留 NUL：' + JSON.stringify(out));
  assert.ok(!out.includes('undefined'), '用户写的 NUL 被当成占位符吞掉了：' + JSON.stringify(out));
  assert.equal(out, MD.render(clean), '先手工替换 NUL 再渲染，结果必须一致：' + JSON.stringify(out));
  assert.equal(out.length, MD.render(clean).length, '渲染长度漂了：' + JSON.stringify(out));
  // 一对一替换：U+FFFD 的个数 == 输入里 NUL 的个数，镜像里的字符偏移不受影响
  assert.equal((out.match(/\uFFFD/g) || []).length, (raw.match(/\u0000/g) || []).length);
  // 围栏代码块不走 inline，入口那次替换也必须把它扫干净
  const fence = MD.render('```\na\u0000`x`\n```');
  assert.ok(!fence.includes('\u0000'), '代码块里也残留了 NUL：' + JSON.stringify(fence));
  // 单独调用 inline（不经 render）同样要安全
  assert.equal(MD.inline(raw), MD.inline(clean), 'inline 单独调用时没做 NUL 归一：' + JSON.stringify(MD.inline(raw)));
  assert.equal(MD.inline(raw), 'a\uFFFD\uFFFD1\uFFFD b <code>x</code>', 'inline 输出不符合预期：' + JSON.stringify(MD.inline(raw)));
  assert.ok(!MD.inline(raw).includes('\u0000'), 'inline 输出里残留 NUL：' + JSON.stringify(MD.inline(raw)));
});

test('实体写法的 javascript&colon; 本身不构成威胁：转义已经把 & 关掉了', function () {
  // 源文里的 `&colon;` 在转义后变成 `&amp;colon;`，浏览器解属性只会得到字面
  // `JaVaScRiPt&colon;alert(1)`，不构成 scheme。这条钉住「转义 + 白名单」两层各自的位置，
  // 将来谁把 escapeHtml 的顺序挪动了，这条会立刻变红。
  const out = MD.render('[点我](JaVaScRiPt&colon;alert(1))');
  assert.ok(out.includes('href="JaVaScRiPt&amp;colon;alert(1"'), '转义层没起作用：' + out);
  assert.ok(out.includes('data-md-link="1"'), '应落到相对链接分支：' + out);
});

test('危险协议的图片 src 同样被挡', function () {
  for (const src of ['![x](javascript:alert(1))', '![x](data:image/svg+xml,<svg/>)']) {
    const out = MD.render(src);
    assert.doesNotMatch(out, /src\s*=\s*["']?\s*(javascript|data)\s*:/i, 'img src 危险：' + out);
  }
});

test('正常稿件不会被安全检查误伤：常见写法都照旧渲染', function () {
  const doc = [
    '# 书名',
    '',
    '正文里有一个 [外链](https://example.com) 和一个 [内链](parts/ch02.md)。',
    '',
    '![插图](images/pic.png)',
    '',
    '> 引用一段',
    '',
    '- 列表一',
    '- 列表二'
  ].join('\n');
  const out = MD.render(doc);
  assert.ok(out.includes('<a href="https://example.com" target="_blank" rel="noopener">外链</a>'));
  assert.ok(out.includes('<a href="parts/ch02.md" data-md-link="1">内链</a>'));
  assert.ok(out.includes('<img src="images/pic.png" alt="插图">'));
  assert.ok(out.includes('<blockquote>引用一段</blockquote>'));
  assert.ok(out.includes('<ul><li>列表一</li><li>列表二</li></ul>'));
});
