// jsunit/app-gitops.test.cjs —— app.js 里「Git 远端操作 / 诊断」「稿件正文并发水位」「单文件 diff」
// 这三堆纯函数的自测。
//
// 只钉字符串（或接口 JSON）进、字符串出的部分：app.js 把判定折叠在 window.JE 上（见文件末尾）。
// 为什么这几条值得钉而不是丢给浏览器：
//   1) 「这份 op-status 现场算不算我刚点的那一次」是本次报障的核心防线。判错一次，
//      界面上就会拿上一轮失败留下的现场冒充本轮 —— 比什么都不显示更坑。
//   2) category → 指引文案、时长 / 时间格式，全是被人手改文案时容易顺手改坏的。
//   3) 409 有三家（稿件正文 / 标注 / Git），状态码一样、含义相反：谁把它改成只看状态码，
//      标注的 409 就会弹出「载入服务器版本」的确认框。isManuscriptConflict 就是这个分流的存证。
//   4) diff 面板把 git 的正文写进 DOM：转义只能在 diffRowsHtml 这一层钉死，
//      一句 <script> 必须变成可见文本（本项目的 XSS 口径）。
// 对话框真的有没有把这几行显示出来、轮询有没有停下来、diff 面板开没开，那些要真 DOM，归 e2e/ 的用例 19+。

const test = require('node:test');
const assert = require('node:assert/strict');
const { loadGlobals } = require('./load.cjs');

// app.js 的最后一行是 document.addEventListener('DOMContentLoaded', init)：
// 不给一个空壳它连装都装不完。这里只挂那一个空壳，没有任何假节点。
// window 里预置 MD：浏览器里 markdown.js 先于 app.js 加载，app.js 的 esc() 走的就是
// window.MD.escapeHtml —— 按同样顺序装，「recent 表会不会把 git 原话当 HTML 插进去」这条才测得到真话。
const MD = loadGlobals('markdown.js').MD;
const JE = loadGlobals('app.js', {
  window: { MD: MD },
  document: { addEventListener: function () {} }
}).JE;

function runningPush(extra) {
  const a = Object.assign({
    kind: 'push', remote: 'origin', branch: '', phase: 'push',
    line: 'remote: Enumerating objects: 12', log: ['一', '二'],
    elapsedMs: 80000, sinceLineMs: 1200, timeoutMs: 300000,
    startedAt: '2026-12-19T05:40:00Z'
  }, extra || {});
  return { active: a, recent: [], cloneActive: false, cloneElapsedMs: 0 };
}

function doneEntry(extra) {
  return Object.assign({
    kind: 'push', remote: 'origin', branch: 'main', startedAt: '2026-12-19T05:40:00Z',
    durationMs: 123456, ok: false, status: 504, category: 'timeout',
    brief: 'fatal: the remote end hung up unexpectedly'
  }, extra || {});
}

// ---------- fmtDur：状态栏与进度区所有「多久」都出自它 ----------
test('fmtDur：秒 / 分秒 / 时分三档，负数与空值当 0（已用时长不该出现 -1 秒）', function () {
  assert.equal(JE.fmtDur(0), '0 秒');
  assert.equal(JE.fmtDur(null), '0 秒');
  assert.equal(JE.fmtDur(-5000), '0 秒');
  assert.equal(JE.fmtDur(9000), '9 秒');
  assert.equal(JE.fmtDur(80000), '1 分 20 秒');
  assert.equal(JE.fmtDur(123456), '2 分 3 秒'); // 123.456 秒 → 四舍五入成 123 秒
  assert.equal(JE.fmtDur(300000), '5 分 0 秒');
  assert.equal(JE.fmtDur(3720000), '1 小时 2 分');
});

// ---------- opView：正在跑的那次 ----------
test('opView：进行中的 push 给出「正在推送 (push) ｜ 已用 ｜ 上限」标题行与当前步骤', function () {
  const v = JE.opView(runningPush(), 0, 'push', 0);
  assert.equal(v.running, true);
  assert.equal(v.head, '正在推送 (push) ｜ 已用 1 分 20 秒 ｜ 上限 5 分 0 秒');
  assert.equal(v.step, '当前步骤：push');
  assert.equal(v.line, 'remote: Enumerating objects: 12');
  assert.equal(v.capMs, 300000); // 上限要从这里记下来，收尾读到的 recent 条目里没有这个字段
});

test('opView：timeoutMs=0 说成「不限时」，git 一行都没输出就说没输出（不编一句假进度）', function () {
  const v = JE.opView(runningPush({ timeoutMs: 0, line: '' }), 0, 'push', 0);
  assert.equal(v.head, '正在推送 (push) ｜ 已用 1 分 20 秒 ｜ 不限时');
  assert.equal(v.line, '（git 还没输出）');
});

test('opView：8 秒没有新输出就点破「很可能是网络到不了远端」——这正是容器里 push 卡死的形状', function () {
  const v = JE.opView(runningPush({ sinceLineMs: 9000 }), 0, 'push', 0);
  assert.ok(/（已经 9 秒 没有新输出 —— 很可能是网络到不了远端）$/.test(v.line), v.line);
  const below = JE.opView(runningPush({ sinceLineMs: JE.silentMs }), 0, 'push', 0);
  assert.ok(below.line.indexOf('没有新输出') < 0, '刚好到阈值就提示太敏感：' + below.line);
});

test('opView：输出尾巴最多 8 行，取的是最后 8 行', function () {
  const log = [];
  for (let i = 1; i <= 12; i++) log.push('L' + i);
  const v = JE.opView(runningPush({ log: log }), 0, 'push', 0);
  const got = v.log.split('\n');
  assert.equal(got.length, 8);
  assert.equal(got[0], 'L5');
  assert.equal(got[7], 'L12');
});

// ---------- opView：基准与种类这道闸（本次报障的关键） ----------
test('opView：上一轮留下的现场不算本轮 —— active 空 + recent 没长，一律返回 null', function () {
  const stale = { active: null, recent: [doneEntry()] };
  assert.equal(JE.opView(stale, 1, 'push', 0), null, 'recent 长度还在基准上，说明本轮啥也没发生');
  assert.equal(JE.opView({ active: null, recent: [] }, 0, 'push', 0), null);
  assert.equal(JE.opView(null, 0, 'push', 0), null);
});

test('opView：正在进行的是别的种类（别人的 fetch）时，不该冒充本轮的 push', function () {
  const snap = { active: { kind: 'fetch', phase: 'fetch', elapsedMs: 1000 }, recent: [] };
  assert.equal(JE.opView(snap, 0, 'push', 0), null);
});

test('opView：本轮新增的是克隆那次（kind=clone），也不该被 push 的对话框显示成本轮', function () {
  assert.equal(JE.opView({ active: null, recent: [doneEntry({ kind: 'clone' })] }, 0, 'push', 0), null);
});

test('opView：本轮已经结束的那次读成「本轮推送 … ｜ 失败（timeout）」+ git 最后那一行', function () {
  const v = JE.opView({ active: null, recent: [doneEntry()] }, 0, 'push', 300000);
  assert.equal(v.running, false);
  assert.equal(v.head, '本轮推送 (push) ｜ 已用 2 分 3 秒 ｜ 上限 5 分 0 秒 ｜ 失败（timeout）');
  assert.equal(v.step, '最后步骤：push');
  assert.equal(v.line, 'fatal: the remote end hung up unexpectedly');
  assert.equal(v.log, '', '现场收了、日志也就没了：不能留上一轮的输出在下面');
});

test('opView：收尾时看不到上限就不编一个（只说已用与结果）；成功那次标成功', function () {
  const v = JE.opView({ active: null, recent: [doneEntry({ ok: true, status: 200, category: '', brief: '' })] }, 0, 'push', 0);
  assert.equal(v.head, '本轮推送 (push) ｜ 已用 2 分 3 秒 ｜ 成功');
  assert.equal(v.line, '（git 没有输出）');
});

test('opView：失败那次把 phase 带进标题行 —— 一两秒就失败的操作也要看得到停在哪一步', function () {
  const v = JE.opView({ active: null, recent: [doneEntry({ phase: 'push' })] }, 0, 'push', 300000);
  assert.equal(v.head, '本轮推送 (push) ｜ 停在：push ｜ 已用 2 分 3 秒 ｜ 上限 5 分 0 秒 ｜ 失败（timeout）');
  assert.equal(v.step, '最后步骤：push');
  const c = JE.opView({ active: null, recent: [doneEntry({ kind: 'clone', phase: '检出' })] }, 0, 'clone', 0);
  assert.ok(c.head.indexOf('停在：检出') >= 0, '克隆那次停在「检出」，比只说「本轮克隆」有用多了：' + c.head);
  assert.equal(c.step, '最后步骤：检出');
});

test('opView：成功那次不说「停在」（听起来像出过事）；响应里没有 phase 就退回操作种类', function () {
  const ok = JE.opView({ active: null, recent: [doneEntry({ ok: true, status: 200, category: '', phase: 'push' })] }, 0, 'push', 0);
  assert.equal(ok.head.indexOf('停在'), -1, ok.head);
  const old = JE.opView({ active: null, recent: [doneEntry({ phase: '' })] }, 0, 'push', 0);
  assert.equal(old.head, '本轮推送 (push) ｜ 已用 2 分 3 秒 ｜ 失败（timeout）');
  assert.equal(old.step, '最后步骤：push');
});

test('opView：基准之后有多条时认最新那条相符的（连点两次也要显示最近一次）', function () {
  const snap = {
    active: null,
    recent: [
      doneEntry({ brief: '第一轮' }),
      doneEntry({ kind: 'clone', brief: '别人的克隆' }),
      doneEntry({ brief: '第二轮' })
    ]
  };
  const v = JE.opView(snap, 0, 'push', 0);
  assert.equal(v.line, '第二轮');
});

// ---------- category → 指引文案 ----------
test('gitHint：五个远端分类各有一句可操作的指引，未知分类不给提示', function () {
  assert.ok(/JUST_EDIT_GIT_REMOTE_TIMEOUT/.test(JE.gitHint('timeout')));
  assert.ok(JE.gitHint('timeout').indexOf('30m') >= 0);
  assert.ok(JE.gitHint('busy').indexOf('另一个 Git 操作在跑') >= 0);
  assert.ok(JE.gitHint('auth').indexOf('token') >= 0, 'GitHub 已不支持密码，这句必须留着');
  assert.ok(JE.gitHint('network').indexOf('DNS') >= 0);
  assert.ok(JE.gitHint('conflict').indexOf('fetch/pull') >= 0);
  assert.equal(JE.gitHint('unknown'), '', 'unknown 没有指引可言：宁可不多说');
  assert.equal(JE.gitHint(''), '');
  assert.equal(JE.gitHint(undefined), '');
});

test('gitErrText：正文一行、指引另起一行；没有分类时只剩正文', function () {
  assert.equal(JE.gitErrText({ message: 'boom' }), 'boom');
  const t = JE.gitErrText({ message: 'boom', category: 'busy' });
  assert.equal(t.split('\n').length, 2);
  assert.equal(t.split('\n')[0], 'boom');
  assert.equal(t.split('\n')[1], '→ ' + JE.gitHint('busy'));
});

// ---------- 诊断面板的三块 ----------
test('diagActiveText：没有操作在跑就直说；只有克隆在跑时认 cloneActive', function () {
  assert.equal(JE.diagActiveText({ active: null, recent: [] }), '没有正在进行的 Git 操作');
  assert.equal(JE.diagActiveText({}), '没有正在进行的 Git 操作');
  assert.equal(JE.diagActiveText({ cloneActive: true, cloneElapsedMs: 5000 }), '正在克隆（已用 5 秒）');
});

test('diagActiveText：把现场说成一行可读的话（种类 / 远端 / 步骤 / 已用 / 上限 / 最后一行）', function () {
  const t = JE.diagActiveText(runningPush({ branch: 'main' }));
  assert.ok(t.indexOf('正在推送 (push)：远端 origin 分支 main') >= 0, t);
  assert.ok(t.indexOf('步骤 push') >= 0 && t.indexOf('已用 1 分 20 秒') >= 0 && t.indexOf('上限 5 分 0 秒') >= 0, t);
  assert.ok(t.indexOf('remote: Enumerating objects: 12') >= 0, t);
});

test('clipText：长文截断加省略号，brief 在表里只占一行宽', function () {
  assert.equal(JE.clipText('abc', 10), 'abc');
  assert.equal(JE.clipText('abcdefg', 3), 'abc…');
  assert.equal(JE.clipText(null, 3), '');
});

test('diagRecentHtml：空历史给一句「还没有记录」，有历史时最新在最上', function () {
  assert.ok(JE.diagRecentHtml([]).indexOf('还没有 Git 远端操作记录') >= 0);
  assert.ok(JE.diagRecentHtml(null).indexOf('还没有 Git 远端操作记录') >= 0);
  const html = JE.diagRecentHtml([
    doneEntry({ brief: 'OLD', startedAt: '2026-12-19T05:40:00Z' }),
    doneEntry({ brief: 'NEW', startedAt: '2026-12-19T05:41:00Z' })
  ]);
  assert.ok(html.indexOf('NEW') < html.indexOf('OLD'), 'recent 是时间正序，界面要倒过来');
  assert.ok(html.indexOf('失败（timeout）') >= 0);
  assert.ok(html.indexOf('504') < 0, 'HTTP 状态码对用户没意义，界面上只留分类');
});

test('diagRecentHtml：表里有「最后一步」一列（phase），没有这个字段时用 — 占位', function () {
  const html = JE.diagRecentHtml([doneEntry({ phase: '抓取远端' })]);
  assert.ok(html.indexOf('<th>最后一步</th>') >= 0, '表头要认得出这一列：' + html.slice(0, 200));
  assert.ok(html.indexOf('diag-phase">抓取远端') >= 0, '克隆停在「抓取远端」这种中文步骤要原样显示：' + html);
  assert.ok(JE.diagRecentHtml([doneEntry({ phase: '' })]).indexOf('diag-phase">—') >= 0, '缺字段别留空格子');
});

test('diagRecentHtml：git 原话与分支名一律转义，绝不变成 HTML', function () {
  const html = JE.diagRecentHtml([doneEntry({
    remote: 'or<script>', branch: 'a&b',
    brief: '<img src=x onerror=alert(1)>'
  })]);
  assert.ok(html.indexOf('<img') < 0, '未转义的 brief 会被当图片插进来：' + html);
  assert.ok(html.indexOf('&lt;img') >= 0);
  assert.ok(html.indexOf('a&amp;b') >= 0);
});

test('logRowText：行首已有时间戳就原样显示（一份时间，且与 docker logs 一字不差）', function () {
  const stamped = '2026/12/19 14:49:23.193101 [git] 失败：git rev-parse …';
  assert.equal(JE.logRowText('2026-12-19 06:49:23.208', stamped), stamped,
    'ring 的 at 与正文自带的时间戳差着一个时区，拼起来只会让用户先问「哪个是真的」');
  assert.equal(JE.logRowText('2026-12-19 06:49:23.208', '没有戳的一行'),
    '2026-12-19 06:49:23.208  没有戳的一行');
  assert.equal(JE.logRowText('', '只有正文'), '只有正文');
  assert.equal(JE.logRowText(null, null), '');
  // 正文里别处出现日期不算「行首有戳」
  assert.equal(JE.logRowText('at', '见 2026/12/19 14:49:23 那次'), 'at  见 2026/12/19 14:49:23 那次');
});

test('fmtAt：RFC3339（UTC）按本机时区显示成 时:分:秒；读不懂的原文照抄', function () {
  const iso = '2026-12-19T05:40:01Z';
  const d = new Date(iso);
  const p2 = function (n) { return (n < 10 ? '0' : '') + n; };
  // 期望值按本机时区现算，用例在 CI（UTC）与本机（东八区）上都成立
  assert.equal(JE.fmtAt(iso), p2(d.getHours()) + ':' + p2(d.getMinutes()) + ':' + p2(d.getSeconds()));
  assert.match(JE.fmtAt(iso), /^\d{2}:\d{2}:\d{2}$/);
  assert.equal(JE.fmtAt('不是时间'), '不是时间');
  assert.equal(JE.fmtAt(null), '');
});

// ---------- frpView / frpUnprotected：顶栏徽标与「鉴权缺口」警示态 ----------
// 徽标有没有真的变红、文案有没有落进 DOM、深浅主题下能不能读 —— 那些要真浏览器，归 e2e 的用例 19。
// 这里只钉「/api/frp/status 的 JSON 进、文案与配色档位出」这一段判定：
// 新字段 unprotected 怎么被折算、什么相位才算「隧道真的在跑」，都最容易在改文案时被改坏。
test('frpView：没配隧道回 null（徽标整条收起），五种相位各给一句人话 + 一个配色档位', function () {
  // 注意：JE 里的对象来自另一个 vm 上下文，跨 realm 比较只能用字段（deepEqual 会比原型，必红）。
  const one = function (f) {
    const v = JE.frpView(f);
    return v ? v.cls + '|' + v.text : 'null';
  };
  assert.equal(JE.frpView(null), null);
  assert.equal(JE.frpView({ enabled: false, phase: 'off' }), null);
  assert.equal(one({ enabled: true, phase: 'bad-config' }), 'err|frp 配置无效');
  assert.equal(one({ enabled: true, phase: 'no-frpc' }), 'err|frp 未安装');
  assert.equal(one({ enabled: true, phase: 'exited' }), 'err|frp 已退出');
  assert.equal(one({ enabled: true, phase: 'connecting', running: true }), 'warn|frp 未连通');
  assert.equal(one({ enabled: true, phase: 'starting' }), 'warn|frp 启动中');
  assert.equal(one({ enabled: true, phase: 'connected', connected: true, readyProxies: ['a', 'b'] }), 'ok|frp 已连通 · 2 条代理');
  // 就绪代理还没起来时退到「配置里的代理」计数，一个都没有就不带这段（别写「· 0 条代理」）
  assert.equal(one({ enabled: true, connected: true, proxies: ['web'] }), 'ok|frp 已连通 · 1 条代理');
  assert.equal(one({ enabled: true, connected: true }), 'ok|frp 已连通');
});

test('frpUnprotected：只有「隧道在跑」且「后端说没鉴权」才成立；登录一开就收起', function () {
  const running = { enabled: true, phase: 'connected', connected: true, running: true };
  // 后端 unprotected 是权威：true + 在跑 → 警示态
  assert.equal(JE.frpUnprotected({ unprotected: true, frpc: running }, running), true);
  // 登录开了（unprotected=false）→ 警示必须消失，哪怕隧道连得好好的
  assert.equal(JE.frpUnprotected({ unprotected: false, frpc: running }, running), false);
  // 没配隧道 / 配了但压根没在跑（bad-config、no-frpc、exited）→ 不叠加警示态，相位文案交给 frpView
  assert.equal(JE.frpUnprotected({ unprotected: true }, { enabled: false, phase: 'off' }), false);
  assert.equal(JE.frpUnprotected({ unprotected: true, frpc: { enabled: true, phase: 'bad-config' } },
    { enabled: true, phase: 'bad-config' }), false);
  assert.equal(JE.frpUnprotected({ unprotected: true, frpc: { enabled: true, phase: 'exited', running: false } },
    { enabled: true, phase: 'exited', running: false }), false);
  // 老服务器的响应里没有这个字段：退回「界面没被要求登录 = 登录未启用」的本地判断
  // （这个 vm 里 app.js 从没收到过 required=true，所以应当按「没鉴权」处理）
  assert.equal(JE.frpUnprotected({ frpc: running }, running), true);
  assert.equal(JE.frpUnprotected(null, null), false);
});

test('frpRiskText / frpRiskFix：警示文案点破「谁都能读写」，并给出一句可照抄的修法', function () {
  assert.match(JE.frpRiskText, /隧道已开但未启用登录/);
  assert.match(JE.frpRiskText, /\/api\/\* 任何人可读可写/);
  // 修法里必须同时出现两组开关名：命令行参数与环境变量（与 Go 侧启动警告同一口径）
  assert.match(JE.frpRiskFix, /-login/);
  assert.match(JE.frpRiskFix, /-password/);
  assert.match(JE.frpRiskFix, /JUST_EDIT_LOGIN_USER/);
  assert.match(JE.frpRiskFix, /JUST_EDIT_LOGIN_PASS/);
  // 文案里绝不能出现口令内容之类的具体值（只有开关名）
  assert.doesNotMatch(JE.frpRiskFix, /p@ss|secret|口令是/);
});

// ---------- 稿件正文的并发水位（乐观锁）：409 / 400 的分流 ----------
// 这一组是「哪种 409 归正文这套确认框接管」的唯一判据。这个服务里有三种 409：
//   稿件正文 "manuscript changed concurrently, reload first"
//   标注     "annotations changed concurrently, reload first"（已有自己的一套提示）
//   Git      带 category（conflict / busy / 克隆冲突），正文往往是 git 原话
// 状态码一模一样，所以只能按 body.error 那句话分。谁哪天「顺手」把它改成看 res.status，
// 标注的 409 就会弹出一套「载入服务器版本」的确认框，把别人的正文读进编辑器 —— 比不接管更糟。
test('isManuscriptConflict：只有 409 + 稿件那一句才算正文撞车；标注与 Git 的 409 不接管', function () {
  assert.equal(JE.isManuscriptConflict(409, 'manuscript changed concurrently, reload first'), true);
  assert.equal(JE.isManuscriptConflict(409, 'Manuscript CHANGED concurrently'), true, '大小写不敏感：后端换个写法不该漏判');
  assert.equal(JE.isManuscriptConflict(409, 'annotations changed concurrently, reload first'), false,
    '标注那句也含 changed concurrently —— 只看状态码就在这里翻车');
  assert.equal(JE.isManuscriptConflict(409, 'another git operation is running'), false);
  assert.equal(JE.isManuscriptConflict(409, 'remote rejected the push'), false, 'Git 的 conflict 走 gitErrText 那套指引');
  assert.equal(JE.isManuscriptConflict(400, 'manuscript changed concurrently, reload first'), false, '状态码不对就不算');
  assert.equal(JE.isManuscriptConflict(409, ''), false);
  assert.equal(JE.isManuscriptConflict(409, undefined), false);
  assert.equal(JE.isManuscriptConflict(undefined, undefined), false);
});

test('isBadContentHash：400 + invalid content hash 才算「本地水位形状非法」', function () {
  assert.equal(JE.isBadContentHash(400, 'invalid content hash'), true);
  assert.equal(JE.isBadContentHash(400, 'Invalid Content Hash'), true);
  assert.equal(JE.isBadContentHash(409, 'invalid content hash'), false);
  assert.equal(JE.isBadContentHash(400, 'path escapes root'), false, '别的 400 不该被这里接管');
  assert.equal(JE.isBadContentHash(400, null), false);
});

test('manuscriptConflictText：状态栏那句点明「已阻止覆盖」，不把后端英文抬上来', function () {
  assert.match(JE.manuscriptConflictText, /稿件在别处被改过/);
  assert.match(JE.manuscriptConflictText, /已阻止覆盖/);
  assert.doesNotMatch(JE.manuscriptConflictText, /manuscript|reload/i);
});

// 上传那半边：水位只有「当前打开的那篇」拿得到，所以先拼出目标路径才知道这次带不带。
test('uploadTargetPath：dir + 文件名拼成稿件根下的相对路径（决定要不要带 ifContentHash）', function () {
  assert.equal(JE.uploadTargetPath('', 'ch01.md'), 'ch01.md');
  assert.equal(JE.uploadTargetPath('chapters', 'ch01.md'), 'chapters/ch01.md');
  assert.equal(JE.uploadTargetPath('chapters/', 'ch01.md'), 'chapters/ch01.md');
  assert.equal(JE.uploadTargetPath('/chapters/', 'ch01.md'), 'chapters/ch01.md', '头上的 / 不算子目录');
  assert.equal(JE.uploadTargetPath('chapters', 'sub/ch01.md'), 'chapters/ch01.md', '服务端只取 basename，这里同口径');
  assert.equal(JE.uploadTargetPath('chapters', ''), 'chapters');
  assert.equal(JE.uploadTargetPath('chapters\\sub', 'ch01.md'), 'chapters/sub/ch01.md',
    'Windows 上顺手写的反斜杠也要归一化：否则与 state.path 对不上，白丢一次水位保护');
  assert.equal(JE.uploadTargetPath(null, null), '');
});

test('uploadConflictText / uploadBadHashText：点名是哪个文件，并说明下一步', function () {
  const t = JE.uploadConflictText('chapters/ch01.md');
  assert.ok(t.indexOf('chapters/ch01.md') >= 0, t);
  assert.match(t, /已阻止覆盖/);
  assert.doesNotMatch(t, /manuscript changed concurrently/, '后端那句英文不该直接给用户看');
  assert.match(JE.uploadConflictText(''), /目标文件/, '路径拼不出来也要说清拦了什么');
  assert.match(JE.uploadBadHashText('a.md'), /水位形状不合法/);
  assert.ok(JE.uploadBadHashText('a.md').indexOf('a.md') >= 0);
});

// 服务端判「同名已存在且没勾覆盖」排在水位之前，两种 409 的意思正好相反：
// 这一种是「你还没同意覆盖」，那一种是「同意了，但别人改过」。混成一句话，人就会去勾覆盖再点一次，
// 恰好把别人的改动顶掉 —— 所以这两句必须分开，且分开只能靠文案。
test('isUploadExistsConflict：409 +「文件已存在」才是没勾覆盖；水位那句不算这里', function () {
  assert.equal(JE.isUploadExistsConflict(409, '文件已存在: chapters/ch01.md（勾选覆盖才会替换）'), true);
  assert.equal(JE.isUploadExistsConflict(409, 'manuscript changed concurrently, reload first'), false);
  assert.equal(JE.isUploadExistsConflict(400, '文件已存在: a.md'), false, '状态码不对就不算');
  assert.equal(JE.isUploadExistsConflict(409, ''), false);
  assert.equal(JE.isUploadExistsConflict(undefined, undefined), false);
  const t = JE.uploadExistsText('chapters/ch01.md');
  assert.ok(t.indexOf('chapters/ch01.md') >= 0, t);
  assert.match(t, /同名文件存在时覆盖/);
  assert.doesNotMatch(t, /manuscript changed concurrently/);
});

// ---------- 单文件 diff（GET /api/git/diff?path=…&staged=0|1）----------
// 面板有没有真的打开、切「已暂存」有没有重取、复制按钮能不能写进剪贴板 —— 那些要真 DOM，归 e2e。
// 这里钉的是最容易写坏的两件事：上色只看行前缀；以及「先转义再进 DOM」。
// diff 的内容是用户写进稿件里的，一句 <script> 也只能是可见文本。
test('buildDiffRows：行前缀决定类型（+ 绿 / - 红 / @@ 灰 / 文件头归 meta / 其余原样）', function () {
  const rows = JE.buildDiffRows([
    'diff --git a/chapters/ch01.md b/chapters/ch01.md',
    'index 1111111..2222222 100644',
    'new file mode 100644',
    'rename from old.md',
    '--- a/chapters/ch01.md',
    '+++ b/chapters/ch01.md',
    '@@ -1,3 +1,4 @@',
    ' 正文里没变的一行',
    '+新增的一行',
    '-删掉的一行',
    '\\ No newline at end of file',
    ''
  ].join('\n'));
  // 跨 vm 的数组只能按字段比（deepEqual 会去比原型，必红）—— 与本文件上面 frpView 那条同一个道理。
  assert.equal(rows.map(function (r) { return r.cls; }).join('|'),
    'meta|meta|meta|meta|del|add|hunk|ctx|add|del|meta|ctx');
  assert.equal(rows[8].text, '+新增的一行', '文本原样留着：上色靠 class，不往内容里塞标记');
  assert.equal(rows[11].text, '', '结尾那个换行也算一行（面板上靠 .diff-line 的 min-height 撑出空行）');
});

test('buildDiffRows：空 diff 给空数组（面板据此显示「与上一版没有差异」）；行尾 \\r 被削掉', function () {
  assert.equal(JE.buildDiffRows('').length, 0);
  assert.equal(JE.buildDiffRows(null).length, 0);
  assert.equal(JE.buildDiffRows(undefined).length, 0);
  const rows = JE.buildDiffRows('-a\r\n+b\r\n');
  assert.equal(rows.length, 3);
  assert.equal(rows[0].text, '-a',
    '行尾的 \\r 不削掉，复制出去的文本就多一个看不见的字符：' + JSON.stringify(rows[0].text));
  assert.equal(rows[1].cls, 'add');
});

test('diffRowsHtml：diff 行里的 <script> / <img> / & 一律转义成可见文本', function () {
  const html = JE.diffRowsHtml(JE.buildDiffRows([
    '+<script>alert(1)</script>',
    '-<img src=x onerror=alert(1)>',
    '@@ <a b="c"> 段落 @@',
    '+ 稿子里本来就写着的 &lt; 也算内容'
  ].join('\n')));
  assert.ok(html.indexOf('<script>') < 0, '不转义的话这行会真的插进一个 script 标签：' + html);
  assert.ok(html.indexOf('&lt;script&gt;') >= 0, html);
  assert.ok(html.indexOf('<img') < 0);
  assert.ok(html.indexOf('&quot;') >= 0);
  assert.ok(html.indexOf('&amp;lt;') >= 0, '正文里原有的 &lt; 要再转一层，否则显示出来会被解掉一次');
  assert.match(html, /class="diff-line diff-add"/);
  assert.match(html, /class="diff-line diff-hunk"/);
  assert.equal(JE.diffRowsHtml([]), '');
  assert.equal(JE.diffRowsHtml(null), '');
});

test('diffSummaryText：untracked / binary / truncated / 空 diff 那几句，能叠加', function () {
  assert.equal(JE.diffSummaryText({ diff: '+a' }), '');
  assert.equal(JE.diffSummaryText({ diff: '' }), '与上一版没有差异');
  assert.equal(JE.diffSummaryText({}), '与上一版没有差异', '响应里没有 diff 字段也按「没有差异」说');
  assert.equal(JE.diffSummaryText({ untracked: true, diff: '+全文' }), '未跟踪：全文按新增展示');
  assert.equal(JE.diffSummaryText({ binary: true, diff: '' }), '二进制文件不显示 diff',
    'binary 时 diff 是空串，但不该跟着说「没有差异」——那是两回事');
  // truncated 必须把「返回了多少」与「还有多少没显示」一起报，只报一个就没法判断看到的是不是全部
  assert.equal(JE.diffSummaryText({ truncated: true, bytes: 204800, truncatedBytes: 8192, diff: '半截' }),
    'diff 过大已截断（返回 204800 字节，另有 8192 字节未显示）');
  assert.equal(JE.diffSummaryText({ truncated: true, diff: 'x' }),
    'diff 过大已截断（返回 0 字节，另有 0 字节未显示）', '缺字节数就说 0，不编一个数');
  assert.equal(JE.diffSummaryText({ untracked: true, truncated: true, bytes: 4096, truncatedBytes: 64, diff: '+a' }),
    '未跟踪：全文按新增展示 ｜ diff 过大已截断（返回 4096 字节，另有 64 字节未显示）');
  assert.equal(JE.diffSummaryText(null), '');
});

test('diffScopeText：口径按响应的 target 说（HEAD=上一次提交 / INDEX=暂存区）', function () {
  const head = JE.diffScopeText('HEAD', false), idx = JE.diffScopeText('INDEX', true);
  assert.match(head, /与上一次提交比对/);
  assert.match(idx, /与暂存区比对/);
  assert.notEqual(head, idx, '两份 diff 差在哪最常被人问，标题必须一眼看得出不同');
  assert.match(head, /git diff\b/);
  assert.match(idx, /--cached/);
  assert.equal(JE.diffScopeText(' index ', false), idx, 'target 两侧空格与大小写不该改变口径');
  // 请求还没回来（或老响应没有 target）：按本轮的 staged 兜底，那一行不能空着
  assert.equal(JE.diffScopeText('', true), idx);
  assert.equal(JE.diffScopeText(null, false), head);
  // 后端哪天给个没见过的基准：照实说，不硬套 HEAD 那句话
  assert.match(JE.diffScopeText('HEAD~1', false), /与 HEAD~1 比对/);
});

test('diffBytesText：面板上显示 diff 字节数；缺字段 / 负数说成 0（不编数）', function () {
  assert.equal(JE.diffBytesText(1234), 'diff 1234 字节');
  assert.equal(JE.diffBytesText(0), 'diff 0 字节');
  assert.equal(JE.diffBytesText('500'), 'diff 500 字节', 'JSON 里给成字符串也得认');
  assert.equal(JE.diffBytesText(-3), 'diff 0 字节');
  assert.equal(JE.diffBytesText(undefined), 'diff 0 字节');
  assert.equal(JE.diffBytesText(NaN), 'diff 0 字节');
});

test('diffErrText：400 那几种意思分开说，404 与带 category 各一句；不甩 JSON', function () {
  assert.equal(JE.diffErrText(400, '当前稿件目录不是 Git 仓库', ''), '看不了 diff：当前稿件目录不是 Git 仓库');
  assert.equal(JE.diffErrText(400, 'path escapes root', ''), '看不了 diff：这个路径落在稿件根目录之外');
  assert.equal(JE.diffErrText(400, 'reserved path', ''), '看不了 diff：保留目录里的东西不给看 diff');
  assert.equal(JE.diffErrText(400, 'missing ?path=', ''), '看不了 diff：没带上文件路径');
  assert.equal(JE.diffErrText(404, 'manuscript not found', ''), '看不了 diff：服务器上找不到这个稿件文件');
  assert.equal(JE.diffErrText(400, 'staged 只认 true / 1 / yes', ''), '看不了 diff：staged 只认 true / 1 / yes',
    '认不出的 400 留着后端那句中文原话，至少不指错方向');
  assert.equal(JE.diffErrText(500, 'fatal: bad revision', 'timeout'), '读取 diff 失败：fatal: bad revision（timeout）',
    'git 出错带 category：分类也写出来，一行讲完');
  assert.equal(JE.diffErrText(0, '', ''), '读取 diff 失败：HTTP ?', '连状态码都读不到也要留一句完整的话');
  assert.equal(JE.diffErrText(undefined, undefined, undefined), '读取 diff 失败：HTTP ?');
  assert.doesNotMatch(JE.diffErrText(400, 'reserved path', ''), /[{"]/, '响应体不该整段抬进界面');
});
