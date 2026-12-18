'use strict';
// run.cjs —— just-edit 前端端到端测试唯一入口：node e2e/run.cjs
//
// 零第三方依赖：只用 Node 内置模块 + Node >= 21 的内置 WebSocket，直接说 Chrome DevTools Protocol。
// 流程：go build 出被测二进制 → 起 just-edit（临时稿件目录 + 空闲端口）→ 起 headless Chrome/Edge
// → 连 page target 的 CDP → 跑 15 个用例（每条独立 PASS/FAIL）→ 收尾杀进程、删临时目录。
//
// 任何一条 FAIL 就退出码非 0。等待一律「轮询条件 + 超时」，超时给明确失败信息。

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const cp = require('node:child_process');

const cdp = require('./cdp.cjs');
const fixtures = require('./fixtures.cjs');

const REPO = path.resolve(__dirname, '..');
const sleep = cdp.sleep;

// 本机浏览器候选：Windows 上 Chrome / Edge 装在固定路径；Linux（CI 的 ubuntu runner）上按发行版包名找。
const BROWSER_CANDIDATES = process.platform === 'win32'
  ? [
      'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
      'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe'
    ]
  : [
      '/usr/bin/google-chrome',
      '/usr/bin/google-chrome-stable',
      '/usr/bin/chromium',
      '/usr/bin/chromium-browser',
      '/snap/bin/chromium',
      '/usr/bin/microsoft-edge'
    ];

// 固定路径都没命中时退回到 PATH 里找（Linux 上 chrome / chromium 通常在 PATH）。
const BROWSER_NAMES = process.platform === 'win32'
  ? ['chrome.exe', 'msedge.exe']
  : ['google-chrome', 'google-chrome-stable', 'chromium', 'chromium-browser', 'chrome', 'microsoft-edge'];

// ---------------- 运行期状态 ----------------
let page = null; // page target 的 CDP 客户端
let browser = null; // browser 端点的 CDP 客户端
let serverProc = null;
let browserProc = null;
let appPort = 0;
let cdpPort = 0;
let tmpRoot = '';
let docsDir = '';
let profileDir = '';
let downloadDir = '';
let exePath = '';
let browserBin = '';
let coverageOn = false; // Profiler.startPreciseCoverage 是否开成功
const covStore = {};    // 文件名 -> { src, hits:每字符命中次数 }，逐条用例累积

// JS_COV_FLOORS：浏览器层的行覆盖率下限（口径与 jsunit/coverage.cjs 一致：只统计有内容的行）。
// 本机实测：app.js 66.76%、annotations.js 93.58%、markdown.js 97.08%；下限取实测往下留 4~7 个点，
// 目的不是数字好看，而是「有人把用例删了 / 用例被跳过 / 界面改版后点不到了」时会变红。
// app.js 剩下的三百多行是 git 各弹窗、上传、frp 状态面板、上一个/下一个稿件这些没被点到的路径。
// 想抬数字就往 run.cjs 里加用例；确认是有意少点了哪块，就同步改这里并写清原因。
const JS_COV_FLOORS = {
  'app.js': 60,
  'annotations.js': 90,
  'markdown.js': 95
};

const problems = []; // { c: 用例名, kind: 'console.error'|'console.warning'|'exception', text }
const dialogLog = []; // { c, type, message, accept, promptText }
const observations = [];
let dialogPlan = [];
let currentCase = '启动';

// ---------------- 断言小工具 ----------------
function fmt(v) {
  if (typeof v === 'string') return v;
  try { return JSON.stringify(v); } catch (e) { return String(v); }
}
function assert(cond, msg) {
  if (!cond) throw new Error(msg);
}
function assertEq(actual, expected, msg) {
  if (actual !== expected) throw new Error(msg + ' —— 期望 ' + fmt(expected) + '，实际 ' + fmt(actual));
}
function assertNear(actual, expected, tol, msg) {
  if (!(Math.abs(actual - expected) <= tol)) {
    throw new Error(msg + ' —— 期望 ' + expected + '±' + tol + '，实际 ' + actual);
  }
}
function clip(s, n) {
  s = String(s == null ? '' : s);
  return s.length > (n || 120) ? s.slice(0, n || 120) + '…' : s;
}

// ---------------- 页内执行 ----------------
function js(body, timeoutMs) { return page.evaluateFn(body, timeoutMs); }
function jsWait(body, timeoutMs, label) { return page.waitForFn(body, timeoutMs, label); }

// 页内 fetch 读标注（同源，走真实接口）
async function fetchAnnotations(relPath) {
  return js(
    "const r = await fetch('/api/annotations?path=' + encodeURIComponent(" + JSON.stringify(relPath) + "));" +
    "const d = await r.json();" +
    "return { status: r.status, savedAt: d.savedAt, annotations: d.annotations };"
  );
}

// 轮询直到服务端标注列表满足条件
async function waitServerAnnotations(relPath, predicate, timeoutMs, label) {
  const limit = timeoutMs || 6000;
  const deadline = Date.now() + limit;
  let last = null;
  while (Date.now() < deadline) {
    last = await fetchAnnotations(relPath);
    if (predicate(last)) return last;
    await sleep(120);
  }
  throw new Error('等待服务端标注超时（' + limit + 'ms）：' + label + ' —— 实际 ' + clip(fmt(last && last.annotations), 400));
}

// 构造页内选区：selectionchange 的真实来源就是这里
let lastSel = null; // { pIdx, start, end }：重放同一段选区用
async function selectInPreview(pIdx, frac, len) {
  const info = await js(
    "const ps = Array.prototype.slice.call(document.querySelectorAll('#preview p'));" +
    "if (ps.length <= " + pIdx + ") { throw new Error('预览区段落不足：' + ps.length); }" +
    "const p = ps[" + pIdx + "];" +
    "const tn = p.firstChild;" +
    "if (!tn || tn.nodeType !== 3) { throw new Error('第 " + pIdx + " 段没有纯文本节点，无法构造选区'); }" +
    "const full = tn.nodeValue;" +
    "const s = Math.max(0, Math.floor(full.length * " + frac + "));" +
    "const e = Math.min(full.length, s + " + len + ");" +
    "const r = document.createRange();" +
    "r.setStart(tn, s); r.setEnd(tn, e);" +
    "const sel = getSelection();" +
    "sel.removeAllRanges(); sel.addRange(r);" +
    "return { pIdx: " + pIdx + ", start: s, end: e, text: r.toString(), paraLength: full.length, paraCount: ps.length };"
  );
  lastSel = { pIdx: info.pIdx, start: info.start, end: info.end };
  await sleep(220); // 标注条有 120ms 防抖：等够再断言
  return info;
}

// 用同样的 Range 再派发一次选区（等价于用户重新拖一遍）
async function replaySelection() {
  if (!lastSel) throw new Error('没有可重放的选区（先调 selectInPreview）');
  await js(
    "const ps = Array.prototype.slice.call(document.querySelectorAll('#preview p'));" +
    "const tn = ps[" + lastSel.pIdx + "].firstChild;" +
    "const r = document.createRange();" +
    "r.setStart(tn, " + lastSel.start + "); r.setEnd(tn, " + lastSel.end + ");" +
    "const sel = getSelection();" +
    "sel.removeAllRanges(); sel.addRange(r);" +
    "return r.toString();"
  );
  await sleep(220);
}

// 等标注条出现；若一次派发没换来 selectionchange，就重放一次再等（会记进观察）
async function expectSelBarShown(maxAttempts) {
  const tries = maxAttempts || 3;
  for (let i = 1; i <= tries; i++) {
    try {
      await jsWait("return !!document.querySelector('.sel-bar.show');", 2500, '选中文字后 .sel-bar 出现（.show）');
      if (i > 1) observations.push('标注条在第 ' + i + ' 次选区派发后才出现（首派发偶发不触发 selectionchange）');
      return;
    } catch (e) {
      if (i >= tries) {
        const dbg = await selBarDebug().catch(function (e2) { return '诊断取值失败: ' + e2.message; });
        throw new Error(e.message + ' —— 页内诊断：' + fmt(dbg));
      }
      await replaySelection();
    }
  }
}

// 标注条几何 + 样式 + 选区包围盒
async function selBarGeom() {
  return js(
    "const bar = document.querySelector('.sel-bar');" +
    "if (!bar) return null;" +
    "const r = bar.getBoundingClientRect();" +
    "const sel = getSelection();" +
    "let box = null;" +
    "if (sel && sel.rangeCount) {" +
    "  const rects = sel.getRangeAt(0).getClientRects();" +
    "  let l = Infinity, rr = -Infinity, t = Infinity, b = -Infinity, n = 0;" +
    "  for (const rc of rects) { if (!rc || rc.width === 0) continue; n++;" +
    "    if (rc.left < l) l = rc.left; if (rc.right > rr) rr = rc.right;" +
    "    if (rc.top < t) t = rc.top; if (rc.bottom > b) b = rc.bottom; }" +
    "  if (n) box = { left: l, right: rr, top: t, bottom: b };" +
    "}" +
    "const cs = getComputedStyle(bar);" +
    "return {" +
    "  shown: bar.classList.contains('show')," +
    "  display: cs.display," +
    "  rect: { left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height }," +
    "  offsetWidth: bar.offsetWidth," +
    "  selBox: box," +
    "  alphaVar: getComputedStyle(document.documentElement).getPropertyValue('--menu-alpha').trim()," +
    "  bg: cs.backgroundColor," +
    "  backdrop: cs.backdropFilter || cs.webkitBackdropFilter || ''," +
    "  buttons: Array.prototype.slice.call(bar.querySelectorAll('button')).map(function (b) { return { text: b.textContent.trim(), type: b.getAttribute('data-type') }; })," +
    "  innerWidth: window.innerWidth," +
    "  innerHeight: window.innerHeight" +
    "};"
  );
}

// 标注条没按预期出现时，把页内状态一次性掏出来，失败信息才有用
function selBarDebug() {
  const body = [
    'const bar = document.querySelector(".sel-bar");',
    'const pv = document.querySelector("#preview");',
    'const sel = getSelection();',
    'let rects = 0, rtext = "", anc = null;',
    'if (sel && sel.rangeCount) { const r0 = sel.getRangeAt(0); rects = r0.getClientRects().length; rtext = r0.toString(); anc = r0.commonAncestorContainer.nodeName; }',
    'return {',
    '  hasFocus: document.hasFocus(),',
    '  visibility: document.visibilityState,',
    '  activeEl: document.activeElement ? (document.activeElement.id || document.activeElement.tagName) : "",',
    '  modeBtn: document.querySelector("#btnMode").textContent.trim(),',
    '  previewDisplay: getComputedStyle(pv).display,',
    '  previewParas: document.querySelectorAll("#preview p").length,',
    '  selRangeCount: sel ? sel.rangeCount : -1,',
    '  selCollapsed: sel ? sel.isCollapsed : null,',
    '  selRects: rects,',
    '  selText: rtext,',
    '  commonAncestor: anc,',
    '  annRange: (window.Ann.rangeFromSelection(pv) || null),',
    '  barExists: !!bar,',
    '  barClass: bar ? bar.className : "",',
    '  barStyle: bar ? bar.style.cssText : "",',
    '  innerH: window.innerHeight,',
    '  scrollY: window.scrollY',
    '};'
  ].join(' ');
  return js(body);
}

function bgAlpha(bg) {  const m = /rgba?\(([^)]*)\)/i.exec(String(bg || ''));
  if (!m) return null;
  const parts = m[1].trim().split(/[\s,\/]+/).filter(function (x) { return x.length; });
  if (parts.length >= 4) return parseFloat(parts[3]);
  if (parts.length === 3) return 1;
  return null;
}

// 断言某条件在一段时间内一直成立（用「不该出现」的场景）
async function assertHolds(body, holdMs, label) {
  await sleep(holdMs); // 先给 120ms 防抖 + 余量时间
  const v = await js('return (' + body + ');');
  assert(v === true, label + ' —— 期望在 ' + holdMs + 'ms 内始终成立，实际为 ' + fmt(v));
}

// 点侧栏卡片上的某个文字按钮
async function clickCardButton(cardSelector, buttonText) {
  const body = [
    'const card = document.querySelector(' + JSON.stringify(cardSelector) + ');',
    'if (!card) throw new Error(' + JSON.stringify('找不到卡片：' + cardSelector) + ');',
    'const btns = Array.prototype.slice.call(card.querySelectorAll(".ann-ops button"));',
    'const want = ' + JSON.stringify(buttonText) + ';',
    'const b = btns.filter(function (x) { return x.textContent.trim() === want; })[0];',
    'if (!b) throw new Error(' + JSON.stringify('卡片上没有「' + buttonText + '」按钮，实际：') +
      ' + btns.map(function (x) { return x.textContent.trim(); }).join("/"));',
    'b.click();',
    'return { cardId: card.getAttribute("data-id"), ops: btns.map(function (x) { return x.textContent.trim(); }) };'
  ].join(' ');
  return js(body);
}

function cardSnapshot() {
  return js(
    "const cards = Array.prototype.slice.call(document.querySelectorAll('#annList .ann-card'));" +
    "return {" +
    "  annCount: document.querySelector('#annCount').textContent.trim()," +
    "  cardNum: cards.length," +
    "  cards: cards.map(function (c) {" +
    "    return { id: c.getAttribute('data-id'), resolved: c.classList.contains('resolved')," +
    "      badge: (c.querySelector('.ann-badge') || {}).textContent || ''," +
    "      author: (c.querySelector('.ann-author') || {}).textContent || ''," +
    "      note: (c.querySelector('.ann-note') || {}).textContent || ''," +
    "      quote: (c.querySelector('.ann-quote') || {}).textContent || ''," +
    "      ops: Array.prototype.slice.call(c.querySelectorAll('.ann-ops button')).map(function (b) { return b.textContent.trim(); }) };" +
    "  })," +
    "  spans: Array.prototype.slice.call(document.querySelectorAll('#preview span.ann')).map(function (s) {" +
    "    return { cls: s.className, id: s.getAttribute('data-ann-id'), text: s.textContent };" +
    "  })," +
    "  annTypeSelect: document.querySelector('#annType').value," +
    "  status: document.querySelector('#status').textContent.trim()," +
    "  barShown: !!document.querySelector('.sel-bar.show')," +
    "  docTitle: document.querySelector('#docTitle').textContent.trim()" +
    "};"
  );
}

// 通过顶栏下拉 + 「加载」按钮加载稿件（真实 UI 路径）
async function loadDocViaUI(relPath) {
  await js(
    "const sel = document.querySelector('#fileSelect');" +
    "if (!sel) throw new Error('没有 #fileSelect');" +
    "const want = " + JSON.stringify(relPath) + ";" +
    "if (!Array.prototype.some.call(sel.options, function (o) { return o.value === want; })) {" +
    "  throw new Error('#fileSelect 里没有 ' + want + '，实际：' + Array.prototype.map.call(sel.options, function (o) { return o.value; }).join(','));" +
    "}" +
    "sel.value = want;" +
    "document.querySelector('#btnLoad').click();" +
    "return true;"
  );
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === " + JSON.stringify(relPath) + ";",
    8000,
    '顶栏标题变成 ' + relPath
  );
}

// 切到预览模式（点顶栏「编辑/预览」按钮，直到按钮文案是「编辑」）
async function ensurePreviewMode() {
  const cur = await js("return { mode: document.querySelector('#btnMode').textContent.trim() };");
  if (cur.mode === '编辑') return; // 按钮显示「编辑」= 当前在预览模式
  await js("document.querySelector('#btnMode').click(); return true;");
  await jsWait("return document.querySelector('#btnMode').textContent.trim() === '编辑';", 5000, '切回预览模式');
}

function planDialog(plan) {
  dialogPlan.push(Object.assign({ accept: true, promptText: '' }, plan || {}));
}

// ---------------- 启动 / 收尾 ----------------
async function startServer() {
  appPort = await cdp.getFreePort();
  serverProc = cp.spawn(exePath, ['-root', docsDir, '-addr', '127.0.0.1:' + appPort], {
    cwd: tmpRoot,
    stdio: 'ignore',
    windowsHide: true,
    // Linux/macOS：让子进程自成进程组，收尾时 `kill -pid` 才能连它自己拉起的孩子一起收；
    // 不加这个，cdp.killTree 里的 process.kill(-pid) 会 ESRCH（Linux CI 上就是这么漏杀的）。
    detached: process.platform !== 'win32'
  });
  // 子进程句柄不该成为「Node 不肯退出」的理由：结果打印完就必须能退出。
  if (typeof serverProc.unref === 'function') serverProc.unref();
  serverProc.on('exit', function (code, signal) {
    observations.push('just-edit 进程提前退出：code=' + code + ' signal=' + signal);
  });
  await cdp.waitForHttp('http://127.0.0.1:' + appPort + '/healthz', 20000, 'just-edit /healthz');
}

async function startBrowser() {
  cdpPort = await cdp.getFreePort();
  const args = [
    '--headless=new',
    '--remote-debugging-port=' + cdpPort,
    '--user-data-dir=' + profileDir,
    '--no-first-run',
    '--disable-gpu',
    '--window-size=1280,900'
  ];
  // Linux 容器 / CI runner 上用户命名空间常常不可用，也不总有 /dev/shm：
  // 不加这两个参数浏览器起不来（Windows 上没必要放宽沙箱）。
  if (process.platform !== 'win32') args.push('--no-sandbox', '--disable-dev-shm-usage');
  browserProc = cp.spawn(browserBin, args, {
    stdio: 'ignore',
    windowsHide: true,
    // 同上：无头 Chrome 在 Linux 上还挂着 zygote / crashpad 之类的孩子，
    // 自成进程组才能一次收干净；顺带 unref，免得子进程句柄吊着 Node 不退出。
    detached: process.platform !== 'win32'
  });
  if (typeof browserProc.unref === 'function') browserProc.unref();
  const list = await cdp.waitForHttp('http://127.0.0.1:' + cdpPort + '/json/list', 30000, 'DevTools /json/list');
  const targets = JSON.parse(list.text);
  let target = targets.filter(function (t) { return t.type === 'page' && t.webSocketDebuggerUrl; })[0];
  if (!target) throw new Error('/json/list 里没有 page target：' + fmt(targets.map(function (t) { return t.type; })));
  page = await cdp.cdpConnect(target.webSocketDebuggerUrl, 'cdp-page', 15000);

  const ver = await cdp.waitForHttp('http://127.0.0.1:' + cdpPort + '/json/version', 10000, 'DevTools /json/version');
  const verData = JSON.parse(ver.text);
  if (verData.webSocketDebuggerUrl) {
    browser = await cdp.cdpConnect(verData.webSocketDebuggerUrl, 'cdp-browser', 15000);
    try {
      await browser.send('Browser.setDownloadBehavior', {
        behavior: 'allow',
        downloadPath: downloadDir,
        eventsEnabled: true
      });
    } catch (e) {
      observations.push('Browser.setDownloadBehavior 不可用：' + e.message);
    }
  }
  return target;
}

async function attachPageInstrumentation() {
  await page.send('Page.enable');
  await page.send('Runtime.enable');
  // V8 精确覆盖率：导航前就开，跑完在收尾前取。
  // 这是 JS 侧唯一能覆盖到 app.js 的地方（jsunit 那层只碰得到不依赖 DOM 的纯逻辑）。
  // 用 Profiler 而不是 Coverage：无头 page target 上不认 Coverage.enable。
  try {
    await page.send('Profiler.enable');
    await page.send('Profiler.startPreciseCoverage', { callCount: true, detailed: true });
    coverageOn = true;
  } catch (e) {
    observations.push('Profiler.startPreciseCoverage 不可用，跳过 JS 覆盖率统计：' + e.message);
  }
  // headless 起手的页往往是「未聚焦」的，第一次程序化 setSelectionRange / addRange
  // 有可能不派发 selectionchange（真实用户用鼠标拖选时页面一定是聚焦的）。
  // 这里把页强制成聚焦态，选区用例才稳定；不支持就退回「重放选区」的兜底。
  try {
    await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  } catch (e) {
    observations.push('Emulation.setFocusEmulationEnabled 不可用（退回选区重放兜底）：' + e.message);
  }

  page.on('Runtime.consoleAPICalled', function (p) {
    if (p.type !== 'error' && p.type !== 'warning') return;
    const text = (p.args || []).map(function (a) {
      if (a && a.value !== undefined) return String(a.value);
      if (a && a.description) return a.description;
      return (a && a.type) || '';
    }).join(' ');
    const stack = ((p.stackTrace && p.stackTrace.callFrames) || [])
      .map(function (f) { return f.url + ':' + f.lineNumber; }).slice(0, 3).join(' <- ');
    problems.push({ c: currentCase, kind: 'console.' + p.type, text: text + (stack ? ' @ ' + stack : '') });
  });
  page.on('Runtime.exceptionThrown', function (p) {
    const d = p.exceptionDetails || {};
    const text = (d.exception && (d.exception.description || d.exception.value)) || d.text || '未知异常';
    const loc = (d.url || '') + (d.lineNumber !== undefined ? ':' + d.lineNumber : '');
    problems.push({ c: currentCase, kind: 'exception', text: text + (loc ? ' @ ' + loc : '') });
  });
  page.on('Page.javascriptDialogOpening', function (p) {
    const plan = dialogPlan.shift() || { accept: true, promptText: '' };
    dialogLog.push({ c: currentCase, type: p.type, message: p.message, accept: plan.accept, promptText: plan.promptText });
    page.send('Page.handleJavaScriptDialog', { accept: plan.accept, promptText: plan.promptText }).catch(function (e) {
      observations.push('Page.handleJavaScriptDialog 失败：' + e.message);
    });
  });
}

async function navigateToApp() {
  const t0 = Date.now();
  const loadP = page.waitForEvent('Page.loadEventFired', 20000, 'Page.loadEventFired');
  await page.send('Page.navigate', { url: 'http://127.0.0.1:' + appPort + '/' });
  await loadP;
  // 首屏就绪闸口：init() 里 loadFileList() → loadFile() 是异步的，
  // load 事件时列表往往还没填；这里用轮询等它填上，用例才不会被竞态坑。
  await jsWait(
    "return document.querySelectorAll('#fileSelect option').length >= 4;",
    15000,
    '首屏 #fileSelect 填上 3 份稿件'
  );
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md';",
    15000,
    '首屏自动加载第一份稿件'
  );
  const focus = await js("return document.hasFocus() + '/' + document.visibilityState;");
  observations.push('首屏就绪耗时（load → 列表填充 + 自动加载）：' + (Date.now() - t0) + 'ms；页聚焦 hasFocus/visibility=' + focus);
}

async function reloadApp() {
  const loadP = page.waitForEvent('Page.loadEventFired', 20000, 'reload 后的 Page.loadEventFired');
  await page.send('Page.reload', { ignoreCache: true });
  await loadP;
}

async function cleanup() {
  const notes = [];
  try { if (page) page.close(); } catch (e) { notes.push('断开 page CDP 失败: ' + e.message); }
  try {
    if (browser) {
      await browser.send('Browser.close', {}, 5000);
      browser.close();
    }
  } catch (e) {
    notes.push('Browser.close 失败（改用进程树）: ' + e.message);
    try { if (browser) browser.close(); } catch (e2) { /* noop */ }
  }
  await sleep(400); // 给浏览器进程一点自杀时间，免得 taskkill 报「进程不存在」
  const killed = [];
  const alive = function (proc, label) {
    if (!proc || !proc.pid) return false;
    if (proc.exitCode !== null || proc.signalCode !== null) return false; // 已经自己退了
    if (proc.killed) return false;
    killed.push(label + '#' + proc.pid);
    return true;
  };
  const chromeAlive = alive(browserProc, path.basename(browserBin));
  const serverAlive = alive(serverProc, 'just-edit');
  if (chromeAlive) notes.push.apply(notes, cdp.killTree(browserProc.pid, path.basename(browserBin)) || []);
  if (serverAlive) notes.push.apply(notes, cdp.killTree(serverProc.pid, 'just-edit') || []);
  if (!chromeAlive && browserProc) notes.push(path.basename(browserBin) + ' 进程已随 Browser.close 退出');
  const rm = await fixtures.removeTempRoot(tmpRoot, 10);
  notes.push.apply(notes, rm.notes || []);
  if (!rm.ok) notes.push('临时目录没删干净: ' + tmpRoot);
  return { notes: notes, killed: killed };
}

// ---------------- 用例 ----------------
const CASES = [];
function testCase(num, title, fn) {
  CASES.push({ num: num, title: title, fn: fn });
}

testCase(1, '首屏：标题 / 工具栏按钮 / 文件列表填进 #fileSelect / 无 console 错误', async function () {
  const doc = await js(
    "const ids = ['btnLoad','btnNew','btnSave','btnMode','btnFind','btnAnnotate','btnPrevFile','btnNextFile','btnExportJson','btnExportMd','ddFile','ddGit','fileSelect','annType','theme','menuAlpha','menuAlphaVal','author','status','docTitle','source','preview','annList','annCount','findPanel','findInput','replaceInput','btnFindNext','btnReplace','btnReplaceAll'];" +
    "const missing = ids.filter(function (i) { return !document.getElementById(i); });" +
    "return { title: document.title, missing: missing," +
    " fileOptions: Array.prototype.map.call(document.querySelectorAll('#fileSelect option'), function (o) { return o.value; }) };"
  );
  assertEq(doc.title, 'Just Edit · 在线稿件编辑审阅', 'document.title 不对');
  assertEq(doc.missing.length, 0, '首屏缺少这些控件：' + doc.missing.join(','));
  const expected = ['', 'ch01.md', 'concurrent.md', 'sub/another.md', 'unsafe.md'];
  assertEq(doc.fileOptions.join('|'), expected.join('|'), '#fileSelect 的选项不是 /api/files 那四份稿件');
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md';",
    10000,
    '首屏自动加载列表里第一份稿件（ch01.md）'
  );
  assertEq(problems.length, 0, '首屏阶段出现 console 错误/警告或异常：' + clip(fmt(problems), 400));
});

testCase(2, '加载 ch01.md：预览渲染出标题与段落，#docTitle 正确', async function () {
  await loadDocViaUI('ch01.md');
  const snap = await js(
    "const h1 = document.querySelector('#preview h1');" +
    "return {" +
    "  docTitle: document.querySelector('#docTitle').textContent.trim()," +
    "  h1: h1 ? h1.textContent.trim() : ''," +
    "  h1Id: h1 ? h1.id : ''," +
    "  paras: Array.prototype.slice.call(document.querySelectorAll('#preview p')).map(function (p) { return p.textContent.trim(); })," +
    "  sourceLen: document.querySelector('#source').value.length," +
    "  sourceHead: document.querySelector('#source').value.slice(0, 12)," +
    "  status: document.querySelector('#status').textContent.trim()" +
    "};"
  );
  assertEq(snap.docTitle, 'ch01.md', '#docTitle 应该是当前稿件路径');
  assertEq(snap.h1, '第一章 从一份旧稿件说起', '预览区没有渲染出一级标题');
  assert(/^h-\d+$/.test(snap.h1Id), '标题锚点 id 形状不对：' + snap.h1Id);
  assert(snap.paras.length >= 3, '预览区段落少于 3 段：' + snap.paras.length);
  assert(snap.paras.every(function (t) { return t.length > 60; }), '有段落过短（夹具没渲染全）：' + clip(fmt(snap.paras.map(function (t) { return t.length; }))));
  assert(snap.sourceLen > 200, '#source 里正文太短：' + snap.sourceLen);
  assertEq(snap.sourceHead, fixtures.CH01.slice(0, 12), '#source 里不是稿件原文开头');
  assert(/已加载 \d+ 条标注/.test(snap.status), '状态栏没有「已加载 N 条标注」：' + snap.status);
});

testCase(3, '选区标注条：出现 + 五个按钮文案 + 位于选区下方 + 透明度/模糊', async function () {
  await ensurePreviewMode();
  const sel = await selectInPreview(0, 0.3, 12);
  assertEq(sel.text.length, 12, '选区文本长度不对（夹具段落被改写过？）：' + sel.text);
  await expectSelBarShown();
  const g = await selBarGeom();
  assert(g, '.sel-bar 元素不存在（buildSelBar 没跑？）');
  assert(g.shown, '.sel-bar 没有 .show');
  assertEq(g.display, 'flex', '.sel-bar.show 的 display 应为 flex');
  const texts = g.buttons.map(function (b) { return b.text; });
  assertEq(texts.join('|'), '批注|高亮|增补|删除|替换', '标注条按钮文案不对');
  assertEq(g.buttons.map(function (b) { return b.type; }).join('|'), 'comment|highlight|insert|delete|replace', '标注条按钮的 data-type 不对');
  assert(g.selBox, '量不到选区包围盒');
  assert(g.rect.top >= g.selBox.bottom, '标注条不在选区包围盒下方：bar.top=' + g.rect.top.toFixed(1) + ' selBottom=' + g.selBox.bottom.toFixed(1));
  assert(g.rect.left >= g.selBox.right || g.rect.right <= g.selBox.left || g.rect.top >= g.selBox.bottom,
    '标注条与选区包围盒相交：bar=' + clip(fmt(g.rect)) + ' sel=' + clip(fmt(g.selBox)));
  const a = bgAlpha(g.bg);
  assert(a !== null, '解析不出 .sel-bar 的 backgroundColor：' + g.bg);
  assertNear(a, parseFloat(g.alphaVar), 0.005, '标注条背景 alpha 与 --menu-alpha(' + g.alphaVar + ') 不一致：' + g.bg);
  assert(/blur\(/.test(g.backdrop), '.sel-bar 没有 backdrop-filter：' + fmt(g.backdrop));
  global.__e2e = { barGeom: g, sel: sel };
});

testCase(4, '换选区：标注条贴着新选区下方 8px，left 随选区中心走', async function () {
  const prev = global.__e2e && global.__e2e.barGeom;
  assert(prev, '依赖用例 3 的基线数据（用例 3 未通过）');
  const sel2 = await selectInPreview(1, 0.45, 10);
  await expectSelBarShown();
  const g = await selBarGeom();
  assert(g.shown, '换选区后 .sel-bar 收起');
  assert(g.selBox, '量不到新选区包围盒');
  assertNear(g.rect.top - g.selBox.bottom, 8, 2, '标注条与新选区下沿的间距不是 8px 左右');
  assert(g.rect.top >= g.selBox.bottom, '标注条又压回选区上方了：' + clip(fmt(g.rect)) + ' vs ' + clip(fmt(g.selBox)));
  const cx = (g.selBox.left + g.selBox.right) / 2;
  const expectedLeft = Math.max(8, Math.min(cx - g.offsetWidth / 2, g.innerWidth - g.offsetWidth - 8));
  assertNear(g.rect.left, expectedLeft, 1.5, '标注条 left 没跟着选区中心走（期望 = clamp(中心 - 宽/2)）');
  assert(Math.abs(g.rect.left - prev.rect.left) > 4, '标注条 left 没随选区变化：' + prev.rect.left + ' → ' + g.rect.left);
});

testCase(5, '标注条点按钮落标注：卡片 +1、正文 span、#annCount、顶栏类型同步', async function () {
  const before = await cardSnapshot();
  assertEq(before.cardNum, 0, '用例前置条件：侧栏应还没有卡片');
  const sel = await selectInPreview(0, 0.3, 12);
  await expectSelBarShown();
  const pd = await js(
    "const bar = document.querySelector('.sel-bar.show');" +
    "const btn = bar.querySelector('button[data-type=\"highlight\"]');" +
    "if (!btn) throw new Error('标注条里没有 highlight 按钮');" +
    "const ev = new PointerEvent('pointerdown', { bubbles: true, cancelable: true });" +
    "btn.dispatchEvent(ev);" +
    "return { defaultPrevented: ev.defaultPrevented, label: btn.textContent.trim() };"
  );
  assertEq(pd.defaultPrevented, true, '标注条的 pointerdown 没有被 preventDefault（选区会被浏览器收掉）');
  assertEq(pd.label, '高亮', '按钮文案不对');
  planDialog({ accept: true, promptText: 'E2E 高亮意见' });
  await js(
    "document.querySelector('.sel-bar.show button[data-type=\"highlight\"]').click();" +
    "return true;"
  );
  await jsWait("return document.querySelectorAll('#annList .ann-card').length === " + (before.cardNum + 1) + ";", 6000, '侧栏卡片 +1');
  const after = await cardSnapshot();
  assertEq(after.cardNum, before.cardNum + 1, '侧栏卡片数量没 +1');
  assertEq(after.annCount, String(after.cardNum), '#annCount 与卡片数不一致');
  const card = after.cards[0];
  assertEq(card.badge, '高亮', '卡片徽章文案不对');
  assertEq(card.note, 'E2E 高亮意见', '卡片里的批注内容不对');
  assertEq(card.author, 'me', '卡片审阅人应该是 #author 里的 me');
  assertEq(after.spans.length, 1, '正文里标注 span 数量不对');
  assertEq(after.spans[0].cls, 'ann ann-highlight', '正文 span 的 class 不对');
  assertEq(after.spans[0].id, card.id, '正文 span 的 data-ann-id 与卡片对不上');
  assertEq(after.spans[0].text, sel.text, '正文 span 包住的文字与选区不一致');
  assertEq(after.annTypeSelect, 'highlight', '顶栏 #annType 没有同步成刚点的类型');
  assert(/已添加 1 条高亮/.test(after.status), '状态栏没写「已添加 1 条高亮」：' + after.status);
  assertEq(after.barShown, false, '落标注后标注条应收起');
  global.__e2e = Object.assign({}, global.__e2e, { annId: card.id });
});

testCase(6, '标注落盘与重载还原：接口里有这条，Page.reload 后卡片与 span 都在，savedAt 非空', async function () {
  const annId = global.__e2e && global.__e2e.annId;
  assert(annId, '依赖用例 5 的标注 id（用例 5 未通过）');
  const first = await fetchAnnotations('ch01.md');
  assertEq(first.status, 200, 'GET /api/annotations 状态码不对');
  assertEq((first.annotations || []).length, 1, '服务端标注数不对');
  assertEq(first.annotations[0].id, annId, '服务端标注 id 不对');
  assert(first.savedAt, 'GET /api/annotations 的 savedAt 为空（写过一次就该有水位）');

  await reloadApp();
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md' && " +
    "document.querySelector('#annCount').textContent.trim() === '1';",
    12000,
    '重载后自动加载 ch01.md 并还原 1 条标注'
  );
  const snap = await cardSnapshot();
  assertEq(snap.cardNum, 1, '重载后侧栏卡片数不对');
  assertEq(snap.annCount, '1', '重载后 #annCount 不对');
  assertEq(snap.spans.length, 1, '重载后正文里的标注 span 数不对');
  assertEq(snap.spans[0].id, annId, '重载后 span 的 data-ann-id 不对');
  assertEq(snap.cards[0].note, 'E2E 高亮意见', '重载后批注内容没还原');
  const again = await fetchAnnotations('ch01.md');
  assert(again.savedAt, '重载后 savedAt 仍为空');
  assertEq(again.savedAt, first.savedAt, '重载后 savedAt 变了（不该再写盘）');
  global.__e2e = Object.assign({}, global.__e2e, { savedAt: first.savedAt });
});

testCase(7, '修改标注：走卡片「修改」弹窗改类型与批注，created_at 不变、updated_at 变', async function () {
  const annId = global.__e2e && global.__e2e.annId;
  assert(annId, '依赖用例 5/6 的标注 id');
  const before = await waitServerAnnotations('ch01.md', function (d) {
    return (d.annotations || []).length === 1;
  }, 6000, '服务端还是那 1 条标注');
  const old = before.annotations[0];

  await clickCardButton('.ann-card[data-id="' + annId + '"]', '修改');
  await jsWait(
    "const m = document.querySelector('#modalRoot .modal');" +
    "return !!m && !!m.querySelector('#edType') && !!m.querySelector('#edNote');",
    4000,
    '「修改标注」弹窗打开（#edType / #edNote）'
  );
  const modalInfo = await js(
    "const m = document.querySelector('#modalRoot .modal');" +
    "return {" +
    "  head: (m.querySelector('.modal-head span') || {}).textContent || ''," +
    "  type: m.querySelector('#edType').value," +
    "  note: m.querySelector('#edNote').value," +
    "  author: m.querySelector('#edAuthor').value," +
    "  range: (m.querySelector('#edRange') || {}).textContent || ''," +
    "  ok: (m.querySelector('.modal-ok') || {}).textContent || ''" +
    "};"
  );
  assertEq(modalInfo.head, '修改标注', '弹窗标题不对');
  assertEq(modalInfo.type, 'highlight', '弹窗里类型应预选当前类型');
  assertEq(modalInfo.note, 'E2E 高亮意见', '弹窗里应带出当前批注');
  assert(/范围：「/.test(modalInfo.range), '弹窗里没显示当前范围：' + modalInfo.range);

  await js(
    "const m = document.querySelector('#modalRoot .modal');" +
    "m.querySelector('#edType').value = 'replace';" +
    "m.querySelector('#edNote').value = '改成替换类型（E2E）';" +
    "m.querySelector('#edAuthor').value = 'e2e-reviewer';" +
    "m.querySelector('.modal-ok').click();" +
    "return true;"
  );
  await jsWait(
    "return !document.querySelector('#modalRoot .modal') && " +
    "/^已修改标注（替换）/.test(document.querySelector('#status').textContent.trim());",
    6000,
    '弹窗关闭且状态栏显示「已修改标注（替换）」'
  );
  const snap = await cardSnapshot();
  assertEq(snap.cards[0].badge, '替换', '卡片徽章没变成「替换」');
  assertEq(snap.cards[0].note, '改成替换类型（E2E）', '卡片批注没变');
  assertEq(snap.cards[0].author, 'e2e-reviewer', '卡片审阅人没变');
  assertEq(snap.spans[0].cls, 'ann ann-replace', '正文 span 的 class 没跟着改');

  const after = await waitServerAnnotations('ch01.md', function (d) {
    const a = (d.annotations || [])[0];
    return a && a.type === 'replace' && a.note === '改成替换类型（E2E）';
  }, 8000, '服务端标注已更新');
  const nu = after.annotations[0];
  assertEq(nu.id, annId, '标注 id 变了（应当原地改）');
  assertEq(nu.type, 'replace', '服务端 type 没变');
  assertEq(nu.note, '改成替换类型（E2E）', '服务端 note 没变');
  assertEq(nu.author, 'e2e-reviewer', '服务端 author 没变');
  assert(Date.parse(nu.updated_at) > Date.parse(old.updated_at), '服务端 updated_at 没有推后：' + old.updated_at + ' → ' + nu.updated_at);
  assertEq(Date.parse(nu.created_at), Date.parse(old.created_at), '服务端 created_at 被改了：' + old.created_at + ' → ' + nu.created_at);
});

testCase(8, '标记解决与删除：卡片状态变化，删除后卡片/span/服务端都清干净', async function () {
  const annId = global.__e2e && global.__e2e.annId;
  const cardSel = '.ann-card[data-id="' + annId + '"]';
  await clickCardButton(cardSel, '标记解决');
  await jsWait(
    [
      'const c = document.querySelector(' + JSON.stringify(cardSel) + ');',
      'return !!c && c.classList.contains("resolved");'
    ].join(' '),
    6000,
    '卡片变成 resolved'
  );
  const mid = await cardSnapshot();
  assertEq(mid.cards[0].resolved, true, '卡片没有 resolved 类');
  assertEq(mid.cards[0].ops.join('|'), '定位|修改|重新打开|删除', '已解决后按钮文案应是「重新打开」');
  assertEq(mid.spans.length, 1, '标记解决不该把正文 span 去掉');
  await waitServerAnnotations('ch01.md', function (d) {
    const a = (d.annotations || [])[0];
    return a && a.status === 'resolved';
  }, 8000, '服务端 status 变成 resolved');

  planDialog({ accept: true }); // confirm('删除这条标注？')
  await clickCardButton('.ann-card[data-id="' + annId + '"]', '删除');
  await jsWait(
    "return document.querySelectorAll('#annList .ann-card').length === 0 && " +
    "document.querySelectorAll('#preview span.ann').length === 0 && " +
    "document.querySelector('#annCount').textContent.trim() === '0';",
    8000,
    '删除后卡片与正文 span 都消失'
  );
  const gone = await waitServerAnnotations('ch01.md', function (d) {
    return (d.annotations || []).length === 0;
  }, 8000, '服务端标注清空');
  assertEq(gone.status, 200, 'GET /api/annotations 状态码不对');
  const snap = await cardSnapshot();
  assertEq(snap.barShown, false, '删除标注不该弹出标注条');
});

testCase(9, '编辑与保存：编辑模式下不出标注条，点「保存」写回磁盘，状态栏「已保存」', async function () {
  const MARKER = 'E2E追加小节e9marker';
  await js("document.querySelector('#btnMode').click(); return true;");
  await jsWait(
    "return document.querySelector('#btnMode').textContent.trim() === '预览' && " +
    "getComputedStyle(document.querySelector('#source')).display !== 'none' && " +
    "getComputedStyle(document.querySelector('#preview')).display === 'none' && " +
    "document.querySelector('#btnAnnotate').disabled === true;",
    5000,
    '切到编辑模式（textarea 可见、预览隐藏、添加标注禁用）'
  );
  await js(
    "const ta = document.querySelector('#source');" +
    "ta.focus();" +
    "ta.setSelectionRange(20, 45);" +
    "return { sel: ta.value.slice(20, 45) };"
  );
  await assertHolds("!document.querySelector('.sel-bar.show')", 300, '编辑模式里选文字不该出现标注条');
  const modeProbe = await js("return { shown: !!document.querySelector('.sel-bar.show'), exists: !!document.querySelector('.sel-bar') };");
  assertEq(modeProbe.shown, false, '编辑模式下的 textarea 选区触发了标注条（state.mode 守卫失效）');

  await js(
    "const ta = document.querySelector('#source');" +
    "ta.value = ta.value + '\\n\\n## " + MARKER + "\\n\\n这一节由端到端测试追加，用来验证保存链路会把正文写回磁盘。\\n';" +
    "ta.dispatchEvent(new Event('input', { bubbles: true }));" +
    "return ta.value.length;"
  );
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md *';",
    4000,
    '改动后标题栏带星号'
  );
  await js("document.querySelector('#btnSave').click(); return true;");
  await jsWait(
    "return /^已保存 \\d+ 字节$/.test(document.querySelector('#status').textContent.trim());",
    8000,
    '状态栏显示「已保存 N 字节」'
  );
  const savedStatus = await js("return document.querySelector('#status').textContent.trim();");
  const titleAfterSave = await js("return document.querySelector('#docTitle').textContent.trim();");
  const raw = await js(
    "const r = await fetch('/api/file?path=ch01.md');" +
    "const text = await r.text();" +
    "return { status: r.status, text: text };"
  );
  assertEq(raw.status, 200, 'GET /api/file 状态码不对');
  assert(raw.text.indexOf(MARKER) >= 0, '保存后的正文里没有追加的小节标记');
  assert(raw.text.length > 200, '保存后的正文长度异常：' + raw.text.length);
  observations.push('用例 9 状态栏文案：' + savedStatus);
  // 保存成功后标题栏的星号必须收回：markDirty 打上「ch01.md *」，saveFile 落盘后要清掉，
  // 否则标题栏一直提示「有未保存改动」，用户会反复点保存。
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md';",
    4000,
    '保存之后标题栏不该再带星号'
  );
  assertEq(titleAfterSave, 'ch01.md', '保存后 #docTitle 仍显示未保存标记');
});

testCase(10, '查找替换：面板打开、两次「查找下一个」命中不同位置、全部替换改内容并提示', async function () {
  const KW = '稿件';
  const REP = '文稿';
  await js("document.querySelector('#btnFind').click(); return true;");
  await jsWait(
    "return getComputedStyle(document.querySelector('#findPanel')).display === 'block';",
    4000,
    '查找面板打开'
  );
  const mode = await js(
    "return { modeBtn: document.querySelector('#btnMode').textContent.trim()," +
    " focused: document.activeElement && document.activeElement.id };"
  );
  assertEq(mode.modeBtn, '预览', '打开查找面板应自动切到编辑模式');
  assertEq(mode.focused, 'findInput', '打开查找面板后焦点应在 #findInput');

  await js(
    "document.querySelector('#findInput').value = " + JSON.stringify(KW) + ";" +
    "document.querySelector('#replaceInput').value = " + JSON.stringify(REP) + ";" +
    "const v = document.querySelector('#source').value;" +
    "return { occurrences: v.split(" + JSON.stringify(KW) + ").length - 1 };"
  );
  const beforeHits = [];
  for (let i = 0; i < 2; i++) {
    await js("document.querySelector('#btnFindNext').click(); return true;");
    const hit = await js(
      "const ta = document.querySelector('#source');" +
      "return { start: ta.selectionStart, end: ta.selectionEnd, sel: ta.value.slice(ta.selectionStart, ta.selectionEnd)," +
      " status: document.querySelector('#status').textContent.trim() };"
    );
    assertEq(hit.sel, KW, '第 ' + (i + 1) + ' 次「查找下一个」选中的不是关键词');
    assertEq(hit.status, '已定位：' + KW, '第 ' + (i + 1) + ' 次查找的状态栏文案不对');
    beforeHits.push(hit);
  }
  assert(beforeHits[0].start !== beforeHits[1].start, '两次「查找下一个」命中同一处：' + fmt(beforeHits.map(function (h) { return h.start; })));
  const countBefore = await js(
    "const v = document.querySelector('#source').value;" +
    "return { old: v.split(" + JSON.stringify(KW) + ").length - 1, rep: v.split(" + JSON.stringify(REP) + ").length - 1 };"
  );
  assert(countBefore.old >= 3, '夹具里关键词出现次数少于 3：' + countBefore.old);

  planDialog({ accept: true }); // confirm('替换全部 "稿件"？')
  await js("document.querySelector('#btnReplaceAll').click(); return true;");
  await jsWait(
    "return /^已替换（长度变化 /.test(document.querySelector('#status').textContent.trim());",
    6000,
    '状态栏显示「已替换（长度变化 …）」'
  );
  const after = await js(
    "const v = document.querySelector('#source').value;" +
    "return { old: v.split(" + JSON.stringify(KW) + ").length - 1, rep: v.split(" + JSON.stringify(REP) + ").length - 1," +
    " status: document.querySelector('#status').textContent.trim() };"
  );
  assertEq(after.old, 0, '「全部替换」后正文里还有关键词：剩 ' + after.old + ' 处');
  assertEq(after.rep, countBefore.old + countBefore.rep, '「全部替换」后替换词数量不对');
  assert(/记得保存/.test(after.status), '状态栏没提醒保存：' + after.status);
  await js("document.querySelector('#btnSave').click(); return true;");
  await jsWait("return /^已保存 \\d+ 字节$/.test(document.querySelector('#status').textContent.trim());", 8000, '替换后保存成功');
  await js("document.querySelector('#btnCloseFind').click(); return true;");
  await jsWait("return getComputedStyle(document.querySelector('#findPanel')).display === 'none';", 4000, '查找面板关闭');
});

testCase(11, '主题与透明度：dark + menuAlpha=50 生效、写 localStorage，重载后仍生效', async function () {
  await js(
    "const t = document.querySelector('#theme');" +
    "t.value = 'dark';" +
    "t.dispatchEvent(new Event('change', { bubbles: true }));" +
    "const a = document.querySelector('#menuAlpha');" +
    "a.value = '50';" +
    "a.dispatchEvent(new Event('input', { bubbles: true }));" +
    "return true;"
  );
  await jsWait(
    "return document.documentElement.getAttribute('data-theme') === 'dark' && " +
    "getComputedStyle(document.documentElement).getPropertyValue('--menu-alpha').trim() === '0.50' && " +
    "document.querySelector('#menuAlphaVal').textContent.trim() === '50%';",
    5000,
    'data-theme=dark、--menu-alpha=0.50、#menuAlphaVal=50%'
  );
  const store = await js(
    "return { theme: localStorage.getItem('just-edit.theme'), alpha: localStorage.getItem('just-edit.menuAlpha') };"
  );
  assertEq(store.theme, 'dark', "localStorage['just-edit.theme'] 不对");
  assertEq(store.alpha, '50', "localStorage['just-edit.menuAlpha'] 不对");
  const metaScheme = await js("const m = document.querySelector('meta[name=\"color-scheme\"]'); return m ? m.getAttribute('content') : '';");
  assertEq(metaScheme, 'dark', 'meta color-scheme 没跟着切深色');

  await reloadApp();
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md' && " +
    "getComputedStyle(document.documentElement).getPropertyValue('--menu-alpha').trim() === '0.50';",
    12000,
    '重载后 --menu-alpha 仍是 0.50'
  );
  const reloaded = await js(
    "return {" +
    " theme: document.documentElement.getAttribute('data-theme')," +
    " alphaVar: getComputedStyle(document.documentElement).getPropertyValue('--menu-alpha').trim()," +
    " slider: document.querySelector('#menuAlpha').value," +
    " label: document.querySelector('#menuAlphaVal').textContent.trim()," +
    " themeSelect: document.querySelector('#theme').value" +
    "};"
  );
  assertEq(reloaded.theme, 'dark', '重载后 data-theme 不是 dark');
  assertEq(reloaded.alphaVar, '0.50', '重载后 --menu-alpha 不是 0.50');
  assertEq(reloaded.slider, '50', '重载后 #menuAlpha 滑块值不是 50');
  assertEq(reloaded.label, '50%', '重载后 #menuAlphaVal 不是 50%');
  assertEq(reloaded.themeSelect, 'dark', '重载后 #theme 下拉不是 dark');

  // 标注条的实际背景 alpha 要跟着 --menu-alpha 走
  await ensurePreviewMode();
  await selectInPreview(0, 0.2, 10);
  await expectSelBarShown();
  const g = await selBarGeom();
  assertNear(bgAlpha(g.bg), 0.5, 0.005, '透明度设成 50 后标注条背景 alpha 不对：' + g.bg);
});

testCase(12, '乐观并发：外部先写标注推水位，UI 再保存被 409 挡下且不落盘', async function () {
  await loadDocViaUI('concurrent.md');
  const base = await fetchAnnotations('concurrent.md');
  assertEq(base.status, 200, 'GET /api/annotations?path=concurrent.md 状态码不对');
  const extId = 'ann_ext_' + Date.now();
  const pushed = await js(
    "const base = { savedAt: " + JSON.stringify(base.savedAt) + ", list: " + JSON.stringify(base.annotations || []) + "};" +
    "const ext = { id: " + JSON.stringify(extId) + ", type: 'comment', author: '另一台机器', note: '外部改动', " +
    "range: { start: 5, end: 15, text: '并发用例专用' }, status: 'open', " +
    "created_at: new Date().toISOString(), updated_at: new Date().toISOString() };" +
    "const r = await fetch('/api/annotations?path=concurrent.md', {" +
    "  method: 'POST', headers: { 'Content-Type': 'application/json' }," +
    "  body: JSON.stringify({ annotations: base.list.concat([ext]), ifSavedAt: base.savedAt })" +
    "});" +
    "const d = await r.json();" +
    "return { status: r.status, savedAt: d.savedAt, count: d.count };"
  );
  assertEq(pushed.status, 200, '模拟「另一处改动」的 POST 没成功');
  assert(pushed.savedAt, 'POST 后没回 savedAt');
  assert(pushed.savedAt !== base.savedAt, '外部改动后 savedAt 水位没被推进：' + base.savedAt + ' → ' + pushed.savedAt);

  await ensurePreviewMode();
  await js("document.querySelector('#annType').value = 'insert'; return true;");
  await selectInPreview(0, 0.5, 9);
  await expectSelBarShown();
  planDialog({ accept: true, promptText: 'UI端未落盘标注' });
  await js("document.querySelector('#btnAnnotate').click(); return true;");
  await jsWait(
    "return document.querySelector('#status').textContent.indexOf('已被别处改动') >= 0;",
    8000,
    '状态栏出现「已被别处改动」提示'
  );
  const status = await js("return document.querySelector('#status').textContent.trim();");
  assertEq(status, '标注已被别处改动，请重新加载稿件后再编辑', '409 的状态栏文案不是预期那句');
  const snap = await cardSnapshot();
  assertEq(snap.cardNum, 1, 'UI 本地应当有一条刚加的标注（409 只提示，不回滚本地列表）');
  const uiId = snap.cards[0].id;
  assert(uiId !== extId, 'UI 本地卡片 id 与外部标注撞了');

  // 被 409 挡下的那条确实没落盘，界面上必须留一个可见痕迹（侧栏「标注未保存」），
  // 否则卡片还在侧栏，用户会以为已经存上了。
  await jsWait(
    "const d = document.querySelector('#annDirty'); return !!d && !d.hidden;",
    4000,
    '409 之后侧栏该出现「标注未保存」提示'
  );
  const hint = await js(
    "const d = document.querySelector('#annDirty');" +
    "return d ? { hidden: d.hidden, text: d.textContent.trim(), visible: getComputedStyle(d).display !== 'none' } : null;"
  );
  if (!hint) {
    assert(false, '页面里缺 #annDirty 元素');
  } else {
    assertEq(hint.hidden, false, '409 之后 #annDirty 应当显示');
    assertEq(hint.visible, true, '#annDirty 显示但被 CSS 藏起来了');
    observations.push('用例 12 侧栏未保存提示：' + hint.text);
  }

  const server = await fetchAnnotations('concurrent.md');
  const ids = (server.annotations || []).map(function (a) { return a.id; });
  assertEq(ids.length, 1, '服务端标注数不对（UI 那次保存不该落盘）：' + fmt(ids));
  assert(ids.indexOf(extId) >= 0, '服务端里丢了外部那条：' + fmt(ids));
  assert(ids.indexOf(uiId) < 0, '服务端里出现了 UI 那次被 409 挡下的标注：' + fmt(ids));
  const notes = (server.annotations || []).map(function (a) { return a.note; });
  assert(notes.indexOf('UI端未落盘标注') < 0, '服务端 note 里出现了不该有的那条：' + fmt(notes));

  // 重新加载稿件 = 采纳服务端版本，未保存提示必须跟着收回去
  planDialog({ accept: true });
  await loadDocViaUI('concurrent.md');
  await jsWait(
    "const d = document.querySelector('#annDirty'); return !!d && d.hidden;",
    4000,
    '重新加载稿件后「标注未保存」提示该收起'
  );
  observations.push('用例 12：409 后本地卡片仍留在侧栏（不回滚，避免顶掉别人的改动），但侧栏有「标注未保存」提示；重新加载稿件后提示收起');
});

testCase(13, '导出：#btnExportJson / #btnExportMd 的跳转地址正确，接口 200 + Content-Disposition', async function () {
  await loadDocViaUI('ch01.md');
  const checks = [
    { btn: '#btnExportJson', api: '/api/export/json?path=ch01.md', disposition: 'ch01.annotations.json', contentType: 'application/json' },
    { btn: '#btnExportMd', api: '/api/export/md?path=ch01.md', disposition: 'ch01.reviewed.md', contentType: 'text/markdown' }
  ];
  for (const c of checks) {
    const got = await js(
      "const r = await fetch(" + JSON.stringify(c.api) + ");" +
      "const t = await r.text();" +
      "return { status: r.status, cd: r.headers.get('content-disposition'), ct: r.headers.get('content-type'), len: t.length, head: t.slice(0, 60) };"
    );
    assertEq(got.status, 200, c.api + ' 状态码不对');
    assert(got.cd && got.cd.indexOf(c.disposition) >= 0, c.api + ' 的 Content-Disposition 不对：' + fmt(got.cd));
    assert(got.ct && got.ct.indexOf(c.contentType) === 0, c.api + ' 的 Content-Type 不对：' + fmt(got.ct));
    assert(got.len > 20, c.api + ' 响应体太短：' + got.len);
    assert(got.head.length > 0, c.api + ' 响应体为空');
  }
  const jsonBody = await js(
    "const r = await fetch('/api/export/json?path=ch01.md');" +
    "const d = await r.json();" +
    "return { file: d.file, count: (d.annotations || []).length };"
  );
  assertEq(jsonBody.file, 'ch01.md', '导出 JSON 里的 file 字段不对');
  assertEq(jsonBody.count, 0, '导出 JSON 里标注数应为 0（用例 8 已删光）');

  // 真实按钮：拦下导航请求，确认跳转地址就是上面那个 URL
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/export/*', requestStage: 'Request' }] });
  try {
    for (const c of checks) {
      const pausedP = page.waitForEvent('Fetch.requestPaused', 6000, c.btn + ' 的导航请求');
      await js("document.querySelector(" + JSON.stringify(c.btn) + ").click(); return true;");
      const paused = await pausedP;
      const url = (paused.request && paused.request.url) || '';
      const expected = 'http://127.0.0.1:' + appPort + c.api;
      assertEq(url, expected, c.btn + ' 点击后的跳转地址不对');
      await page.send('Fetch.continueRequest', { requestId: paused.requestId }).catch(function (e) {
        observations.push(c.btn + ' 的导出请求放行失败：' + e.message);
      });
    }
  } finally {
    await page.send('Fetch.disable').catch(function () { /* noop */ });
  }
});

testCase(14, '渲染安全与稿件内跳转：危险协议不成锚点，相对链接就地切稿件', async function () {
  await loadDocViaUI('unsafe.md');
  // loadDocViaUI 只负责点「加载」，不保证预览已经换成这份稿件 —— 先等到它的内容出现再取样，
  // 否则偶发会拿上一篇稿件的预览做断言（首轮就跑红过一次）。
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'unsafe.md' &&" +
    "  document.querySelector('#preview').textContent.indexOf('危险写法一') >= 0;",
    8000,
    'unsafe.md 已加载并渲染进预览区'
  );
  const snap = await js(
    "const pv = document.querySelector('#preview');" +
    "const bad = pv.querySelectorAll('a[href^=\"javascript:\"], a[href^=\"data:\"], a[href^=\"vbscript:\"], img[src^=\"javascript:\"], img[src^=\"data:\"]');" +
    "const anchors = Array.from(pv.querySelectorAll('a')).map(function (a) {" +
    "  return { href: a.getAttribute('href'), target: a.getAttribute('target'), rel: a.getAttribute('rel'), md: a.getAttribute('data-md-link') || '' };" +
    "});" +
    "return { danger: bad.length, text: pv.textContent, anchors: anchors };"
  );
  assertEq(snap.danger, 0, '预览区里出现了危险协议的锚点或图片：' + clip(fmt(snap.anchors), 400));
  // 危险写法要按字面文本留在正文里，用户能看出稿件里写了这么个东西
  for (const lit of [
    '[坏链](javascript:alert(1))',
    '[数据链](data:text/html;base64,PHNjcmlwdD4=)',
    '[脚本链](vbscript:msgbox(1))',
    '![坏图](javascript:alert(2))'
  ]) {
    assert(snap.text.includes(lit), '危险写法没有按字面文本显示：' + lit);
  }
  // 正常写法不受影响
  const ext = snap.anchors.filter(function (a) { return a.href === 'https://example.com/x'; })[0];
  if (!ext) throw new Error('正常外链没渲染出来：' + clip(fmt(snap.anchors), 400));
  assertEq(ext.target, '_blank', '外链应当新窗口打开');
  assertEq(ext.rel, 'noopener', '外链应当带 rel=noopener');
  const rel = snap.anchors.filter(function (a) { return a.href === 'ch01.md'; })[0];
  if (!rel) throw new Error('相对链接没渲染出来：' + clip(fmt(snap.anchors), 400));
  assertEq(rel.md, '1', '相对链接该打 data-md-link，由 app.js 就地解析成稿件路径');

  // 点这个相对链接应当在预览区里就地切稿件，而不是让浏览器去请求 /ch01.md（那样必然 404）
  planDialog({ accept: true });
  await js(
    "const a = Array.from(document.querySelectorAll('#preview a[data-md-link]'))" +
    ".filter(function (x) { return x.getAttribute('href') === 'ch01.md'; })[0];" +
    "a.click(); return true;"
  );
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md';",
    8000,
    '点相对链接后应就地切到 ch01.md'
  );
});

testCase(15, '全程零 console 错误 / 零未捕获异常', async function () {
  const bad = problems.filter(function (p) { return p.kind === 'exception'; });
  const logs = problems.filter(function (p) { return p.kind !== 'exception'; });
  assertEq(logs.length, 0, 'console error/warning 不为 0：' + clip(fmt(logs), 600));
  assertEq(bad.length, 0, '未捕获异常不为 0：' + clip(fmt(bad), 600));
});

// ---------------- JS 覆盖率（浏览器侧，V8 精确覆盖率）----------------

// 把 Profiler.takePreciseCoverage 的结果按文件累积到 covStore。
// 每跑完一条用例就取一次：Page.reload 之后旧脚本实例会被丢掉，只取最后一次会漏掉
// 刷新之前执行过的代码（app.js 里的 editAnnotation 就是这么被算成未覆盖的）。
async function harvestCoverage() {
  if (!coverageOn) return 'Profiler 覆盖率未开启';
  let prof;
  try {
    prof = await page.send('Profiler.takePreciseCoverage', {}, 20000);
  } catch (e) {
    return '取 JS 覆盖率失败：' + e.message;
  }
  for (const entry of (prof.result || [])) {
    const raw = String(entry.url || entry.scriptURL || '');
    const m = raw.match(/\/js\/([A-Za-z0-9_.-]+\.js)/);
    if (!m) continue;
    const name = m[1];
    const srcPath = path.resolve(__dirname, '..', 'static', 'js', name);
    if (!fs.existsSync(srcPath)) continue; // 服务端发的也许与仓库版本不同，找不到就不算
    const src = fs.readFileSync(srcPath, 'utf8');
    const len = src.length;
    if (!covStore[name]) covStore[name] = { src: src, hits: new Int32Array(len).fill(-1) };
    const rec = covStore[name];
    const ranges = [];
    for (const fn of (entry.functions || [])) for (const r of fn.ranges) ranges.push(r);
    ranges.sort(function (a, b) { return a.startOffset - b.startOffset || b.endOffset - a.endOffset; });
    const painted = new Int32Array(len).fill(-1);
    for (const r of ranges) {
      const s = Math.max(0, Math.min(len, r.startOffset));
      const e = Math.max(0, Math.min(len, r.endOffset));
      for (let i = s; i < e; i++) painted[i] = r.count;
    }
    for (let i = 0; i < len; i++) {
      if (painted[i] > 0 || rec.hits[i] <= 0) rec.hits[i] = Math.max(rec.hits[i], painted[i]);
    }
  }
  return null;
}

// 由 covStore 算出每个文件的行覆盖率（口径与 jsunit/coverage.cjs 一致：
// 只统计有内容的行；空行没有可判定的字符，不进分母）。
function jsCoverageRows() {
  const rows = [];
  for (const name of Object.keys(covStore).sort()) {
    const rec = covStore[name];
    const lines = rec.src.split('\n');
    let off = 0;
    let counted = 0;
    let hitLines = 0;
    const uncovered = [];
    for (let ln = 0; ln < lines.length; ln++) {
      const start = off;
      const end = off + lines[ln].length;
      off = end + 1;
      if (lines[ln].trim() === '') continue;
      counted++;
      let hit = false;
      for (let i = start; i < end; i++) {
        if (rec.hits[i] > 0) { hit = true; break; }
      }
      if (hit) hitLines++; else uncovered.push(ln + 1);
    }
    rows.push({
      file: name,
      lines: Number((hitLines * 100 / counted).toFixed(2)),
      coveredLines: hitLines,
      countedLines: counted,
      uncoveredLines: uncovered
    });
  }
  return rows;
}

async function jsCoverageReport() {
  if (!coverageOn) return ['Profiler 覆盖率未开启，本轮没有 JS 覆盖率数据'];
  const harvestErr = await harvestCoverage();
  if (harvestErr) return [harvestErr];
  const rows = jsCoverageRows();
  if (!rows.length) {
    return ['覆盖率数据里没有 /js/*.js 的脚本条目'];
  }

  // 与 jsunit 层（coverage-js.json，由 build.ps1/build.sh 的 jstest 目标产出）合并：
  // 一行只要任意一层执行到过就算覆盖，所以合并后的未覆盖行 = 两层未覆盖行的交集。
  const unitFile = path.resolve(__dirname, '..', 'coverage-js.json');
  let unit = {};
  if (fs.existsSync(unitFile)) {
    try {
      const parsed = JSON.parse(fs.readFileSync(unitFile, 'utf8'));
      unit = parsed.files || {};
    } catch (e) {
      observations.push('读 coverage-js.json 失败，只报浏览器层：' + e.message);
      unit = {};
    }
  } else {
    observations.push('没找到 coverage-js.json（先跑 build.ps1 -Target jstest 就能合并 JS 两层覆盖率）');
  }

  for (const r of rows) {
    const u = unit[r.file];
    if (!u || !Array.isArray(u.uncoveredLines)) { r.combined = r.lines; continue; }
    const set = new Set(u.uncoveredLines);
    const both = r.uncoveredLines.filter(function (ln) { return set.has(ln); });
    r.combined = Number(((r.countedLines - both.length) * 100 / r.countedLines).toFixed(2));
    r.uncoveredByBoth = both;
  }

  console.log('');
  console.log('JS 覆盖率（来源：本轮 e2e 真实操作，V8 精确覆盖率按行聚合；合计列并入 jsunit 层）');
  console.log('文件                浏览器 %    合计 %   已覆盖/统计行   未覆盖行数');
  for (const r of rows) {
    console.log(r.file.padEnd(20) + ' ' + String(r.lines.toFixed(2)).padStart(8) + ' ' +
      String(r.combined.toFixed(2)).padStart(8) + '   ' +
      (r.coveredLines + '/' + r.countedLines).padStart(14) + '   ' + r.uncoveredLines.length);
  }
  try {
    const out = path.resolve(__dirname, '..', 'coverage-js-browser.json');
    fs.writeFileSync(out, JSON.stringify({ generatedBy: 'e2e/run.cjs', files: rows }, null, 2));
    console.log('明细已写出：' + out + '（含每份文件的未覆盖行号）');
  } catch (e) {
    console.log('写 coverage-js-browser.json 失败：' + e.message);
  }

  const bad = [];
  for (const name of Object.keys(JS_COV_FLOORS)) {
    const row = rows.filter(function (r) { return r.file === name; })[0];
    if (!row) { bad.push(name + ' 没出现在覆盖率数据里'); continue; }
    if (row.lines < JS_COV_FLOORS[name]) {
      bad.push(name + ' 行覆盖 ' + row.lines.toFixed(2) + '% < 下限 ' + JS_COV_FLOORS[name] + '%');
    }
  }
  if (bad.length) console.log('JS 覆盖率未达标：\n  - ' + bad.join('\n  - '));
  else console.log('JS 覆盖率下限检查通过。');
  return bad;
}

// ---------------- 主流程 ----------------
function pickBrowser() {
  const env = process.env.JE_E2E_BROWSER; // 想指定 / 强制某个浏览器时用这个（见 e2e/README.md）
  if (env) {
    if (!fs.existsSync(env)) throw new Error('JE_E2E_BROWSER 指向的程序不存在：' + env);
    return env;
  }
  for (const p of BROWSER_CANDIDATES) {
    if (fs.existsSync(p)) return p;
  }
  const sep = process.platform === 'win32' ? ';' : ':';
  for (const dir of (process.env.PATH || '').split(sep)) {
    if (!dir) continue;
    for (const name of BROWSER_NAMES) {
      const p = path.join(dir, name);
      if (fs.existsSync(p)) return p;
    }
  }
  throw new Error('找不到本机 Chrome / Chromium / Edge，试过的路径：' + BROWSER_CANDIDATES.join(' , ') +
    '，以及 PATH 里的 ' + BROWSER_NAMES.join(' / '));
}

function goBuild() {
  const goExe = process.platform === 'win32' ? 'go' : 'go';
  const r = cp.spawnSync(goExe, ['build', '-o', exePath, '.'], { cwd: REPO, stdio: 'inherit' });
  if (r.status !== 0) {
    throw new Error('go build 失败（退出码 ' + r.status + '）：' + (r.stderr ? String(r.stderr) : '') + (r.error ? r.error.message : ''));
  }
  if (!fs.existsSync(exePath)) throw new Error('go build 完成但没产出 ' + exePath);
}

async function main() {
  const startedAt = Date.now();
  browserBin = pickBrowser();
  tmpRoot = fixtures.createTempRoot('je-e2e-run');
  docsDir = path.join(tmpRoot, 'docs');
  fs.mkdirSync(docsDir, { recursive: true });
  for (const rel of Object.keys(fixtures.FIXTURES)) {
    const abs = path.join(docsDir, rel.split('/').join(path.sep));
    fs.mkdirSync(path.dirname(abs), { recursive: true });
    fs.writeFileSync(abs, fixtures.FIXTURES[rel], 'utf8');
  }
  profileDir = path.join(tmpRoot, 'chrome-profile');
  downloadDir = path.join(tmpRoot, 'downloads');
  fs.mkdirSync(profileDir, { recursive: true });
  fs.mkdirSync(downloadDir, { recursive: true });
  exePath = path.join(tmpRoot, 'just-edit-e2e.exe');

  console.log('== just-edit 前端端到端测试 ==');
  console.log('仓库目录 : ' + REPO);
  console.log('临时目录 : ' + tmpRoot);
  console.log('稿件目录 : ' + docsDir);
  console.log('浏览器   : ' + browserBin);
  console.log('Node     : ' + process.version + '（内置 WebSocket）');

  goBuild();
  console.log('二进制   : ' + exePath + '（go build 完成）');

  await startServer();
  console.log('被测服务 : http://127.0.0.1:' + appPort + '（PID ' + serverProc.pid + '）');

  const target = await startBrowser();
  console.log('DevTools : http://127.0.0.1:' + cdpPort + '（PID ' + browserProc.pid + '，target ' + target.id + '）');

  await attachPageInstrumentation();
  await navigateToApp();

  const failures = [];
  for (const c of CASES) {
    currentCase = c.num + '. ' + c.title;
    const before = problems.length;
    let err = null;
    try {
      await c.fn();
    } catch (e) {
      err = e;
    }
    const during = problems.slice(before);
    if (!err && during.length) {
      err = new Error('用例期间出现 console/异常问题：' + clip(fmt(during.slice(0, 3)), 500));
    }
    if (err) {
      failures.push(c.num);
      console.log('[FAIL] ' + c.num + '. ' + c.title);
      console.log('       ↳ ' + clip(err.message, 900).split('\n').join('\n       '));
      if (during.length) {
        for (const p of during) console.log('       ↳ ' + p.kind + ' @ ' + p.c + ': ' + clip(p.text, 300));
      }
    } else {
      console.log('[PASS] ' + c.num + '. ' + c.title);
    }
    // 每条用例后取一次覆盖率并累积：刷新页面前执行过的代码只存在于旧脚本实例里，
    // 等到最后一次性取会漏掉它们。
    if (coverageOn) {
      const covErr = await harvestCoverage();
      if (covErr) observations.push(covErr);
    }
  }

  console.log('');
  console.log('原生对话框交互 ' + dialogLog.length + ' 次：' +
    fmt(dialogLog.map(function (d) { return '[' + d.c.split('.')[0] + '] ' + d.type; })).slice(0, 400));
  if (observations.length) {
    console.log('观察记录：');
    for (const o of observations) console.log('  - ' + o);
  }
  console.log('console error/warning 累计 : ' + problems.length);
  if (problems.length) {
    for (const p of problems) console.log('  ! ' + p.kind + ' @ ' + p.c + ': ' + clip(p.text, 300));
  }
  console.log('===== 汇总：' + CASES.length + ' 个用例，PASS ' + (CASES.length - failures.length) + '，FAIL ' + failures.length +
    (failures.length ? '（失败编号：' + failures.join(', ') + '）' : '') + ' =====');

  // 覆盖率要在关掉浏览器前取（takePreciseCoverage 走的是 page target）
  const jsCovBad = await jsCoverageReport();

  const clean = await cleanup();
  console.log('收尾：' + (clean.killed.length ? '已断开 CDP 并杀掉 ' + clean.killed.join('、') : '无子进程可杀'));
  if (clean.notes.length) console.log('收尾备注：' + clean.notes.join(' | '));
  console.log('耗时    : ' + ((Date.now() - startedAt) / 1000).toFixed(1) + ' 秒');
  const code = (failures.length || jsCovBad.length) ? 1 : 0;
  process.exitCode = code;
  scheduleHardExit(code);
}

// 收尾之后仍可能有句柄不放手（无头 Chrome 的 WebSocket 半关、Linux 上没退干净的子进程）。
// 那种情况下 Node 会一直等在事件循环上：结果全打完了，runner 却干等到超时（Linux CI 上真的卡了 15 分钟）。
// 所以挂一个 unref 的看门狗：正常情况下它不吊着事件循环；真有句柄没放手时，1.5 秒后强制退出。
// 想看是谁没放手，设 JE_E2E_DEBUG_HANDLES=1，触发时会打一句活跃句柄清单。
function scheduleHardExit(code) {
  const t = setTimeout(function () {
    console.log('看门狗：1.5 秒后仍有句柄没放手，强制退出（退出码 ' + code + '）');
    if (process.env.JE_E2E_DEBUG_HANDLES === '1') {
      try {
        const names = process._getActiveHandles().map(function (h) {
          return (h && h.constructor && h.constructor.name) || '匿名句柄';
        });
        console.log('  活跃句柄 ' + names.length + ' 个：' + (names.join(' , ') || '（空）'));
      } catch (e) { /* 内部 API 拿不到就算了 */ }
    } else {
      console.log('  （设 JE_E2E_DEBUG_HANDLES=1 可以再打出句柄清单）');
    }
    process.exit(code);
  }, 1500);
  if (typeof t.unref === 'function') t.unref();
}

main().catch(async function (e) {
  console.error('[FATAL] ' + ((e && e.stack) || e));
  try {
    const clean = await cleanup();
    if (clean.notes.length) console.error('收尾备注：' + clean.notes.join(' | '));
  } catch (e2) {
    console.error('收尾也失败了：' + ((e2 && e2.message) || e2));
  }
  process.exitCode = 1;
  scheduleHardExit(1);
});
