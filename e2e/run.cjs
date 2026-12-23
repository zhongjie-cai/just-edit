'use strict';
// run.cjs —— just-edit 前端端到端测试唯一入口：node e2e/run.cjs
//
// 零第三方依赖：只用 Node 内置模块 + Node >= 21 的内置 WebSocket，直接说 Chrome DevTools Protocol。
// 流程：go build 出被测二进制 → 起 just-edit（临时稿件目录 + 空闲端口 + 开启登录的两个环境变量）
// → 起 headless Chrome/Edge → 连 page target 的 CDP → 在「就绪」阶段走真实登录表单解锁界面
// → 跑 23 个用例（每条独立 PASS/FAIL；其中一条会在中途把服务按原端口换口令重启）→ 收尾杀进程、删临时目录。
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

// ---------------- 登录（被测服务整程都开着登录） ----------------
// JUST_EDIT_LOGIN_USER 与 JUST_EDIT_LOGIN_PASS 两个都非空，Go 侧 withAuth 才启用（见 auth.go）。
// 整套用例都在「启用登录」的模式下跑，不测「不配登录」的分支（那是 Go 侧 auth_test.go 的事）。
// 凭据故意用中文 + 带空格：钉住「按 UTF-8 比较，不是 ASCII 也能登录」这条。
// 用户名两端多打的空格由前端 trim（app.js attemptLogin），服务端读环境变量时也 TrimSpace ——
// 用例 15 就是拿 ' 编辑 ' 登录的，专门覆盖这条口径一致。
// 挑战头只对「导航请求」发（auth.go wantsLoginChallenge），所以页内 fetch 的 401 能正常回到 JS。
const LOGIN_USER = '编辑';
const LOGIN_PASS = 'p@ss 词';
const LOGIN_WRONG_PASS = 'p@ss 词不对';
const LOGIN_PASS2 = 'p@ss 词第二轮'; // 用例 16「凭据轮换」重启服务时换上的第二个口令

// 夹具名单（服务端按路径字节序返回，JS 的 sort 对 BMP 字符同序，见 fixtures.sortedPaths 注释）。
// 凡是断 #fileSelect 的地方都用这两个，加夹具不用到处改断言：DOC_OPTIONS = 占位 + 稿件数。
const DOC_PATHS = fixtures.sortedPaths();
const DOC_OPTIONS = DOC_PATHS.length + 1;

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
const downloadEvents = []; // Browser.downloadWillBegin / downloadProgress 事件（导出用例用）
// activePass：当前生效的口令。用例 16 会在跑测中途把服务按同一端口重启并换口令，
// 于是 Node 侧自检、页内 fetch 包装器的 b64、后续用例的 fetch 全都跟着它走（见 restartServerWithPassword）。
let activePass = LOGIN_PASS;
// 页内请求的实际请求头与响应状态（Network 域，只读不拦）：断「包装器到底注入没注入凭据」用。
const netReq = []; // { id, url, method, auth, status }
let netOn = false;
let serverStopping = false; // 用例 16 主动重启服务时，别把「进程退出」记成提前退出

// JS_COV_FLOORS：浏览器层的行覆盖率下限（口径与 jsunit/coverage.cjs 一致：只统计有内容的行）。
// 本机实测（登录整链 + 凭据轮换 + 导出下载名两条退路 + Git 克隆菜单/失败回滚/克隆进度轮询 + 提交身份 +
// 远端操作进度区与「服务器日志 / 诊断」面板 + frp 徽标的鉴权缺口警示（含详情弹窗）+
// 稿件正文水位的三个出口 + 上传带水位（含弹窗三条说明行与两类 409）+ Git 单文件 diff 面板
// （状态表、上色、转义、长行、复制、口径切换、未跟踪 / 读不到 / 没有差异），23 条）：
//   app.js 86.83%、annotations.js 93.58%、markdown.js 97.85%。
// 下限按「实测往下留 4~7 个点」取：app.js 64 → 70 → 72 → 76 → 80（这一轮新增的三条把以前点不到的
// 一整片路径都点开了：saveFile 的水位分支 reportSaveFailure / openManuscriptConflict /
// overwriteManuscript / reloadServerCopy，上传整块 openUpload / uploadWatermark /
// syncUploadHashNote / 三条说明行与两类 409 的文案，以及 Git 状态表 + 整个 diff 面板
// （gitStatusPanel / openFileDiff / showDiff / fail / 复制 / diffRowClass / buildDiffRows /
// diffRowsHtml / diffScopeText / diffSummaryText / diffErrText）——app.js 从 73.71% 抬到 86.83%；
// 下限跟着抬才有「用例被删就变红」的效力）；
// annotations.js / markdown.js 维持 90 / 95（这两份的浏览器层没变化，抬太高会让 Linux CI / Edge 的抖动变红）。
// app.js 剩下没被点到的 294 行主要是：新建分支 / 切换分支 / 提交变更 / fetch / pull / push 那几个弹窗、
// 上一个·下一个稿件（stepFile）、新建稿件的 prompt 路径、标注读取失败与标注保存失败那两个 catch、
// 水位形状非法（400 invalid content hash）那两条、diff 的 binary / truncated / 未知 target / 复制失败退路，
// 外加两处刻意留着的：attemptLogin 的网络异常 catch（要传输层失败才走得到）与
// filenameFromDisposition 里「filename= 不带引号」那条正则（现代服务端不会这么发）。
// 想抬数字就往 run.cjs 里加用例；确认是有意少点了哪块，就同步改这里并写清原因。
const JS_COV_FLOORS = {
  'app.js': 80,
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
// assertSameText：两段长文字（稿件正文 / 盘上字节）不等时，失败信息给出**从第几个字符起**不同，
// 光把两份几千字的正文整份打出来既看不清、也会被上层的 clip 截掉，等于没给信息。
function assertSameText(actual, expected, msg) {
  const a = String(actual == null ? '' : actual);
  const b = String(expected == null ? '' : expected);
  if (a === b) return;
  let i = 0;
  while (i < a.length && i < b.length && a.charCodeAt(i) === b.charCodeAt(i)) i++;
  const around = function (s) { return JSON.stringify(s.slice(Math.max(0, i - 50), i + 50)); };
  throw new Error(msg + ' —— 两段文字长度 ' + a.length + ' vs ' + b.length + '，从第 ' + i + ' 个字符起不同：' +
    '实际 …' + around(a) + '… ／ 期望 …' + around(b) + '…');
}

// ---------------- 页内执行 ----------------
// js() 的超时信息带上页内代码开头：整条用例里几十次求值，光看「Runtime.evaluate 超时」根本不知道是哪一段。
function js(body, timeoutMs) {
  return page.evaluateFn(body, timeoutMs).catch(function (e) {
    throw new Error(e.message + ' —— 页内代码：' + clip(String(body).replace(/\s+/g, ' '), 150));
  });
}
function jsWait(body, timeoutMs, label) { return page.waitForFn(body, timeoutMs, label); }
function appUrl() { return 'http://127.0.0.1:' + appPort + '/'; }

// ---------------- 登录：页内 fetch 包装器 + 走真实表单登录 ----------------
// 服务全程开着登录，页内测试直接 fetch('/api/…') 也必须带 Basic 凭据，否则一律 401。
// 做法：把原始 fetch 存起来包一层 —— 同源 + /api/ 开头 + 不是 /api/auth-status +
// 调用方自己没给 Authorization 时才补上；app.js 的 api() 登录后本来就会带，包装器不会覆盖它。
// 开关：window.__jeAuthOff === true 时完全不注入（登录用例要靠它拿「不登录就是 401」的证据）。
// base64 在页内现算（btoa 只吃 Latin-1，先按 UTF-8 转一遍，与 app.js 同一个写法），
// 不在 Node 侧拼好再塞字符串，少一处转义坑。Page.reload 会清掉页内状态，每次导航 / 刷新后都要重装。
// 每次调用都顺手把 __jeAuthB64 按 activePass 重算一遍：用例 16 会在跑测中途换口令，
// 包装器里那份凭据必须跟着换（闭包只在发请求时读 window.__jeAuthB64，所以刷新全局就够）。
async function installFetchAuthWrapper() {
  const body = [
    'window.__jeAuthCreds = ' + JSON.stringify(LOGIN_USER + ':' + activePass) + ';',
    'window.__jeAuthB64 = btoa(unescape(encodeURIComponent(window.__jeAuthCreds)));',
    'if (window.__jeFetchWrapped) return "refreshed";',
    'window.__jeFetchRaw = window.fetch.bind(window);',
    'window.fetch = function (input, init) {',
    '  var raw = window.__jeFetchRaw;',
    '  if (window.__jeAuthOff) return raw(input, init);',
    '  var u = (typeof input === "string" || input instanceof URL) ? String(input) : null;',
    '  if (u === null) return raw(input, init);', // Request 之类一律放行，不碰语义
    '  var abs; try { abs = new URL(u, location.href); } catch (e) { return raw(input, init); }',
    '  if (abs.origin !== location.origin) return raw(input, init);',
    '  if (abs.pathname.indexOf("/api/") !== 0 || abs.pathname === "/api/auth-status") return raw(input, init);',
    '  var o = init ? Object.assign({}, init) : {};',
    '  var h = new Headers(o.headers || {});',
    '  if (h.has("Authorization")) return raw(input, o);',
    '  h.set("Authorization", "Basic " + window.__jeAuthB64);',
    '  o.headers = h;',
    '  return raw(input, o);',
    '};',
    'window.__jeFetchWrapped = true;',
    'return "installed";'
  ].join(' ');
  const v = await js(body);
  assert(v === 'installed' || v === 'refreshed', '页内 fetch 包装器没装上：' + fmt(v));
  return v;
}

// 登录界面 + 数据加载状态一次性掏出来（失败信息才有用）
function pageLoginState() {
  const body = [
    'const mask = document.querySelector("#loginMask");',
    'const sel = document.querySelector("#fileSelect");',
    'return {',
    '  maskExists: !!mask,',
    '  maskHidden: mask ? !!mask.hidden : true,',
    '  hasForm: !!document.querySelector("#loginForm"),',
    '  hasOkBtn: !!document.querySelector(".login-ok"),',
    '  msg: (document.querySelector("#loginMsg") || {}).textContent || "",',
    '  user: (document.querySelector("#loginUser") || {}).value || "",',
    '  passLen: ((document.querySelector("#loginPass") || {}).value || "").length,',
    '  fileOptions: sel ? sel.options.length : -1,',
    '  fileValues: sel ? Array.prototype.map.call(sel.options, function (o) { return o.value; }).join("|") : "",',
    '  status: document.querySelector("#status").textContent.trim(),',
    '  docTitle: document.querySelector("#docTitle").textContent.trim(),',
    '  wrapped: !!window.__jeFetchWrapped,',
    '  authOff: window.__jeAuthOff === true',
    '};'
  ].join(' ');
  return js(body);
}

// 等登录遮罩出现（壳子渲染完 + /api/auth-status 回 required=true 之后才会出现）
async function waitLoginMask(timeoutMs, label) {
  await jsWait(
    'const m = document.querySelector("#loginMask");' +
    'return !!m && !m.hidden && !!document.querySelector("#loginUser") && !!document.querySelector("#loginPass");',
    timeoutMs || 10000,
    label || '登录遮罩出现（#loginMask 不再 hidden，#loginUser / #loginPass 都在）'
  );
}

// 往登录表单写值并派发 submit（app.js 里 submit 被 preventDefault，登录走 fetch 才带得上凭据）
async function submitLoginForm(user, pass) {
  return js(
    'const u = document.querySelector("#loginUser");' +
    'const p = document.querySelector("#loginPass");' +
    'const f = document.querySelector("#loginForm");' +
    'if (!u || !p || !f) throw new Error("登录表单控件不齐全");' +
    'u.value = ' + JSON.stringify(user) + ';' +
    'p.value = ' + JSON.stringify(pass) + ';' +
    'const ev = new Event("submit", { bubbles: true, cancelable: true });' +
    'f.dispatchEvent(ev);' +
    'return { defaultPrevented: ev.defaultPrevented, hasOkBtn: !!document.querySelector(".login-ok") };'
  );
}

// 登录成功后应用才继续初始化（startApp：绑定事件 + 拉稿件列表 + 自动加载第一份）
async function waitLoggedInReady(timeoutMs) {
  const limit = timeoutMs || 15000;
  // 占位 option + 夹具份数（现在 6 份）= DOC_OPTIONS 个 option；
  // 没登录时列表是空的，所以这条同时证明「登录前不加载数据」。
  await jsWait(
    'const m = document.querySelector("#loginMask");' +
    'return !!m && m.hidden && document.querySelectorAll("#fileSelect option").length >= ' + DOC_OPTIONS + ';',
    limit,
    '登录成功后遮罩收起且 #fileSelect 填上稿件列表（占位 + ' + DOC_PATHS.length + ' 份夹具）'
  );
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === 'ch01.md';",
    limit,
    '登录成功后自动加载列表里第一份稿件（ch01.md）'
  );
}

// 就绪阶段（用例循环之前 / 每次刷新之后）：等遮罩 → 装 fetch 包装器 → 真实 UI 登录 → 等主界面活过来。
// 凭据只活在内存里（app.js 不写 localStorage），所以每刷新一次就得重新登录一遍。
async function loginThroughUI(stageLabel) {
  const tag = stageLabel || '登录';
  const t0 = Date.now();
  try {
    await waitLoginMask(10000);
  } catch (e) {
    const probe = await pageLoginState().catch(function (e2) { return '取页内状态失败: ' + e2.message; });
    throw new Error(tag + '：没等到登录遮罩 —— ' + e.message + '；页内状态：' + clip(fmt(probe), 500));
  }
  await installFetchAuthWrapper();
  const submitted = await submitLoginForm(LOGIN_USER, activePass);
  if (submitted.defaultPrevented !== true) {
    throw new Error(tag + '：登录表单 submit 没被 preventDefault（表单会真导航，凭据带不上）');
  }
  try {
    await waitLoggedInReady(15000);
  } catch (e) {
    const probe = await pageLoginState().catch(function (e2) { return '取页内状态失败: ' + e2.message; });
    throw new Error(tag + '：登录没让界面活过来 —— ' + e.message + '；页内状态：' + clip(fmt(probe), 500));
  }
  observations.push(tag + '阶段耗时（遮罩出现 → 登录表单提交 → 列表填充 + 自动加载）：' + (Date.now() - t0) + 'ms');
  return submitted;
}

// 状态栏变更记录：setStatus 写得很频繁（frpc 轮询 / 加载稿件都会顶掉上一句），
// 「已登录」这种一闪而过的文案靠事后读 #status 必然偶发漏掉，所以在页内挂一个 MutationObserver 记账。
async function startStatusRecorder() {
  await js(
    'const el = document.querySelector("#status");' +
    'if (!el) throw new Error("没有 #status");' +
    'if (window.__jeStatusObserver) window.__jeStatusObserver.disconnect();' +
    // 故意不把「当前文案」塞进记录：导出用例每条各清一次记录，若把上一条的「已导出 …」
    // 当成记录的第一项，下一条会在真文案出现之前就被旧文案糊过去（第一跑就是这么红的）。
    'window.__jeStatusLog = [];' +
    'window.__jeStatusObserver = new MutationObserver(function () {' +
    '  const v = el.textContent.trim();' +
    '  const last = window.__jeStatusLog[window.__jeStatusLog.length - 1];' +
    '  if (v !== last) window.__jeStatusLog.push(v);' +
    '});' +
    'window.__jeStatusObserver.observe(el, { childList: true, characterData: true, subtree: true });' +
    'return true;'
  );
}
function statusLog() { return js('return window.__jeStatusLog || [];'); }

// 在状态栏变更记录里等某句话出现过（前缀匹配），超时把整条变更记录进失败信息
async function waitStatusEntry(prefix, timeoutMs, label) {
  const limit = timeoutMs || 6000;
  const deadline = Date.now() + limit;
  let last = null;
  while (Date.now() < deadline) {
    last = await statusLog();
    const hit = (last || []).filter(function (s) { return String(s).indexOf(prefix) === 0; });
    if (hit.length) return hit[hit.length - 1];
    await sleep(100);
  }
  throw new Error('等待状态栏出现「' + prefix + '…」超时（' + limit + 'ms）：' + (label || '') +
    ' —— 实际变更记录 ' + clip(fmt(last), 400));
}

// 轮询临时下载目录：等「按 basename 认出的那一份新文件」出现且大小稳定（Blob 下载不是网络请求，只能这么验）。
// 中文 / 带空格 / 带分号的文件名要靠 path.parse().name 来认，别再用整名前缀匹配 ——
// `第一章 稿件.annotations.json` 与 `第一章 稿件.reviewed.md` 共享同一段主干，前缀匹配会互相认错。
// sinceNames：点开之前就存在的文件名，用来避开「同名文件已落过盘」的情况（Chrome 会另存成 `xxx (1).json`）。
// 返回 { name, size, abs } 或 null（拿不到证据时由调用方决定记观察还是判失败）。
// 落盘等待给到 20 秒：Chrome 在负载下写文件会明显慢于点击（本机观察到 8 秒不够、用例 13 偶发红一次）。
// 这里放宽只是等得更久，判定本身（文件名 / 内容 / 没有导航）一点没放松。
async function waitDownloadFile(realName, timeoutMs, sinceNames) {
  const want = path.parse(String(realName)).name;
  const skip = sinceNames || [];
  const limit = timeoutMs || 15000;
  const deadline = Date.now() + limit;
  while (Date.now() < deadline) {
    let entries = [];
    try { entries = fs.readdirSync(downloadDir); } catch (e) { /* 目录还没被浏览器碰过 */ }
    const hit = entries.filter(function (f) {
      if (skip.indexOf(f) >= 0) return false;
      // Chrome 写一半时文件叫 `名字.crdownload`，写完才改名。它不该被当成结果：
      // 名字虽然按 basename 能认出来，但那是个中间态（本机慢时用例 13 就被它坑过一次）。
      if (/\.crdownload$/i.test(f)) return false;
      return path.parse(f).name.indexOf(want) === 0;
    })[0];
    if (hit) {
      const abs = path.join(downloadDir, hit);
      let size = -1;
      for (let i = 0; i < 5; i++) {
        const s2 = fs.existsSync(abs) ? fs.statSync(abs).size : -1;
        if (s2 > 0 && s2 === size) break; // 大小两次一样才算写完了
        size = s2;
        await sleep(120);
      }
      if (size > 0) return { name: hit, size: size, abs: abs };
    }
    await sleep(120);
  }
  return null;
}
function takeDownloadEvents(sinceIndex) {
  return downloadEvents.slice(sinceIndex);
}

// Browser.downloadWillBegin 是从 browser 端点异步推过来的，可能比页内那句 setStatus 晚到几十到几百毫秒
// （用例 13 就出现过「状态栏已经写出下载名、事件还没来」的偶发红）。先等它推过来再判条数与文件名，
// 判定本身（恰好一次、名字、blob: URL、落盘内容）一点没放松。
async function waitDownloadBegin(sinceIndex, timeoutMs, label) {
  const limit = timeoutMs || 10000;
  const deadline = Date.now() + limit;
  let begun = [];
  while (Date.now() < deadline) {
    begun = takeDownloadEvents(sinceIndex).filter(function (e) { return e.kind === 'begin'; });
    if (begun.length) return begun;
    await sleep(80);
  }
  throw new Error('等 Browser.downloadWillBegin 超时（' + limit + 'ms）：' + (label || '') +
    ' —— 这一段里的下载事件 ' + clip(fmt(takeDownloadEvents(sinceIndex)), 300));
}

// ---------------- 页内请求头的观察（Network 域，只读不拦） ----------------
// 服务端现在只对「导航请求」发 WWW-Authenticate（auth.go wantsLoginChallenge），
// 页内 fetch 的 401 能正常回到 JS，所以以前那套「Request 阶段截获 + Node 重放 + fulfillRequest」
// 的脚手架已经拆掉。要断「包装器到底注入没注入凭据」，改用 Network 域被动观察：
// requestWillBeSent 给出实际发出去请求头，responseReceived 把状态码回填到同一条记录上。
function onRequestHeaderCapture() {
  page.on('Network.requestWillBeSent', function (p) {
    if (!netOn) return;
    const req = p.request || {};
    netReq.push({
      id: p.requestId,
      url: req.url || '',
      method: req.method || 'GET',
      auth: String((req.headers && (req.headers.Authorization || req.headers.authorization)) || ''),
      status: 0
    });
  });
  page.on('Network.responseReceived', function (p) {
    if (!netOn) return;
    const rec = netReq.filter(function (x) { return x.id === p.requestId; })[0];
    if (rec) rec.status = (p.response && p.response.status) || 0;
  });
}
async function startRequestHeaderProbe() {
  netReq.length = 0;
  netOn = true;
  await page.send('Network.enable');
}
async function stopRequestHeaderProbe() {
  netOn = false;
  await page.send('Network.disable').catch(function () { /* noop */ });
}
// 按 URL 精确取观察到的请求（含查询串时传完整 URL）
function netRequests(url) {
  return netReq.filter(function (x) { return x.url === url; });
}
// 按 URL 片段取：轮询类接口的查询串每轮都不同（/api/logs?since=…），精确匹配没法用
function netRequestsLike(sub) {
  return netReq.filter(function (x) { return String(x.url).indexOf(sub) >= 0; });
}
// 等观察到的请求都带上状态码再判：Network.responseReceived 回填 status 会比页内那句 setStatus 慢上
// 几十毫秒，「这一轮发了几条、各回什么」这种断言要是抢在那之前读，就会看到 status:0（用例 21 红过一次）。
async function waitNetSettled(sub, minCount, timeoutMs) {
  const limit = timeoutMs || 8000;
  const deadline = Date.now() + limit;
  let list = [];
  while (Date.now() < deadline) {
    list = netRequestsLike(sub);
    if (list.length >= (minCount || 1) && list.every(function (r) { return r.status !== 0; })) return list;
    await sleep(100);
  }
  throw new Error('等 Network 观察里「' + sub + '」的状态码回填超时（' + limit + 'ms，至少 ' + (minCount || 1) +
    ' 条）：' + clip(fmt(list), 300));
}

// 页内 fetch 读标注（同源，走真实接口；凭据由 installFetchAuthWrapper 装的包装器补上）
// 顺手把非 200 的响应体带回来：标注接口偶尔回 500（errAnnUnreadable + 具体原因），
// 只断状态码的话下一次红还是查不到为什么。
async function fetchAnnotations(relPath) {
  return js(
    "const r = await fetch('/api/annotations?path=' + encodeURIComponent(" + JSON.stringify(relPath) + "));" +
    "const t = await r.text();" +
    "let d = {}; try { d = JSON.parse(t); } catch (e) { /* 非 JSON 的响应走 body 那份 */ }" +
    "return { status: r.status, savedAt: d.savedAt, annotations: d.annotations," +
    " body: r.status === 200 ? '' : t.slice(0, 300) };"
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
// 登录自检（Node 侧，不经浏览器）：登录真的开着、豁免面就是那两处、当前口令真的能用。
// 启动时和「凭据轮换」重启后各跑一遍（带 tag / oldPass），将来 env 传丢或拼错会立刻说清楚，
// 而不是卡在「等登录遮罩超时」。顺带钉两条本轮修掉的行为：
//   · 401 只给「导航形状」的请求发 WWW-Authenticate（Accept: */* 的 API 请求不发）；
//   · CORS 预检不被登录挡，且 Access-Control-Allow-Headers 里含 Authorization。
async function loginSelfCheck(tag, pass, oldPass) {
  const base = 'http://127.0.0.1:' + appPort;
  const st = await cdp.httpJson(base + '/api/auth-status');
  assertEq(st.status, 200, tag + '：免登录的 /api/auth-status 应 200，实际 ' + st.status);
  assertEq(st.data && st.data.required, true, tag + '：/api/auth-status 没报 required=true（登录没启用？环境变量没传进去？）');
  const anon = await cdp.httpRequest(base + '/api/files', { headers: { Accept: '*/*' } });
  assertEq(anon.status, 401, tag + '：不带凭据的 /api/files 应 401');
  assertEq(String(anon.headers['www-authenticate'] || ''), '', tag + '：API 形状（Accept: */*）的 401 不该带 WWW-Authenticate，否则页内 fetch 会被 Chrome 的认证弹窗挂住');
  assertEq(String(anon.text).trim(), '{"error":"login required"}', tag + '：401 响应体不对');
  const nav = await cdp.httpRequest(base + '/api/files', { headers: { 'Sec-Fetch-Mode': 'navigate', Accept: 'text/html,application/xhtml+xml' } });
  assertEq(nav.status, 401, tag + '：导航形状的 /api/files 也该 401');
  assertEq(String(nav.headers['www-authenticate'] || ''), 'Basic realm="just-edit", charset="UTF-8"', tag + '：导航形状的 401 必须带 Basic 挑战（地址栏直接打开时浏览器要能弹框）');
  const bad = await cdp.httpRequest(base + '/api/files', {
    headers: { Authorization: 'Basic ' + Buffer.from(LOGIN_USER + ':错的口令', 'utf8').toString('base64') }
  });
  assertEq(bad.status, 401, tag + '：错凭据的 /api/files 应 401');
  const good = await cdp.httpRequest(base + '/api/files', {
    headers: { Authorization: 'Basic ' + Buffer.from(LOGIN_USER + ':' + pass, 'utf8').toString('base64') }
  });
  assertEq(good.status, 200, tag + '：当前口令（含中文与空格）的 /api/files 应 200');
  if (oldPass) {
    const stale = await cdp.httpRequest(base + '/api/files', {
      headers: { Authorization: 'Basic ' + Buffer.from(LOGIN_USER + ':' + oldPass, 'utf8').toString('base64') }
    });
    assertEq(stale.status, 401, tag + '：轮换之后旧口令应已失效');
  }
  const pre = await cdp.httpRequest(base + '/api/files', {
    method: 'OPTIONS',
    headers: { Origin: 'http://example.com', 'Access-Control-Request-Method': 'GET', 'Access-Control-Request-Headers': 'content-type, authorization' }
  });
  assertEq(pre.status, 204, tag + '：CORS 预检不该被登录挡（withCORS 在 withAuth 外面一层）');
  assert(/authorization/i.test(String(pre.headers['access-control-allow-headers'] || '')),
    tag + '：Access-Control-Allow-Headers 里要允许 Authorization，实际 ' + fmt(pre.headers['access-control-allow-headers']));
  observations.push(tag + '：auth-status required=true；API 形状 401 无挑战头 / 导航形状 401 带 Basic 挑战；' +
    '错凭据 401、当前口令 200' + (oldPass ? '、旧口令已失效' : '') +
    '；CORS 预检 204 + Allow-Headers=' + fmt(pre.headers['access-control-allow-headers']));
}

// startServer(fixedPort, check)：fixedPort 给「凭据轮换」用（同一个端口重起），
// check = { tag, oldPass } 决定登录自检怎么说、要不要顺手断旧口令已失效。
async function startServer(fixedPort, check) {
  appPort = fixedPort || await cdp.getFreePort();
  const healthUrl = 'http://127.0.0.1:' + appPort + '/healthz';
  // 轮换重起时端口可能还没被上一个进程放手：整段「spawn + 等健康」最多试三轮，
  // 一次 EADDRINUSE 就判死会把好好的用例搞红。
  let lastErr = null;
  for (let attempt = 1; attempt <= 3; attempt++) {
    serverProc = cp.spawn(exePath, ['-root', docsDir, '-addr', '127.0.0.1:' + appPort], {
      cwd: tmpRoot,
      stdio: 'ignore',
      windowsHide: true,
      // Linux/macOS：让子进程自成进程组，收尾时 `kill -pid` 才能连它自己拉起的孩子一起收；
      // 不加这个，cdp.killTree 里的 process.kill(-pid) 会 ESRCH（Linux CI 上就是这么漏杀的）。
      detached: process.platform !== 'win32',
      // 开启登录：必须传 process.env 的整份拷贝再补这两个，只传这两个会把 PATH / SystemRoot 之类丢掉，
      // 服务直接起不来（/healthz 轮询就会超时，报错还看不出是登录的锅）。口令用 activePass（轮换用例会换它）。
      env: Object.assign({}, process.env, {
        JUST_EDIT_LOGIN_USER: LOGIN_USER,
        JUST_EDIT_LOGIN_PASS: activePass
      })
    });
    // 子进程句柄不该成为「Node 不肯退出」的理由：结果打印完就必须能退出。
    if (typeof serverProc.unref === 'function') serverProc.unref();
    const proc = serverProc;
    proc.on('exit', function (code, signal) {
      if (serverStopping) return; // 用例 16 主动重启，不是「提前退出」
      observations.push('just-edit 进程提前退出：code=' + code + ' signal=' + signal);
    });
    try {
      await cdp.waitForHttp(healthUrl, fixedPort ? 8000 : 20000, 'just-edit /healthz');
      lastErr = null;
      break;
    } catch (e) {
      lastErr = e;
      try { cdp.killTree(proc.pid, 'just-edit'); } catch (e2) { /* 已经退了 */ }
      observations.push('just-edit 第 ' + attempt + ' 次启动没就绪（端口 ' + appPort + '）：' + e.message);
      await sleep(600);
    }
  }
  if (lastErr) throw new Error('just-edit 起不来（端口 ' + appPort + '，试了 3 次）：' + lastErr.message);
  await loginSelfCheck((check && check.tag) || '启动自检', activePass, check && check.oldPass);
}

// 把服务按同一个端口重启，只换 JUST_EDIT_LOGIN_PASS：页面保持打开、界面上还揣着旧凭据，
// 于是 app.js 自己的 api() 会收到 401 —— 这就是「登录失效退回遮罩」这条路径的真实触发方式。
async function restartServerWithPassword(newPass) {
  assert(serverProc && serverProc.pid, '没有可重启的 just-edit 进程');
  const oldPid = serverProc.pid;
  const oldPass = activePass;
  serverStopping = true;
  cdp.killTree(oldPid, 'just-edit');
  // 等旧进程真的把端口放手（连不上 /healthz 就是放手了）
  const t0 = Date.now();
  let released = false;
  const deadline = Date.now() + 8000;
  while (Date.now() < deadline) {
    try {
      await cdp.httpRequest('http://127.0.0.1:' + appPort + '/healthz', { timeoutMs: 1500 });
    } catch (e) {
      released = true;
      break;
    }
    await sleep(150);
  }
  activePass = newPass;
  await startServer(appPort, { tag: '轮换后自检', oldPass: oldPass });
  serverStopping = false;
  observations.push('服务按原端口 ' + appPort + ' 重启（PID ' + oldPid + ' → ' + serverProc.pid + '，' +
    (Date.now() - t0) + 'ms，端口放手' + (released ? '成功' : '没等到但重起成功') + '），JUST_EDIT_LOGIN_PASS 已换成第二个口令');
  return { oldPid: oldPid, newPid: serverProc.pid, oldPass: oldPass, newPass: newPass };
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
      // eventsEnabled 就是为下面这两个事件服务的。导出走的是 Blob 下载（app.js 造 <a download> 点一下），
      // 它不是网络请求，Fetch.enable 拦不到；「下载真发生了」的证据只有这两条：
      // ① 这里的事件（suggestedFilename 就是文件名），② 下载目录里真的出现该文件。
      browser.on('Browser.downloadWillBegin', function (p) {
        downloadEvents.push({ kind: 'begin', name: p.suggestedFilename || '', url: p.url || '', guid: p.guid || '' });
      });
      browser.on('Browser.downloadProgress', function (p) {
        downloadEvents.push({ kind: p.state || 'progress', name: p.suggestedFilename || '', url: p.url || '', guid: p.guid || '' });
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
  // 页内请求头观察（Network 域，只读不拦；登录用例要用它断凭据注入）
  onRequestHeaderCapture();
}

async function navigateToApp() {
  const t0 = Date.now();
  const loadP = page.waitForEvent('Page.loadEventFired', 20000, 'Page.loadEventFired');
  await page.send('Page.navigate', { url: appUrl() });
  await loadP;
  // 首屏就绪闸口：服务开着登录，所以 load 之后只有壳子 + 遮罩，
  // 稿件列表 / 事件绑定一概没做。就绪 = 遮罩出现 → 页内装 fetch 凭据包装器 → 真实表单登录 →
  // 列表填上且自动加载第一份稿件。这一段属于「就绪」阶段，排在用例循环之前。
  await loginThroughUI('首屏');
  const focus = await js("return document.hasFocus() + '/' + document.visibilityState;");
  observations.push('首屏就绪耗时（load → 登录 → 列表填充 + 自动加载）：' + (Date.now() - t0) + 'ms；页聚焦 hasFocus/visibility=' + focus);
}

// 只刷新、不管登录：给「登录对话框」用例用（它要自己断言刷新后回到遮罩态）。
async function reloadBare() {
  const loadP = page.waitForEvent('Page.loadEventFired', 20000, 'reload 后的 Page.loadEventFired');
  await page.send('Page.reload', { ignoreCache: true });
  await loadP;
}

// 刷新后必须重新登录（凭据只在内存里，app.js 故意不写 localStorage / sessionStorage），
// 顺带重装页内 fetch 包装器 —— 刷新把它一起清掉了。
async function reloadApp() {
  await reloadBare();
  await loginThroughUI('reload');
}

async function cleanup() {
  const notes = [];
  try { await stopRequestHeaderProbe(); } catch (e) { notes.push('关掉 Network 请求头观察失败: ' + e.message); }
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
  // 名单与顺序都得对上：占位 + 服务端按路径字节序返回的 6 份夹具（DOC_PATHS 来自 fixtures.sortedPaths）
  const expected = [''].concat(DOC_PATHS);
  assertEq(doc.fileOptions.join('|'), expected.join('|'), '#fileSelect 的选项不是 /api/files 那份排序后的夹具名单');
  assert(doc.fileOptions.indexOf('we;ird.md') >= 0, '名单里没有文件名带分号的夹具');
  assert(doc.fileOptions.indexOf('第一章 稿件.md') >= 0, '名单里没有文件名带中文和空格的夹具');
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
  assertEq(gone.status, 200, 'GET /api/annotations 状态码不对（服务端响应体：' + clip(gone.body, 300) + '）');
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

testCase(13, '导出：接口 200 + 下载头正确；点真实按钮走 Blob 下载（状态栏「已导出 …」+ 落进下载目录 + 不导航）', async function () {
  await loadDocViaUI('ch01.md');
  const checks = [
    { btn: '#btnExportJson', api: '/api/export/json?path=ch01.md', disposition: 'ch01.annotations.json', contentType: 'application/json', same: 'exact' },
    { btn: '#btnExportMd', api: '/api/export/md?path=ch01.md', disposition: 'ch01.reviewed.md', contentType: 'text/markdown', same: 'time-normalized' }
  ];
  // 导出 MD 的头注释里嵌了秒级时间戳（`| time: <RFC3339> -->`），两次请求之间跨一秒字节就不等，
  // 所以 MD 比对先把 time 归一化；JSON 没有水印，按字节全等比。
  const normExport = function (s) { return String(s).replace(/time: [^|\n]+/, 'time: <水印>'); };
  // 1) 接口本身：带凭据（页内 fetch 走包装器）→ 200 + Content-Type + Content-Disposition + 响应体
  const apiBody = {};
  for (const c of checks) {
    const got = await js(
      "const r = await fetch(" + JSON.stringify(c.api) + ");" +
      "const t = await r.text();" +
      "return { status: r.status, cd: r.headers.get('content-disposition'), ct: r.headers.get('content-type')," +
      " len: t.length, head: t.slice(0, 60), body: t };"
    );
    assertEq(got.status, 200, c.api + ' 状态码不对（登录后导出也该带上凭据）');
    assert(got.cd && got.cd.indexOf(c.disposition) >= 0, c.api + ' 的 Content-Disposition 不对：' + fmt(got.cd));
    assert(got.ct && got.ct.indexOf(c.contentType) === 0, c.api + ' 的 Content-Type 不对：' + fmt(got.ct));
    assert(got.len > 20, c.api + ' 响应体太短：' + got.len);
    assert(got.head.length > 0, c.api + ' 响应体为空');
    apiBody[c.disposition] = got.body;
  }
  const jsonBody = await js(
    "const r = await fetch('/api/export/json?path=ch01.md');" +
    "const d = await r.json();" +
    "return { file: d.file, count: (d.annotations || []).length };"
  );
  assertEq(jsonBody.file, 'ch01.md', '导出 JSON 里的 file 字段不对');
  assertEq(jsonBody.count, 0, '导出 JSON 里标注数应为 0（用例 8 已删光）');

  // 2) 真实按钮。前端已经不再 window.location.href 导航，而是 api()（带凭据）→ res.blob() →
  //    造 <a download> 点一下 → 状态栏「已导出 <文件名>」（文件名取自 Content-Disposition）。
  //    所以老写法「Fetch.enable 拦导航断 URL」失效：Blob 下载不是网络请求，拦不到下载本身。
  //    现在断三件事：状态栏文案、下载产物落到临时下载目录且内容与接口响应一致、没发生任何导航。
  const navEvents = [];
  const offs = [
    page.on('Page.frameStartedLoading', function (p) { navEvents.push('frameStartedLoading#' + (p.frameId || '')); }),
    page.on('Page.frameNavigated', function (p) { navEvents.push('frameNavigated:' + ((p.frame && p.frame.url) || '')); }),
    page.on('Page.navigatedWithinDocument', function (p) { navEvents.push('navigatedWithinDocument:' + p.url); }),
    page.on('Page.loadEventFired', function () { navEvents.push('loadEventFired'); })
  ];
  const hrefBefore = await js('return document.location.href;');
  const dlProof = [];
  try {
    for (const c of checks) {
      const evFrom = downloadEvents.length;
      await startStatusRecorder(); // 每条各清一次记录，免得上一条的「已导出 …」冒充这一条
      await js('document.querySelector(' + JSON.stringify(c.btn) + ').click(); return true;');
      const st = await waitStatusEntry('已导出 ', 8000, c.btn + ' 点完之后');
      assertEq(st, '已导出 ' + c.disposition, c.btn + ' 之后状态栏的导出文案不对');
      const begun = takeDownloadEvents(evFrom).filter(function (e) { return e.kind === 'begin'; });
      const file = await waitDownloadFile(c.disposition, 20000);
      if (begun.length) {
        assertEq(begun[0].name, c.disposition, c.btn + ' 的 Browser.downloadWillBegin 文件名不对：' + clip(fmt(begun.map(function (e) { return e.name; })), 200));
        assert(/^blob:/.test(begun[0].url), c.btn + ' 的下载 URL 不是 blob:（说明还在走导航下载？）：' + begun[0].url);
      }
      if (file) {
        assertEq(file.name, c.disposition, c.btn + ' 落到下载目录里的文件名不对：' + file.name);
        assert(file.size > 20, c.btn + ' 落盘文件太小：' + file.size + ' 字节');
        const text = fs.readFileSync(file.abs, 'utf8');
        if (c.same === 'exact') {
          assertEq(text, apiBody[c.disposition], c.btn + ' 落盘内容与接口响应体不一致');
        } else {
          assert(/time: \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}/.test(text), c.btn + ' 落盘的 MD 头注释里没有 time 水印：' + clip(text, 120));
          assertEq(normExport(text), normExport(apiBody[c.disposition]), c.btn + ' 落盘内容与接口响应体不一致（已归一化 time 水印）');
        }
        dlProof.push(c.btn + ' → ' + file.name + '（' + file.size + ' 字节' + (begun.length ? '，有 downloadWillBegin 事件' : '，仅靠下载目录轮询确认') + '）');
      } else if (begun.length) {
        dlProof.push(c.btn + ' → 只有 downloadWillBegin 事件（文件名 ' + begun[0].name + '），下载目录里没等到文件');
      } else {
        dlProof.push(c.btn + ' → 没有任何下载证据');
      }
    }
    // 3) 文件名本身带分号 / 带中文和空格的两份夹具：下载名必须是「真名」。
    //    服务端现在同时发 filename="<ASCII 兜底>"（敏感字符换成下划线）与 filename*=UTF-8''<百分号编码真名>，
    //    前端要优先取后者：既不能退回 we_ird… / ______…，也不能在分号处被截一刀，更不能变乱码。
    const nameChecks = [
      { doc: 'we;ird.md', kind: 'json', btn: '#btnExportJson', real: 'we;ird.annotations.json',
        ascii: 'we_ird.annotations.json', pct: 'we%3Bird.annotations.json' },
      { doc: '第一章 稿件.md', kind: 'md', btn: '#btnExportMd', real: '第一章 稿件.reviewed.md',
        ascii: '______.reviewed.md', pct: '%E7%AC%AC%E4%B8%80%E7%AB%A0%20%E7%A8%BF%E4%BB%B6.reviewed.md' }
    ];
    for (const c of nameChecks) {
      await loadDocViaUI(c.doc);
      const got = await js(
        "const r = await fetch('/api/export/" + c.kind + "?path=' + encodeURIComponent(" + JSON.stringify(c.doc) + "));" +
        "const t = await r.text();" +
        "return { status: r.status, cd: r.headers.get('content-disposition'), len: t.length };"
      );
      assertEq(got.status, 200, '/api/export/' + c.kind + '?path=' + c.doc + ' 状态码不对');
      assert(got.len > 20, '/api/export/' + c.kind + '?path=' + c.doc + ' 响应体太短：' + got.len);
      // 页内 fetch 读到的响应头里两条都得在（这就是 RFC 5987 的回归锁）
      assert(got.cd && got.cd.indexOf('filename="' + c.ascii + '"') >= 0, c.doc + ' 的 ASCII 兜底名不对：' + fmt(got.cd));
      assert(got.cd && got.cd.indexOf("filename*=UTF-8''" + c.pct) >= 0, c.doc + ' 少了 filename*=UTF-8 那份真名：' + fmt(got.cd));
      const evFrom = downloadEvents.length;
      await startStatusRecorder();
      await js('document.querySelector(' + JSON.stringify(c.btn) + ').click(); return true;');
      const st2 = await waitStatusEntry('已导出 ', 8000, c.btn + '（' + c.doc + '）点完之后');
      assertEq(st2, '已导出 ' + c.real, c.btn + ' 导出 ' + c.doc + ' 之后状态栏里的下载名不对');
      const begun = await waitDownloadBegin(evFrom, 12000, c.btn + ' 导出 ' + c.doc);
      assert(begun.length === 1, c.btn + ' 导出 ' + c.doc + ' 应当只产生一次下载，实际 ' + begun.length);
      assertEq(begun[0].name, c.real, c.doc + ' 在浏览器里最终的下载名（downloadWillBegin.suggestedFilename）不对');
      assert(/^blob:/.test(begun[0].url), c.doc + ' 的下载 URL 不是 blob:：' + begun[0].url);
      const file2 = await waitDownloadFile(c.real, 20000);
      assert(file2, c.doc + ' 的导出没落到下载目录（浏览器提议名 ' + fmt(begun[0].name) + '，目录里 ' +
        clip(fmt(fs.readdirSync(downloadDir)), 240) + '）');
      assertEq(file2.name, c.real, c.doc + ' 落盘后的文件名不对（被改写成了 ' + fmt(file2.name) + '）');
      assert(file2.size > 20, c.doc + ' 落盘文件太小：' + file2.size);
      const diskText = fs.readFileSync(file2.abs, 'utf8');
      // 导出正文里带 `| file: <稿件路径> |` 头注释，用它确认这份稿件真的被导出了
      assert(diskText.indexOf(c.doc) >= 0, c.doc + ' 的落盘内容里没有这份稿件的路径：' + clip(diskText, 120));
      dlProof.push(c.btn + '(' + c.doc + ') → ' + file2.name + '（' + file2.size + ' 字节，downloadWillBegin 同名）');
    }
    // 4) 改写导出响应头，验前端取下载名的两条退路（都换没导出过的稿件，免得状态栏与文件名撞车）：
    //    · drop  —— 整个剥掉 Content-Disposition：前端只能按后端命名自己拼（app.js exportAs 的兜底分支）；
    //               状态栏还写出 concurrent.annotations.json，就说明那个名字只可能是自己拼出来的。
    //    · ascii —— 只留 filename="…"（ASCII 兜底名、没有 filename*）：前端必须取引号里那份，
    //               这是「老浏览器不认 RFC 5987」的那条路（也是当年在分号处截断的老 bug 所在的位置）。
    //    注：这版 Chrome 的 Fetch.requestPaused 用 responseStatusCode（旧版叫 responseCode）、
    //    responseHeaders 是 [{name,value}] 数组（旧版是对象），Response 阶段还不带 responseBody，
    //    所以要先 Fetch.getResponseBody 取一次，再用改写后的头 fulfillRequest 回放回去。
    const headerEntries = function (h) {
      if (Array.isArray(h)) return h.map(function (x) { return { name: String(x.name), value: String(x.value) }; });
      return Object.keys(h || {}).map(function (k) { return { name: k, value: String(h[k]) }; });
    };
    async function exportWithHeaderRewrite(mode, doc, btn, expectName) {
      await loadDocViaUI(doc);
      await page.send('Fetch.enable', {
        patterns: [{ urlPattern: 'http://127.0.0.1:' + appPort + '/api/export/*', requestStage: 'Response' }]
      });
      let rewritten = 0;
      const offFetch = page.on('Fetch.requestPaused', function (p) {
        const code = p.responseStatusCode || p.responseCode || 200;
        const all = headerEntries(p.responseHeaders);
        let keep;
        if (mode === 'drop') {
          keep = all.filter(function (x) { return x.name.toLowerCase() !== 'content-disposition'; });
        } else {
          keep = all.map(function (x) {
            return x.name.toLowerCase() === 'content-disposition'
              ? { name: x.name, value: 'attachment; filename="' + expectName + '"' }
              : x;
          });
        }
        if (mode === 'drop') {
          if (keep.length !== all.length) rewritten++;
        } else {
          rewritten++;
        }
        page.send('Fetch.getResponseBody', { requestId: p.requestId }, 8000)
          .then(function (b) {
            return page.send('Fetch.fulfillRequest', {
              requestId: p.requestId,
              responseCode: code,
              responseHeaders: keep,
              body: b.base64Encoded ? b.body : Buffer.from(String(b.body || ''), 'utf8').toString('base64')
            });
          })
          .catch(function (e) {
            observations.push('改写导出响应头后回放失败（改用 continueResponse）：' + e.message);
            return page.send('Fetch.continueResponse', { requestId: p.requestId, responseCode: code, responseHeaders: keep })
              .catch(function (e2) { observations.push('continueResponse 也失败：' + e2.message); });
          });
      });
      try {
        const evFrom = downloadEvents.length;
        const beforeFiles = fs.readdirSync(downloadDir);
        await startStatusRecorder();
        await js('document.querySelector(' + JSON.stringify(btn) + ').click(); return true;');
        const t0 = Date.now();
        while (!rewritten && Date.now() - t0 < 4000) await sleep(100);
        assertEq(rewritten, 1, '导出响应（mode=' + mode + '）没有被截到并改写响应头：rewritten=' + rewritten);
        const stx = await waitStatusEntry('已导出 ', 8000, '改写响应头（' + mode + '）之后的下载名');
        assertEq(stx, '已导出 ' + expectName, 'mode=' + mode + ' 时前端取到的下载名不对');
        const evx = await waitDownloadBegin(evFrom, 12000, 'mode=' + mode + ' 的导出');
        assertEq(evx.length, 1, 'mode=' + mode + ' 的导出应当只产生一次下载，实际 ' + evx.length);
        assertEq(evx[0].name, expectName, 'mode=' + mode + ' 时浏览器里的下载名不对');
        const fx = await waitDownloadFile(expectName, 20000, beforeFiles);
        assert(fx, 'mode=' + mode + ' 的导出没落到下载目录（浏览器提议名 ' + fmt(evx[0].name) + '）');
        dlProof.push('改写(' + mode + ') → ' + fx.name);
        return fx;
      } finally {
        offFetch();
        await page.send('Fetch.disable').catch(function () { /* noop */ });
      }
    }
    const dropped = await exportWithHeaderRewrite('drop', 'concurrent.md', '#btnExportJson', 'concurrent.annotations.json');
    // 落盘内容确实是那份导出（不是空文件）：JSON 能解析、file 字段对得上
    const diskJson = JSON.parse(fs.readFileSync(dropped.abs, 'utf8'));
    assertEq(diskJson.file, 'concurrent.md', 'drop 兜底导出落盘的 JSON 里 file 字段不对');
    assertEq((diskJson.annotations || []).length, 1, 'drop 兜底导出落盘的 JSON 里标注数不对（用例 12 留了 1 条外部标注）');
    const asciiOnly = await exportWithHeaderRewrite('ascii', 'unsafe.md', '#btnExportJson', 'unsafe.annotations.json');
    assertEq(asciiOnly.name, 'unsafe.annotations.json', 'ascii 兜底名落盘的文件名不对');
    const asciiJson = JSON.parse(fs.readFileSync(asciiOnly.abs, 'utf8'));
    assertEq(asciiJson.file, 'unsafe.md', 'ascii 兜底导出落盘的 JSON 里 file 字段不对');
    // 没有网络导航发生：地址没变、也没冒出一堆导航事件
    const hrefAfter = await js('return document.location.href;');
    assertEq(hrefAfter, hrefBefore, '点导出按钮后发生了页面导航（现在的导出不该导航）');
    assertEq(navEvents.length, 0, '导出期间出现了导航事件：' + clip(fmt(navEvents), 300));
    const after = await pageLoginState();
    assertEq(after.maskHidden, true, '导出后不该被踢回登录遮罩（导出请求必须带着凭据）');
    assertEq(after.passLen, 0, '登录之后口令不该留在输入框里');
    assertEq(after.authOff, false, '页内 fetch 注入不该处于关闭状态');
  } finally {
    for (const off of offs) { try { off(); } catch (e) { /* noop */ } }
  }
  const noFile = dlProof.filter(function (s) { return s.indexOf('没有任何下载证据') >= 0; });
  assert(noFile.length === 0, '这两个导出按钮没有产生任何下载证据（既没有 downloadWillBegin 事件，下载目录里也没出现文件）：' + clip(fmt(dlProof), 400));
  const dirOnly = dlProof.filter(function (s) { return s.indexOf('仅靠下载目录轮询确认') >= 0; });
  if (dirOnly.length) observations.push('导出下载事件（Browser.downloadWillBegin）没送达，改用下载目录轮询确认：' + clip(fmt(dirOnly), 300));
  observations.push('导出下载证据：' + clip(fmt(dlProof), 400));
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

testCase(15, '登录对话框：刷新回遮罩、未登录页内 fetch 拿到无挑战头的 401、空/错口令有提示、带空格的用户名也能登录', async function () {
  // 1) 刷新 = 回到未登录态：遮罩重新出现，而且界面是「死的」——不绑定事件、不加载稿件数据
  await reloadBare();
  await waitLoginMask(10000, 'Page.reload 之后登录遮罩重新出现（#loginMask 不再 hidden）');
  const fresh = await pageLoginState();
  assertEq(fresh.maskHidden, false, '刷新后 #loginMask 应当显示出来');
  assertEq(fresh.hasForm, true, '缺 form#loginForm');
  assertEq(fresh.hasOkBtn, true, '缺 .login-ok 提交按钮');
  assertEq(fresh.wrapped, false, '刷新后页内 fetch 包装器应当已被清掉（页内状态全没了）');
  assertEq(fresh.fileOptions, 0, '没登录就不该加载稿件列表：#fileSelect 里有 ' + fresh.fileOptions + ' 个 option（' + fresh.fileValues + '）');
  assertEq(fresh.docTitle, '未选择稿件', '没登录时 #docTitle 不该被填上稿件：' + fmt(fresh.docTitle));
  assertEq(fresh.status, '请先登录', '未登录时状态栏该写「请先登录」：' + fresh.status);

  // 2) /api/auth-status：免登录、只回答要不要登录，不下发凭据；非 GET → 405
  const st = await js(
    "const g = await fetch('/api/auth-status');" +
    "const gd = await g.json();" +
    "const p = await fetch('/api/auth-status', { method: 'POST' });" +
    "const pd = await p.json();" +
    "const txt = JSON.stringify(gd);" +
    "return { gs: g.status, grequired: gd.required, gbody: txt, keys: Object.keys(gd).join(',')," +
    " ps: p.status, perr: pd.error };"
  );
  assertEq(st.gs, 200, 'GET /api/auth-status 状态码不对（这个接口要免登录）');
  assertEq(st.grequired, true, 'GET /api/auth-status 该报 required=true：' + st.gbody);
  assertEq(st.keys, 'required', 'GET /api/auth-status 除了 required 不该返回别的（凭据不能下发）：' + st.gbody);
  assertEq(st.ps, 405, 'POST /api/auth-status 状态码不对');
  assertEq(st.perr, 'GET only', 'POST /api/auth-status 的文案不对');

  // 3) 数据面：不带凭据（关掉包装器注入）就是 401，包装器补上凭据就是 200。
  //    服务端只对「导航形状」的请求发 WWW-Authenticate，所以页内 fetch 现在能正常拿到 401 ——
  //    这条断言本身就是那个修复的回归锁：响应里必须没有 WWW-Authenticate。
  //    凭据到底注入没注入，用 Network 域被动观察实际发出去的请求头来断（不拦、不改请求）。
  await installFetchAuthWrapper();
  await startRequestHeaderProbe();
  const anon = await js(
    "window.__jeAuthOff = true;" +
    "let out = null;" +
    "try {" +
    "  const r = await fetch('/api/files');" +
    "  out = { settled: true, status: r.status, wa: r.headers.get('www-authenticate'), ct: r.headers.get('content-type'), body: (await r.text()).trim() };" +
    "} catch (e) { out = { settled: false, err: String(e && (e.name || e.message)) }; }" +
    "finally { window.__jeAuthOff = false; }" +
    "return out;"
  );
  const withCreds = await js("const r = await fetch('/api/files'); const d = await r.json();" +
    "return { status: r.status, n: (d.files || []).length, off: window.__jeAuthOff === true };");
  await stopRequestHeaderProbe();
  assertEq(anon.settled, true, '不带凭据的页内 fetch 没有正常 settle（401 又被 Chrome 扣住了？）：' + fmt(anon));
  assertEq(anon.status, 401, '不登录（不带凭据）时 /api/files 没被挡下来：' + fmt(anon));
  assertEq(anon.wa, null, '页内请求的 401 不该带 WWW-Authenticate（只有导航请求才发挑战，否则 fetch 会被浏览器挂起）：' + fmt(anon.wa));
  assertEq(anon.body, '{"error":"login required"}', '401 的响应体不对：' + fmt(anon.body));
  assertEq(withCreds.status, 200, '包装器补上凭据后 /api/files 应 200（包装器没生效？）：' + fmt(withCreds));
  assertEq(withCreds.n, DOC_PATHS.length, '包装器补凭据后应读到 ' + DOC_PATHS.length + ' 份夹具稿件，实际 ' + withCreds.n);
  assertEq(withCreds.off, false, '__jeAuthOff 没关回去（后面的用例会全 401）');
  const filesUrl = 'http://127.0.0.1:' + appPort + '/api/files';
  const observed = netRequests(filesUrl);
  assertEq(observed.length, 2, '观察到的 /api/files 请求应当是两条（不带凭据 + 带凭据），实际 ' + observed.length + '：' + clip(fmt(observed), 300));
  assertEq(observed[0].auth, '', '__jeAuthOff=true 时页内请求还带着 Authorization（包装器没关掉）：' + clip(fmt(observed[0].auth), 120));
  assertEq(observed[0].status, 401, 'Network 观察到第一条 /api/files 的状态码不是 401：' + clip(fmt(observed[0]), 200));
  assert(observed[1].auth.indexOf('Basic ') === 0, '包装器没给第二条 /api/files 补上 Basic 凭据：' + clip(fmt(observed[1].auth), 120));
  assertEq(observed[1].status, 200, 'Network 观察到第二条 /api/files 的状态码不是 200：' + clip(fmt(observed[1]), 200));
  observations.push('未登录的页内 fetch：401 + {"error":"login required"}，无 WWW-Authenticate（观察到的请求头里也没有 Authorization）；' +
    '包装器注入后同一条 200（' + DOC_PATHS.length + ' 份稿件）');

  // 4) 空提交：只给提示，不动界面（这条不发请求，所以不用观察请求头）
  const empty = await submitLoginForm('', '');
  assertEq(empty.defaultPrevented, true, '登录表单的 submit 没被 preventDefault（表单会真导航，凭据也就带不上）');
  await jsWait('return document.querySelector("#loginMsg").textContent.trim() === "用户名和口令都要填";', 4000, '空提交给出「用户名和口令都要填」');
  const p1 = await pageLoginState();
  assertEq(p1.maskHidden, false, '空提交后遮罩仍在');
  assertEq(p1.fileOptions, 0, '空提交后仍不该加载稿件列表');
  assertEq(p1.status, '请先登录', '空提交不该改状态栏：' + p1.status);

  // 5) 错口令：只给提示，不动界面。这条现在不需要任何截获 —— 服务端的 401 不带挑战头，
  //    app.js 的 fetch 能正常回来，「用户名或口令不对」应当真的写出来。
  await startRequestHeaderProbe();
  const wrong = await submitLoginForm(LOGIN_USER, LOGIN_WRONG_PASS);
  assertEq(wrong.defaultPrevented, true, '登录表单的 submit 没被 preventDefault');
  await jsWait('return document.querySelector("#loginMsg").textContent.trim() === "用户名或口令不对";', 5000, '错口令给出「用户名或口令不对」');
  await stopRequestHeaderProbe();
  const probe = netRequests(filesUrl);
  assertEq(probe.length, 1, '错口令这一趟应当只发出一条登录探针，实际 ' + probe.length + '：' + clip(fmt(probe), 300));
  assertEq(probe[0].auth.indexOf('Basic '), 0, '登录探针没带 Basic 凭据（attemptLogin 没走 basicHeader？）：' + clip(fmt(probe[0].auth), 120));
  assertEq(probe[0].status, 401, '服务端对错口令那条没回 401：' + clip(fmt(probe[0]), 200));
  const p2 = await pageLoginState();
  assertEq(p2.maskHidden, false, '错口令后遮罩仍在');
  assertEq(p2.fileOptions, 0, '错口令后仍不该加载稿件列表');
  assertEq(p2.status, '请先登录', '错口令不该改状态栏：' + p2.status);

  // 6) 正确凭据（用户名前后各多一个空格）：解锁整个界面 —— 前端 attemptLogin 要 trim，
  //    跟服务端读环境变量时的 TrimSpace 同一口径，否则「粘贴多带个空格」只会得到一句误导的提示。
  await startStatusRecorder(); // 「已登录」会被随后的「共 N 个稿件」顶掉，只能靠变更记录抓
  const ok = await submitLoginForm(' ' + LOGIN_USER + ' ', LOGIN_PASS);
  assertEq(ok.defaultPrevented, true, '登录表单的 submit 没被 preventDefault');
  await jsWait('const m = document.querySelector("#loginMask"); return !!m && m.hidden;', 8000, '带空格的用户名 + 正确口令也能登录（遮罩收起）');
  const logged = await waitStatusEntry('已登录', 6000, '登录成功后状态栏该出现过「已登录」');
  assertEq(logged, '已登录', '登录成功后状态栏的文案不对');
  const p3 = await pageLoginState();
  assertEq(p3.maskHidden, true, '登录成功后 #loginMask 应 hidden');
  assertEq(p3.passLen, 0, '登录成功后口令框必须清空');
  assertEq(p3.msg, '已登录', '#loginMsg 该写「已登录」：' + fmt(p3.msg));
  assert(p3.fileOptions >= DOC_OPTIONS, '登录后 #fileSelect 该填上夹具稿件，实际 ' + p3.fileOptions + ' 个：' + p3.fileValues);
  for (const rel of DOC_PATHS) {
    assert(p3.fileValues.indexOf(rel) >= 0, '登录后 #fileSelect 里没有 ' + rel + '：' + p3.fileValues);
  }
  await jsWait("return document.querySelector('#docTitle').textContent.trim() === 'ch01.md';", 10000, '登录后自动加载第一份稿件（界面活了）');
  observations.push('登录用户名前后各带一个空格（" ' + LOGIN_USER + ' "）登录成功：前端 trim 与服务端 TrimSpace 口径一致');

  // 7) 凭据只活在内存里：口令 / Basic 头都不许落到 storage 里
  const storage = await js(
    "const dump = function (s) { try { return Object.keys(s).map(function (k) { return k + '=' + s.getItem(k); }).join('|'); } catch (e) { return ''; } };" +
    "return { local: dump(localStorage), session: dump(sessionStorage) };"
  );
  const allStore = storage.local + '|' + storage.session;
  assert(allStore.indexOf(LOGIN_PASS) < 0, '口令不该写进 localStorage / sessionStorage：' + clip(fmt(storage), 300));
  assert(allStore.indexOf(LOGIN_USER) < 0, '用户名不该写进 localStorage / sessionStorage：' + clip(fmt(storage), 300));
  assert(allStore.indexOf('Basic ') < 0, 'Authorization 头不该写进 storage：' + clip(fmt(storage), 300));

  // 8) 收尾：包装器还在、注入是开着的状态 —— 后面的用例继续在登录态里跑
  const tail = await pageLoginState();
  assertEq(tail.wrapped, true, '页内 fetch 包装器还得在（后面用例要用）');
  assertEq(tail.authOff, false, '__jeAuthOff 必须关掉，恢复凭据注入');
  observations.push('登录用例：storage 内容 = ' + clip(fmt(storage), 200));
});

testCase(16, '凭据轮换：服务按原端口换口令重启后，app 自己的 api() 收到 401 就退回登录遮罩，新口令重新登录后界面恢复可用', async function () {
  // 前置：界面是活的、已加载稿件，app.js 内存里揣着旧凭据（state.authHeader）
  await loadDocViaUI('ch01.md');
  const before = await pageLoginState();
  assertEq(before.maskHidden, true, '轮换之前应当处于登录态');

  // 页面不动，把服务按同一个端口重启，只换 JUST_EDIT_LOGIN_PASS：旧凭据在服务器上立刻失效。
  await startStatusRecorder();
  const rot = await restartServerWithPassword(LOGIN_PASS2);

  // 点真实按钮触发 app 自己的 api()：它还带着旧 Authorization → 401（不带挑战头，所以能回到 JS）
  await js("document.querySelector('#btnLoad').click(); return true;");
  await jsWait('const m = document.querySelector("#loginMask"); return !!m && !m.hidden;', 8000, '401 之后登录遮罩挂回来（requireLoginNow）');
  const kicked = await pageLoginState();
  assertEq(kicked.maskHidden, false, '401 之后 #loginMask 应当显示');
  assertEq(kicked.msg, '登录已失效，请重新登录', '#loginMsg 该写「登录已失效，请重新登录」：' + fmt(kicked.msg));
  const log = await statusLog();
  const iKick = log.indexOf('登录已失效，请重新登录');
  assert(iKick >= 0, '状态栏变更记录里没有「登录已失效，请重新登录」：' + clip(fmt(log), 400));
  // requireLoginNow 写完状态栏后，调用方（loadFile）的 catch 还会写一条「加载失败: …」把它顶掉。
  // 前端在 401 时抛的是中文 Error（不再是服务端的 login required），所以这条也不能出现英文技术文案。
  const iFail = log.findIndex(function (s) { return s.indexOf('加载失败') === 0; });
  assert(iFail >= 0, '状态栏变更记录里没有调用方写的那条「加载失败: …」：' + clip(fmt(log), 400));
  assertEq(log[iFail], '加载失败: 登录已失效，请重新登录', '调用方在 401 下该写中文提示，不该漏出 login required：' + fmt(log[iFail]));
  // 再往后 frpc 每 6 秒的轮询同样 401 → 又一次 requireLoginNow，文案就停在那。
  await jsWait('return document.querySelector("#status").textContent.trim() === "登录已失效，请重新登录";', 12000,
    '状态栏最终停在「登录已失效，请重新登录」（等下一次后台轮询把它刷回来）');
  observations.push('401 兜底的状态栏实况：先「登录已失效，请重新登录」，被调用方的「加载失败: 登录已失效，请重新登录」顶掉，' +
    '随后 frpc 轮询的 401 再把它写回来（变更记录：' + clip(fmt(log), 260) + '）');

  // 服务端已经换口令：页内用旧凭据必须 401；包装器也要跟着刷新成新口令
  await installFetchAuthWrapper();
  const stale = await js("const r = await fetch('/api/files', { headers: { Authorization: 'Basic ' + btoa(unescape(encodeURIComponent(" +
    JSON.stringify(LOGIN_USER + ':' + LOGIN_PASS) + "))) } }); return r.status;");
  assertEq(stale, 401, '页内拿旧凭据打 /api/files 应 401（服务器已经换成第二个口令）');
  const fresh = await js("const r = await fetch('/api/files'); const d = await r.json(); return { status: r.status, n: (d.files || []).length };");
  assertEq(fresh.status, 200, '页内包装器换新口令后 /api/files 应 200');
  assertEq(fresh.n, DOC_PATHS.length, '换新口令后应读到 ' + DOC_PATHS.length + ' 份夹具，实际 ' + fresh.n);

  // 用新口令在真实表单里重新登录（loginThroughUI 里的 activePass 已经是第二个口令）
  await loginThroughUI('轮换后');
  const after = await pageLoginState();
  assertEq(after.maskHidden, true, '用新口令登录后遮罩应收起');
  assertEq(after.msg, '已登录', '重新登录后 #loginMsg 该是「已登录」：' + fmt(after.msg));
  assertEq(after.passLen, 0, '重新登录后口令框也要清空');

  // 界面确实恢复可用：换一份稿件、读回正文与标注都得走通（新凭据在 app.js 内存里）
  await loadDocViaUI('concurrent.md');
  const doc = await js("const r = await fetch('/api/file?path=' + encodeURIComponent('concurrent.md'));" +
    "const t = await r.text(); return { status: r.status, head: t.slice(0, 12) };");
  assertEq(doc.status, 200, '重新登录后 /api/file 应 200');
  assertEq(doc.head, fixtures.CONCURRENT.slice(0, 12), '重新登录后读回的正文不是那份稿件');
  const ann = await fetchAnnotations('concurrent.md');
  assertEq(ann.status, 200, '重新登录后 GET /api/annotations 应 200');
  await startStatusRecorder();
  await loadDocViaUI('ch01.md');
  const loaded = await waitStatusEntry('已加载 ', 8000, '重新登录后加载稿件的标注文案');
  assertEq(loaded, '已加载 0 条标注', '重新登录后加载 ch01.md 的状态栏文案不对');
  observations.push('凭据轮换跑通：服务同端口重启（PID ' + rot.oldPid + ' → ' + rot.newPid + '）→ 旧凭据 401 → 遮罩挂回 → ' +
    '用第二个口令在 UI 里重新登录 → 稿件正文 / 标注 / 状态栏全部恢复');
});

testCase(17, 'Git 克隆：只在「已配账户 + 当前目录不是仓库」时出现；地址校验、失败撤销 .git、清除凭据后收起', async function () {
  // 这条不打真实网络：不可达地址用 RFC 6761 保留的 .invalid TLD，任何机器都必 DNS 失败。
  const before = fs.readdirSync(docsDir);
  assert(before.indexOf('.git') < 0, '用例开始时稿件根目录不该已经有 .git：' + fmt(before));

  // 1) 还没配 Git 账户 → 菜单里不该有这一项
  assertEq(await js('const b = document.querySelector("#gitClone"); return !!b && !b.hidden;'), false,
    '没配 Git 账户时「克隆 (clone)…」不该出现');

  // 2) 走真实 UI 登录 Git（假凭据：host 是 .invalid，绝不会发出去）
  await js('document.querySelector("#ddGit").click();' +
    'document.querySelector(\'#ddGitMenu button[data-act="git-auth"]\').click();');
  await jsWait('return !!document.querySelector("#gaUser");', 6000, 'Git 登录对话框打开');
  await js('document.querySelector("#gaUser").value = "je-test";' +
    'document.querySelector("#gaPass").value = "not-a-real-token";' +
    'document.querySelector("#gaHost").value = "example.invalid";' +
    'document.querySelector(".modal-ok").click();');
  await jsWait('return !document.querySelector(".modal-mask");', 8000, 'Git 登录对话框关闭');
  const cred = await js('const r = await fetch("/api/git/cred-status"); return await r.json();');
  assertEq(cred && cred.configured, true, 'Git 登录没生效：' + fmt(cred));

  // 3) 条件露出：有了账户、且当前目录仍不是仓库
  await jsWait('const b = document.querySelector("#gitClone"); return !!b && !b.hidden;', 8000,
    '配好账户且不是仓库 → 「克隆 (clone)…」应出现');

  // 4) 对话框：空地址提交不该发请求
  // Network 观察里的 URL 是绝对地址（页内 fetch 写的是相对路径），所以要比 appUrl() 拼出来的那个。
  const cloneURL = appUrl() + 'api/git/clone';
  await startRequestHeaderProbe();
  await js('document.querySelector("#gitClone").click();');
  await jsWait('return !!document.querySelector("#gcUrl") && !!document.querySelector("#gcMsg");', 6000, '克隆对话框元素齐全');
  const who = await js('return (document.querySelector("#gcWho") || {}).textContent || "";');
  assert(who.indexOf('je-test') >= 0, '克隆对话框应显示当前账户：' + fmt(who));
  await js('document.querySelector(".modal-ok").click();');
  assertEq(await js('return document.querySelector("#gcMsg").textContent;'), '请把远程仓库地址填上（https://…）',
    '空地址的提示不对');
  assertEq(netRequests(cloneURL).length, 0, '空地址不该发出 /api/git/clone 请求');

  // 5) file:// 被服务端拒 → 400 + 提示原样落到 #gcMsg
  await js('document.querySelector("#gcUrl").value = "file:///etc/git/x.git"; document.querySelector(".modal-ok").click();');
  const mFile = await jsWait('var t = document.querySelector("#gcMsg").textContent; return t.indexOf("克隆失败") === 0 ? t : "";', 8000,
    'file:// 地址被拒的提示');
  assert(mFile.indexOf('仓库地址不合法') >= 0, 'file:// 应当被地址校验挡掉：' + fmt(mFile));
  const reqs5 = netRequests(cloneURL);
  assert(reqs5.length >= 1 && reqs5[reqs5.length - 1].status === 400, 'file:// 那次请求应回 400：' + fmt(reqs5));

  // 5b) 服务端在校验阶段就拒掉的请求，不该在界面上显示任何「进度」——
  //     否则用户看到的是上一轮克隆留下的现场，比没有更糟。
  assertEq(await js('var b = document.querySelector("#gcProg"); return !!b && b.hidden;'), true,
    '被 400 挡下的请求不该显示克隆进度区');

  // 6) 真走一遍 git：不可达的 https 地址 → 抓取失败 → 撤销刚建的 .git
  await js('document.querySelector("#gcUrl").value = "https://je-does-not-exist.invalid/books.git";');
  const during = await js('var b = document.querySelector(".modal-ok"); b.click(); return { text: b.textContent, disabled: b.disabled };');
  assert(/克隆中/.test(during.text) && during.disabled, '克隆进行中按钮应变「克隆中…」并禁用，实际 ' + fmt(during));
  const mNet = await jsWait('var t = document.querySelector("#gcMsg").textContent; return t.indexOf("抓取远端失败") >= 0 ? t : "";', 30000,
    '不可达远端的失败提示（应含「已撤销」）');
  assert(mNet.indexOf('已撤销') >= 0, '失败信息里应说明已撤销 .git：' + fmt(mNet));
  assertEq(await js('var b = document.querySelector(".modal-ok"); return b.textContent + "|" + b.disabled;'), '开始克隆|false',
    '失败后按钮要恢复可点');
  const reqs6 = netRequests(cloneURL);
  const lastReq = reqs6[reqs6.length - 1];
  assertEq(lastReq && lastReq.status, 502, '不可达远端应回 502（category network）：' + fmt(reqs6));

  // 6b) 进度区：失败后仍要看得见「停在哪一步 / git 最后说了什么 / 用了多久」，
  //     而且必须真的轮询过状态接口（不轮询就没有这套信息）。
  const prog = await js('var b = document.querySelector("#gcProg");' +
    'return { hidden: !b || b.hidden,' +
    ' head: document.querySelector("#gcHead").textContent,' +
    ' phase: document.querySelector("#gcPhase").textContent,' +
    ' pct: document.querySelector("#gcPct").textContent,' +
    ' line: document.querySelector("#gcLine").textContent,' +
    ' log: document.querySelector("#gcLog").textContent,' +
    ' bar: document.querySelector("#gcBar").className };');
  assertEq(prog.hidden, false, '失败后进度区应当留着（显示它停在哪一步）');
  assert(prog.phase.indexOf('抓取远端') >= 0, '进度区该说明停在哪一步：' + fmt(prog.phase));
  assert(prog.pct.indexOf('未给百分比') >= 0, 'git 没给百分比时要老实说明，不能画一条假进度：' + fmt(prog.pct));
  assert(prog.line.indexOf('resolve host') >= 0 || prog.line.indexOf('unable to access') >= 0,
    '最后一行应是 git 的原话：' + fmt(prog.line));
  assert(prog.log.indexOf('Initialized empty Git repository') >= 0,
    '进度区的输出尾巴里应能看到前面几步的原话（真 git 的 init 就写了这句）：' + fmt(prog.log));
  assert(/本轮克隆：抓取远端/.test(prog.head) && prog.head.indexOf('已用') >= 0,
    '标题行应带「本轮克隆：<步骤> ｜ 已用 N 秒」：' + fmt(prog.head));
  assert(prog.bar === 'gc-bar-fill gc-run', '没有百分比时进度条要走「在动/不知道」那套样式，实际 ' + fmt(prog.bar));
  const statusURL = appUrl() + 'api/git/clone-status';
  assert(netRequests(statusURL).length >= 3, '应当轮询过 /api/git/clone-status（打开 + 基准 + 收尾）：' + fmt(netRequests(statusURL).map(function (r) { return r.status; })));
  assertEq(await js('var st = await (await fetch("/api/git/clone-status")).json(); return st.active + "|" + st.done + "|" + st.phase;'),
    'false|true|抓取远端', '状态接口应留下「已结束 + 停在抓取远端」');

  // 7) Node 侧核对现场：.git 必须被撤销，整个稿件根目录应与用例开始前一字不差
  const after = fs.readdirSync(docsDir);
  assert(after.indexOf('.git') < 0, '克隆失败后稿件根目录里不该留 .git：' + fmt(after));
  assertEq(JSON.stringify(after.slice().sort()), JSON.stringify(before.slice().sort()),
    '克隆失败前后，稿件根目录里的条目应当完全一致（夹具一份不少、也没多出东西）');

  // 8) 目录仍不是仓库，账户还在 → 这一项仍可见
  const gs = await js('const r = await fetch("/api/git/status"); return await r.json();');
  assertEq(gs && gs.isRepo, false, '失败的克隆不该把目录变成仓库：' + fmt(gs));
  assertEq(await js('const b = document.querySelector("#gitClone"); return !!b && !b.hidden;'), true, '账户还在时克隆项应仍可见');

  // 8b) 提交身份：容器里没有 user.name / user.email，git commit 会直接失败；
  //     菜单里要能设（含非法输入的提示、成功后回填），也能两个都留空清掉。
  assertEq(await js('const b = document.querySelector(\'#ddGitMenu button[data-act="git-ident"]\'); return !!b;'),
    true, 'Git 菜单里应有「提交身份…」');
  await js('document.querySelector(\'#ddGitMenu button[data-act="git-ident"]\').click();');
  await jsWait('return !!document.querySelector("#giName") && !!document.querySelector("#giEmail");', 6000, '提交身份对话框');
  await js('document.querySelector("#giName").value = "编辑"; document.querySelector("#giEmail").value = "不是邮箱"; document.querySelector(".modal-ok").click();');
  const badIdent = await jsWait('var t = document.querySelector("#giMsg").textContent; return t.indexOf("email 不合法") >= 0 ? t : "";', 8000,
    '非法 email 的提示');
  assert(/email 不合法/.test(badIdent), 'email 非法应有提示：' + fmt(badIdent));
  assertEq(await js('const j = await (await fetch("/api/git/cred-status")).json(); return j.identitySet;'), false,
    '非法输入不该把身份写进服务器');
  await js('document.querySelector("#giEmail").value = "editor@example.com"; document.querySelector(".modal-ok").click();');
  const identSet = await jsWait('const j = await (await fetch("/api/git/cred-status")).json(); return j.identitySet ? (j.name + "|" + j.email) : "";', 8000,
    '提交身份应写进服务器内存');
  assertEq(identSet, '编辑|editor@example.com', '身份设置结果不对');
  await js('document.querySelector(\'#ddGitMenu button[data-act="git-ident"]\').click();');
  await jsWait('var n = document.querySelector("#giName"); return !!n && n.value === "编辑" && document.querySelector("#giEmail").value === "editor@example.com";',
    8000, '重开对话框应回填当前身份');
  // name 留空 → 自动用刚登录的账户名（部署时少填一个变量就是这条路）
  await js('document.querySelector("#giName").value = ""; document.querySelector("#giEmail").value = "je@example.com"; document.querySelector(".modal-ok").click();');
  const identDerived = await jsWait('const j = await (await fetch("/api/git/cred-status")).json(); return j.identitySet && j.nameSource === "account" ? (j.name + "|" + j.email) : "";',
    8000, 'name 留空时应回退到登录账户名');
  assertEq(identDerived, 'je-test|je@example.com', 'name 的回退不对');
  // 再开一次：回填的是「真正会用的那份」（name 是补出来的账户名），两个清空即清除
  await js('document.querySelector(\'#ddGitMenu button[data-act="git-ident"]\').click();');
  await jsWait('var n = document.querySelector("#giName"); return !!n && n.value === "je-test";', 6000, '身份对话框应回填补出来的 name');
  await js('document.querySelector("#giName").value = ""; document.querySelector("#giEmail").value = ""; document.querySelector(".modal-ok").click();');
  const identCleared = await jsWait('const j = await (await fetch("/api/git/cred-status")).json(); return j.identitySet === false;', 8000,
    '两个都留空 = 清除身份');
  assertEq(identCleared, true, '清除身份没生效');

  // 9) 清除凭据 → 状态机另一半：这一项收起
  await js('document.querySelector(\'#ddGitMenu button[data-act="git-auth"]\').click();');
  await jsWait('return !!document.querySelector("#gaClear");', 6000, 'Git 登录对话框（带「清除凭据」）');
  await js('document.querySelector("#gaClear").click();');
  await jsWait('const b = document.querySelector("#gitClone"); return !!b && b.hidden;', 8000, '清除凭据后克隆项应收起');
  await js('var x = document.querySelector(".modal-x"); if (x) x.click(); return 1;');
  await stopRequestHeaderProbe();

  observations.push('克隆用例实况：无账户不露出 → 登录 Git 后露出；空地址不发请求；file:// → 400（且进度区不显示任何进度）；' +
    '不可达 https → 502「抓取远端失败…已撤销」，进度区留着显示「本轮克隆：抓取远端 ｜ 已用 N 秒」+ git 原话，状态接口被轮询过；' +
    '稿件根目录里没有 .git 残留、夹具一份不少；清除凭据后菜单项收起。（失败提示原文：' + clip(fmt(mNet), 200) + '）');
});

testCase(18, 'Git 远端操作进度 + 「服务器日志 / 诊断」面板：点推送不再没反应，服务器侧的事网页上能查', async function () {
  // 这条对着真实报障写：NAS 的容器里点「推送」后页面完全没反应，也没有任何日志可查。
  // 前半走真接口（诊断面板读的必须是服务器里的真日志、真 recent，含用例 17 那次失败克隆）；
  // 后半用页内 fetch 桩把「一次跑满 5 分钟的 push」压成 2.5 秒：真等 5 分钟不现实，
  // 而这条路上界面对每个接口的反应都必须一字不差。桩只拦 Git 远端那几个接口，其余原样放行。

  // ---------- 1) 菜单里要有这一项（放在「推送 (push)…」之后） ----------
  const diagBtn = await js(
    "var b = document.querySelector('#ddGitMenu button[data-act=\"git-diag\"]');" +
    "return b ? (b.textContent + '||' + (b.getAttribute('title') || '')) : '';");
  assert(/服务器日志 \/ 诊断…/.test(diagBtn), 'Git 菜单里应有「服务器日志 / 诊断…」：' + fmt(diagBtn));
  assert(diagBtn.indexOf('docker logs') >= 0, '这一项的 title 要说明它解决什么：' + clip(diagBtn, 220));

  await startRequestHeaderProbe();

  // ---------- 2) 面板三块都在，且读的是服务器现场 ----------
  await js("document.querySelector('#ddGit').click();" +
    "document.querySelector('#ddGitMenu button[data-act=\"git-diag\"]').click();");
  await jsWait("return !!document.querySelector('#dgActive') && !!document.querySelector('#dgRecent') && !!document.querySelector('#dgLog');",
    6000, '诊断面板的三块都建出来了');
  const modalText = await js("return document.querySelector('.modal').innerText;");
  assert(modalText.indexOf('当前在跑的 Git 操作') >= 0, '面板里要有「当前在跑的 Git 操作」这块：' + clip(modalText, 200));
  assert(modalText.indexOf('最近 Git 远端操作') >= 0, '面板里要有「最近 Git 远端操作」这块：' + clip(modalText, 200));
  assert(modalText.indexOf('服务器最近日志') >= 0, '面板里要有「服务器最近日志」这块：' + clip(modalText, 200));
  assert(/modal-wide/.test(await js("return document.querySelector('.modal').className;")),
    '诊断面板要走宽版：recent 表七列，520px 会把 git 原话挤成一列竖字');

  assertEq(await js("return document.querySelector('#dgActive').textContent;"), '没有正在进行的 Git 操作',
    '这会儿没操作在跑，第一块该这么说');
  const recentTxt = await js("return document.querySelector('#dgRecent').textContent;");
  assert(recentTxt.indexOf('克隆') >= 0 && recentTxt.indexOf('origin') >= 0 && recentTxt.indexOf('失败（network）') >= 0,
    '用例 17 那次失败克隆应进 recent 表（种类 / 远端 / 结果 + 分类）：' + clip(recentTxt, 400));
  assert(/\d+ 秒/.test(recentTxt), 'recent 表里要有用时（fmtDur）：' + clip(recentTxt, 400));
  const recentHtml = await js("return document.querySelector('#dgRecent').innerHTML;");
  assert(/^<table/.test(recentHtml), 'recent 应是表格：' + clip(recentHtml, 120));
  assert(recentHtml.indexOf('<th>最后一步</th>') >= 0, 'recent 表要有「最后一步」这一列：' + clip(recentHtml, 260));
  assert(/diag-phase">[^—]/.test(recentHtml),
    '那一列要填后端给的 phase（用例 17 那次克隆停在「抓取远端」），不能是 — 占位：' + clip(recentHtml, 260));
  const logTxt = await js("return document.querySelector('#dgLog').textContent;");
  assert(logTxt.indexOf('[git]') >= 0, '日志区里应能看到 [git] 那几行：' + clip(logTxt, 200));
  assert(/^\d{4}[\/-]\d{2}[\/-]\d{2}[ T]\d{2}:\d{2}:\d{2}/.test(logTxt),
    '每行行首该有一个服务器时间戳（正文自带时就按原样显示，与 docker logs 一字不差）：' + clip(logTxt, 160));
  const dblStamp = await js(
    "return document.querySelector('#dgLog').textContent.split('\\n')" +
    ".filter(function (l) { return /^\\d{4}[\\/-]\\d{2}[\\/-]\\d{2}.{0,40}\\d{4}[\\/-]\\d{2}[\\/-]\\d{2}/.test(l); }).length;");
  assertEq(dblStamp, 0, '不该出现「一行两个时间戳」：ring 的 at 与正文自带的戳拼一起会让人分不清哪个是真的');
  assert(Math.abs(await js("var p = document.querySelector('#dgLog'); return p.scrollHeight - p.clientHeight - p.scrollTop;")) <= 6,
    '日志区要自动滚到底，不然最新一行看不见');
  assertEq(await js("var c = document.querySelector('#dgAuto'); return c.type + '|' + c.checked;"), 'checkbox|true',
    '自动刷新默认开着');

  // ---------- 3) 日志按游标增量刷、复选框能暂停、关掉模态必须停轮询 ----------
  const urls = function () {
    return netRequestsLike('/api/logs').map(function (x) { return String(x.url).replace(appUrl(), ''); });
  };
  assert(/^api\/logs\?since=0&limit=200$/.test(urls()[0]), '打开时先取最近 200 行：' + fmt(urls()));
  await sleep(2600);
  const cursors = urls().map(function (u) { return Number((u.match(/since=(\d+)/) || [0, -1])[1]); });
  assert(cursors.length >= 2, '自动刷新应每 2 秒打一次 /api/logs：' + fmt(urls()));
  assert(cursors[cursors.length - 1] > 0, '刷新要带上一轮的 latest 当游标（增量取，不是每轮整份重取）：' + fmt(urls()));
  assert(cursors.every(function (v, i) { return i === 0 || v >= cursors[i - 1]; }), '游标只该往前推：' + fmt(cursors));
  assert(/since=\d+&limit=500$/.test(urls()[urls().length - 1]), '增量那一轮把上限抬到 500：' + fmt(urls().slice(-1)));

  await js("var c = document.querySelector('#dgAuto'); c.checked = false; c.dispatchEvent(new Event('change')); return 1;");
  const paused = urls().length;
  await sleep(2400);
  assertEq(urls().length, paused, '取消自动刷新后就不该再打 /api/logs');
  const frozen = await js("return document.querySelector('#dgLog').textContent.length;");
  await sleep(1000);
  assertEq(await js("return document.querySelector('#dgLog').textContent.length;"), frozen, '暂停时这一屏该停在原地，方便逐行看');
  await js("var c = document.querySelector('#dgAuto'); c.checked = true; c.dispatchEvent(new Event('change')); return 1;");
  await sleep(400);
  assert(urls().length > paused, '重新勾上要马上恢复刷新（不等下一个 2 秒）');

  await js("document.querySelector('.modal-x').click(); return 1;");
  await jsWait("return !document.querySelector('.modal-mask');", 4000, '关掉诊断面板');
  const closedAt = urls().length;
  await sleep(2600);
  assertEq(urls().length, closedAt, '关掉模态后必须停掉日志轮询（openModal 的 onClose），否则界面背后一直打接口');

  // ---------- 4) 一次「跑满上限」的 push：界面上必须有现场 ----------
  const stub = [
    'window.__jeGitReal = window.fetch;',
    'window.__jeGitStub = { mode: "idle", calls: { op: 0, push: 0 } };',
    'var send = function (body, status) {',
    '  return new Promise(function (resolve) { setTimeout(resolve, 0); }).then(function () {',
    '    return new Response(JSON.stringify(body), { status: status || 200, headers: { "Content-Type": "application/json" } });',
    '  });',
    '};',
    'window.fetch = function (u, o) {',
    '  var url = String(u); var s = window.__jeGitStub;',
    '  if (url.indexOf("/api/git/remotes") >= 0) return send({ remotes: [{ name: "origin", url: "https://example.invalid/books.git" }] });',
    '  if (url.indexOf("/api/git/status") >= 0) return send({ isRepo: true, branch: "main", changes: [], recent: "" });',
    '  if (url.indexOf("/api/git/op-status") >= 0) {',
    '    s.calls.op++;',
    '    if (s.mode === "running") {',
    '      return send({ active: { kind: "push", remote: "origin", branch: "", phase: "push",',
    '        line: "Writing objects: 40% (5/12)",',
    '        log: ["L1","L2","L3","L4","L5","L6","L7","L8","L9","L10","L11","L12"],',
    '        elapsedMs: 80000, sinceLineMs: 9000, timeoutMs: 300000, startedAt: "2026-12-19T05:40:00Z" },',
    '        recent: [], cloneActive: false, cloneElapsedMs: 0 });',
    '    }',
    '    if (s.mode === "done") {',
    '      return send({ active: null, cloneActive: false, cloneElapsedMs: 0, recent: [',
    '        { kind: "push", remote: "origin", branch: "", startedAt: "2026-12-19T05:40:00Z",',
    '          durationMs: 5000, phase: "push", ok: false, status: 504, category: "timeout",',
    '          brief: "fatal: the remote end hung up unexpectedly" } ] });',
    '    }',
    '    return send({ active: null, recent: [], cloneActive: false, cloneElapsedMs: 0 });',
    '  }',
    '  if (url.indexOf("/api/git/push") >= 0) {',
    '    s.calls.push++; s.mode = "running";',
    '    return new Promise(function (resolve) { setTimeout(resolve, 2500); }).then(function () {',
    '      s.mode = "done";',
    '      return send({ error: "push 跑满了 5 分 0 秒上限（JUST_EDIT_GIT_REMOTE_TIMEOUT），已中止。远端可能是到不了，也可能只是慢。", category: "timeout" }, 504);',
    '    });',
    '  }',
    '  return window.__jeGitReal(u, o);',
    '};'
  ].join('\n');
  await js(stub);

  await js("document.querySelector('#ddGit').click(); document.querySelector('#ddGitMenu button[data-act=\"git-push\"]').click();");
  await jsWait("return !!document.querySelector('#psRemote') && !!document.querySelector('#opProg');", 6000, '推送对话框（带进度区）');
  assertEq(await js("var b = document.querySelector('#opProg'); return !!b.hidden;"), true, '还没点确定之前，进度区该藏着');
  const during = await js("var b = document.querySelector('.modal-ok'); b.click(); return { text: b.textContent, disabled: b.disabled };");
  assert(/推送中…/.test(during.text) && during.disabled, '点确定后按钮应变「推送中…」并禁用（本次报障一半就是「点了没反应」）：' + fmt(during));

  const read = "var g = function (id) { var n = document.querySelector('#' + id); return n ? n.textContent : ''; };" +
    "return { hidden: document.querySelector('#opProg').hidden, head: g('opHead'), step: g('opStep')," +
    " line: g('opLine'), log: g('opLog'), logLines: g('opLog').split('\\n').length };";

  // 进行中：轮询把现场画出来（标题 / 哪一步 / git 最新一行 / 多久没新东西 / 输出尾巴）
  await jsWait("var t = document.querySelector('#opHead'); return !!t && t.textContent.indexOf('正在推送') === 0;", 6000,
    '进度区出现「正在推送 (push) …」');
  const live = await js(read);
  assertEq(live.hidden, false, '进度区应当显示出来');
  assert(/^正在推送 \(push\) ｜ 已用 1 分 20 秒 ｜ 上限 5 分 0 秒$/.test(live.head), '标题行不对：' + fmt(live.head));
  assertEq(live.step, '当前步骤：push', '要说明现在停在哪一步');
  assert(live.line.indexOf('Writing objects: 40%') >= 0 && live.line.indexOf('已经 9 秒 没有新输出') >= 0,
    'git 最新一行 + 「多久没新东西」都得在：' + fmt(live.line));
  assertEq(live.logLines, 8, '输出尾巴只留最近 8 行：' + fmt(live.log));

  // POST 回 504 之后：收尾那次读必须补上「本轮停在哪、git 说了什么」
  await jsWait("var t = document.querySelector('#opHead'); return !!t && t.textContent.indexOf('本轮推送') === 0;", 8000,
    '收尾再读一次 op-status');
  const after = await js(read);
  assert(/^本轮推送 \(push\) ｜ 停在：push ｜ 已用 5 秒 ｜ 上限 5 分 0 秒 ｜ 失败（timeout）$/.test(after.head),
    '本轮结论不对（失败那次要带上停在第几步）：' + fmt(after.head));
  assertEq(after.step, '最后步骤：push', '结束后也要说明停在哪一步');
  assert(after.line.indexOf('fatal: the remote end hung up') >= 0, 'git 最后那一行必须留着：' + fmt(after.line));
  const errTxt = await js("return document.querySelector('#psMsg').textContent;");
  assert(errTxt.indexOf('跑满了 5 分 0 秒') >= 0, '正文该是服务端那句超时说明：' + clip(errTxt, 300));
  assert(errTxt.indexOf('JUST_EDIT_GIT_REMOTE_TIMEOUT') >= 0 && errTxt.indexOf('容器到不了') >= 0,
    '按 category 追加的中文指引要在（用户看完知道该改哪个环境变量）：' + clip(errTxt, 400));
  assertEq(await js("var b = document.querySelector('.modal-ok'); return b.textContent + '|' + b.disabled;"), '推送|false',
    '失败后按钮要恢复可点');
  assert(/本轮推送 \(push\) ｜ 停在：push ｜ 已用 5 秒/.test(await js("return document.querySelector('#status').textContent;")),
    '关掉对话框也要继续：状态栏镜像了现场');

  const calls = await js("return window.__jeGitStub.calls;");
  assertEq(calls.push, 1, '只该发一次 /api/git/push：' + fmt(calls));
  assert(calls.op >= 3, 'op-status 至少要有「基准 + 轮询 + 收尾」三发：' + fmt(calls));
  await js("document.querySelector('.modal-x').click(); return 1;");
  const atClose = await js("return window.__jeGitStub.calls.op;");
  await sleep(1800);
  assertEq(await js("return window.__jeGitStub.calls.op;"), atClose, 'POST 收尾后轮询就该停掉，不能一直打到下一个操作');
  await js("window.fetch = window.__jeGitReal; delete window.__jeGitReal; delete window.__jeGitStub; return 1;");
  await stopRequestHeaderProbe();

  observations.push('远端操作进度 + 诊断面板实况：菜单里有「服务器日志 / 诊断…」；面板三块（现场 / recent 表 / 日志）都来自真接口，' +
    '用例 17 那次失败克隆进了 recent 表（克隆 · 最后一步「抓取远端」· origin · 失败（network）· fmtDur 用时），日志区带服务器本地时间戳并滚到底，' +
    '每 2 秒按 since 游标增量刷、复选框能暂停/恢复、关掉模态后轮询停掉；' +
    '推送进行中按钮变「推送中…」并禁用、进度区显示「正在推送 (push) ｜ 已用 ｜ 上限」+ 当前步骤 + git 最新一行 + 9 秒没新输出的点破 + 最近 8 行；' +
    '504 回来后收尾再读一次，显示「本轮推送 (push) ｜ 停在：push ｜ 已用 5 秒 ｜ 上限 5 分 0 秒 ｜ 失败（timeout）」与 git 原话，' +
    '错误行按 category 追加「调大 JUST_EDIT_GIT_REMOTE_TIMEOUT / 确认容器能否访问该 host」那句指引，状态栏同步。');
});

// ---------------- 用例 19 的夹具：页内 /api/frp/status 桩 ----------------
// 这条刻意不真起 frpc：真隧道要一个 frps、要联网，测试里不该往外发东西（frpc_test.go 同口径）。
// 后端的 unprotected 字段由 Go 侧契约测试钉住（api_test.go / frpc_test.go），这里钉的是另一半：
// 前端拿到「隧道已连上 + 没有鉴权」的快照之后，界面上究竟出现什么、它在深浅两套主题下是不是都读得清，
// 以及登录恢复之后警示能不能自动收起。
// 做法：在 installFetchAuthWrapper 那层之上再包一层 fetch，只对 /api/frp/status 回一份造好的 JSON，
// 其余请求原样放行；用例收尾必须还原这一层，别把后面的用例带跑。
async function setFrpcStatusStub(payload) {
  const body = [
    'window.__jeFrpcStub = ' + JSON.stringify(payload) + ';',
    'if (window.__jeFrpcStubOn) return "updated";',
    'window.__jeFrpcRealFetch = window.fetch;',
    'window.fetch = function (input, init) {',
    '  var u = (typeof input === "string" || input instanceof URL) ? String(input) : null;',
    '  if (u !== null && window.__jeFrpcStub) {',
    '    var abs = null;',
    '    try { abs = new URL(u, location.href); } catch (e) { abs = null; }',
    '    if (abs && abs.pathname === "/api/frp/status") {',
    '      return Promise.resolve(new Response(JSON.stringify(window.__jeFrpcStub),',
    '        { status: 200, headers: { "Content-Type": "application/json" } }));',
    '    }',
    '  }',
    '  return window.__jeFrpcRealFetch(input, init);',
    '};',
    'window.__jeFrpcStubOn = true;',
    'return "installed";'
  ].join(' ');
  const v = await js(body);
  assert(v === 'installed' || v === 'updated', '页内 /api/frp/status 桩没装上：' + fmt(v));
  return v;
}

async function clearFrpcStatusStub() {
  const v = await js(
    'window.__jeFrpcStub = null;' +
    'if (window.__jeFrpcRealFetch) { window.fetch = window.__jeFrpcRealFetch; window.__jeFrpcRealFetch = null; }' +
    'window.__jeFrpcStubOn = false; return typeof window.fetch === "function";'
  );
  assertEq(v, true, '页内 /api/frp/status 桩没收干净（window.fetch 没还原）');
}

// 顶栏 frp 徽标的现场：类名 / 可见文案 / title / 以及「文字 vs 底色」的 WCAG 对比度。
// 对比度在页内现算（相对亮度那套公式）：「深色浅色都读得清」只有真 CSS 说了算，Node 侧猜不出来。
async function frpBadgeState() {
  const body = [
    'const b = document.querySelector("#frpStatus");',
    'if (!b) return null;',
    'const cs = getComputedStyle(b);',
    'const lum = function (c) {',
    '  const m = /rgba?\\(([^)]+)\\)/.exec(String(c));',
    '  if (!m) return null;',
    '  const p = m[1].split(/[ ,]+/).map(function (x) { return parseFloat(x); });',
    '  const lin = p.slice(0, 3).map(function (v) { v = v / 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); });',
    '  return 0.2126 * lin[0] + 0.7152 * lin[1] + 0.0722 * lin[2];',
    '};',
    'const lt = lum(cs.color), lb = lum(cs.backgroundColor);',
    'const r = b.getBoundingClientRect();',
    'return { hidden: b.hidden, cls: b.className, text: b.textContent, title: b.title,',
    '  color: cs.color, bg: cs.backgroundColor, hasRiskSpan: !!b.querySelector(".frp-risk"),',
    '  contrast: (lt === null || lb === null) ? -1 : Number(((Math.max(lt, lb) + 0.05) / (Math.min(lt, lb) + 0.05)).toFixed(2)),',
    '  w: Math.round(r.width), h: Math.round(r.height),',
    '  theme: document.documentElement.getAttribute("data-theme") };'
  ].join(' ');
  return js(body);
}

// 走真实的 #theme 下拉切主题（不是直接改属性），并等 data-theme 落地。
async function switchTheme(mode) {
  await js(
    'const t = document.querySelector("#theme"); t.value = ' + JSON.stringify(mode) + ';' +
    "t.dispatchEvent(new Event('change', { bubbles: true })); return t.value;"
  );
  await jsWait(
    'return document.documentElement.getAttribute("data-theme") === ' + JSON.stringify(mode) + ';',
    5000, 'data-theme 切成 ' + mode
  );
}

// ---------------- 用例 21 / 22 / 23 的现成工具 ----------------
// 「别处改过稿件」最真实的模拟就是绕过接口直接改盘上的文件（Obsidian 干的正是这件事）。
// 断言那头也一样：结果对不对，看的是盘上那一份字节，不是接口回没回 200。
function docAbs(rel) { return path.join(docsDir, String(rel).split('/').join(path.sep)); }
function readDocFile(rel) { return fs.readFileSync(docAbs(rel), 'utf8'); }
function writeDocFile(rel, text) { fs.writeFileSync(docAbs(rel), text, 'utf8'); return text; }

// 页内改 #source 的正文：走真实 input 事件，markDirty 才会把标题栏打成「path *」。
// 内容在 Node 侧算好再整份塞进去，盘上比对时拿同一个字符串比，不靠「大概包含」。
async function setSourceText(text) {
  const got = await js(
    "const ta = document.querySelector('#source');" +
    "ta.value = " + JSON.stringify(text) + ";" +
    "ta.dispatchEvent(new Event('input', { bubbles: true }));" +
    "return ta.value;"
  );
  assertEq(got, text, '页内 #source 没吃下这段正文');
  return got;
}

// loadDocAndWait：走真实「下拉 + 加载」按钮，并且等 loadFile 真的走到底。
// 为什么不能只信现成的 loadDocViaUI：它等的是 #docTitle 变成目标路径，而 loadFile 在**中段**
// 就把 title 写上了（正文与标注还在路上）。如果当前显示的本来就是同一篇稿件，那条等待会当场返回，
// 于是接下来写进 #source 的正文会被还没结束的 loadFile 顶回去（用例 21 第一次就是这么红的）。
// 真正的收尾标志是 loadFile 最后那次 setStatus：「已加载 N 条标注」。
async function loadDocAndWait(rel, timeoutMs) {
  await startStatusRecorder();
  await loadDocViaUI(rel);
  await waitStatusMatch(/^已加载 \d+ 条标注$/, timeoutMs || 12000,
    'loadFile 走完一遍（状态栏出现「已加载 N 条标注」）');
}

// 在状态栏变更记录里等一条**匹配正则**的文案（用例 21/22/23 的「已覆盖保存 N 字节」这类
// 带数字的文案没法前缀匹配；setStatus 又会被后面几次调用顶掉，只能看记录）。
async function waitStatusMatch(re, timeoutMs, label) {
  const limit = timeoutMs || 8000;
  const deadline = Date.now() + limit;
  let last = null;
  while (Date.now() < deadline) {
    last = await statusLog();
    const hit = (last || []).filter(function (s) { return re.test(String(s)); });
    if (hit.length) return hit[hit.length - 1];
    await sleep(100);
  }
  throw new Error('等待状态栏匹配 ' + re + ' 超时（' + limit + 'ms）：' + (label || '') +
    ' —— 实际变更记录 ' + clip(fmt(last), 400));
}

// 读弹窗上几处可见文案（标题 / 主按钮 / 取消 / 正文里的按钮 / 正文说明）。
async function modalTexts(extraSelectors) {
  const wanted = extraSelectors || {};
  const lines = [
    'const root = document.querySelector("#modalRoot");',
    'if (!root || !root.querySelector(".modal")) return null;',
    'const q = function (sel) { const el = root.querySelector(sel); return el ? el.textContent.trim() : null; };',
    'const out = {',
    '  head: q(".modal-head span"),',
    '  ok: q(".modal-ok"),',
    '  cancel: q(".modal-cancel"),',
    '  body: q(".modal-body").replace(/\\s+/g, " "),',
    '  modalClass: root.querySelector(".modal").className',
    '};'
  ];
  for (const key of Object.keys(wanted)) {
    lines.push('out[' + JSON.stringify(key) + '] = q(' + JSON.stringify(wanted[key]) + ');');
  }
  lines.push('return out;');
  return js(lines.join(' '));
}

// 给 <input type=file> 塞一个磁盘上的真文件（CDP 的 DOM.setFileInputFiles）。
// 这是「用户在文件选择框里挑了这份文件」唯一的非骗人做法：文件内容真从盘上读进来，
// 上传请求的 multipart 也就是真的。顺手补一次 change（CDP 不保证派发），
// 前端的联动说明行（#upHash）就是挂在 change 上的。
async function setFileInput(selector, absPaths) {
  await page.send('DOM.enable');
  const doc = await page.send('DOM.getDocument', { depth: -1 });
  const q = await page.send('DOM.querySelector', {
    nodeId: (doc.root && doc.root.nodeId) || 1, selector: selector
  });
  if (!q || !q.nodeId) throw new Error('DOM.querySelector 找不到 ' + selector + '（弹窗没打开？）');
  await page.send('DOM.setFileInputFiles', { nodeId: q.nodeId, files: absPaths });
  const probe = await js(
    'const f = document.querySelector(' + JSON.stringify(selector) + ');' +
    "f.dispatchEvent(new Event('change', { bubbles: true }));" +
    'return { n: f.files.length, name: f.files[0] ? f.files[0].name : "", size: f.files[0] ? f.files[0].size : -1 };'
  );
  assertEq(probe.n, absPaths.length, selector + ' 上没有收到文件（DOM.setFileInputFiles 没生效？）');
  return probe;
}

// 剪贴板授权：复制 diff 走 navigator.clipboard.writeText，无头浏览器默认不给 permission。
// grant 不接受这两个权限名时不判死，记进观察记录（那时前端会退到 execCommand 那条路）。
async function grantClipboard() {
  if (!browser) {
    observations.push('没有 browser 端点，跳过剪贴板授权');
    return false;
  }
  try {
    await browser.send('Browser.grantPermissions', {
      origin: 'http://127.0.0.1:' + appPort,
      permissions: ['clipboard-read', 'clipboard-write']
    });
    return true;
  } catch (e) {
    observations.push('Browser.grantPermissions 不接受剪贴板权限（复制 diff 走前端退路）：' + e.message);
    return false;
  }
}

// 真实鼠标点一下（Input.dispatchMouseEvent）：给需要「用户激活」的动作用（写剪贴板）。
async function trustedClick(selector) {
  const box = await js(
    'const el = document.querySelector(' + JSON.stringify(selector) + ');' +
    'if (!el) throw new Error(' + JSON.stringify('没有元素 ' + selector) + ');' +
    'el.scrollIntoView({ block: "center", inline: "center" });' +
    'const r = el.getBoundingClientRect();' +
    'return { x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2),' +
    ' w: Math.round(r.width), h: Math.round(r.height) };'
  );
  assert(box.w > 0 && box.h > 0, selector + ' 在屏幕上没有尺寸：' + fmt(box));
  await page.send('Input.dispatchMouseEvent', {
    type: 'mousePressed', x: box.x, y: box.y, button: 'left', buttons: 1, clickCount: 1
  });
  await page.send('Input.dispatchMouseEvent', {
    type: 'mouseReleased', x: box.x, y: box.y, button: 'left', buttons: 1, clickCount: 1
  });
  return box;
}

// 页内现算「某元素的文字色 vs 底色」的 WCAG 对比度（与用例 19 那套同一算法）。
async function contrastOf(selector) {
  const body = [
    'const el = document.querySelector(' + JSON.stringify(selector) + ');',
    'if (!el) return null;',
    'const cs = getComputedStyle(el);',
    'const lum = function (c) {',
    '  const m = /rgba?\\(([^)]+)\\)/.exec(String(c));',
    '  if (!m) return null;',
    '  const p = m[1].split(/[ ,]+/).map(function (x) { return parseFloat(x); });',
    '  const lin = p.slice(0, 3).map(function (v) { v = v / 255; return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4); });',
    '  return 0.2126 * lin[0] + 0.7152 * lin[1] + 0.0722 * lin[2];',
    '};',
    'const lt = lum(cs.color), lb = lum(cs.backgroundColor);',
    'return { color: cs.color, bg: cs.backgroundColor,',
    '  contrast: (lt === null || lb === null) ? -1 : Number(((Math.max(lt, lb) + 0.05) / (Math.min(lt, lb) + 0.05)).toFixed(2)) };'
  ].join(' ');
  return js(body);
}

testCase(19, 'frp 徽标的鉴权缺口警示：隧道已连 + 未启用登录 → 顶栏出现「/api/* 任何人可读可写」警示态（深浅主题都可读、点进去有修法），登录恢复后自动收起', async function () {
  const before = await frpBadgeState();
  assert(before, '#frpStatus 不存在（index.html 顶栏被改了？）');
  assertEq(before.hidden, true, '这条用例开始时顶栏不该有 frp 徽标（被测服务没配 -frpc-config）');
  const themeBefore = await js('return document.querySelector("#theme").value;');

  // 一份「隧道已经连上」的 frpc 快照（形状照 /api/frp/status 的契约，字段一个不少）。
  const running = {
    enabled: true, phase: 'connected', note: '已连上 frps', guard: 'signals-only',
    configPath: 'C:\\fake\\frpc.toml', binPath: 'C:\\fake\\frpc.exe', running: true, pid: 4242,
    connected: true, runID: 'e2e-fake-run-id', proxies: ['je-web'], readyProxies: ['je-web'],
    uptimeSeconds: 123, recentLog: ['[I] login to server success', '[I] [je-web] start proxy success']
  };

  // 1) unprotected=true + 已连上 → 徽标进警示态。app.js 每 6 秒轮一次，所以这里等的是真轮询。
  await setFrpcStatusStub({ ok: true, unprotected: true, frpc: running });
  const shot = await jsWait([
    'const b = document.querySelector("#frpStatus");',
    'if (!b || b.hidden || !/隧道已开但未启用登录/.test(b.textContent)) return null;',
    'return { cls: b.className, text: b.textContent.replace(/\\s+/g, " "), title: b.title };'
  ].join(' '), 15000, 'frp 徽标上出现「隧道已开但未启用登录」（等一次 6 秒轮询）');
  assert(/(^|\s)risk(\s|$)/.test(shot.cls), '徽标没进警示态（class 里该有 risk）：' + shot.cls);
  assert(/frp-status/.test(shot.cls), '警示态也还得是那个 frp 徽标：' + shot.cls);
  assert(/ok(\s|$)/.test(shot.cls), '已连上的底色档位还在（ok 与 risk 叠加）：' + shot.cls);
  assert(/frp 已连通 · 1 条代理/.test(shot.text), '原有文案被顶掉了：' + shot.text);
  assert(/隧道已开但未启用登录：\/api\/\* 任何人可读可写/.test(shot.text), '警示文案要点不全：' + shot.text);
  assert(/⚠/.test(shot.text), '警示文案前面该有个 ⚠ 才够显眼：' + shot.text);
  // title 里给修法：两组开关名都要出现；口令内容一律不许出现在界面属性里
  assert(/修法/.test(shot.title), 'title 里没有「修法」：' + shot.title);
  for (const kw of ['-login', '-password', 'JUST_EDIT_LOGIN_USER', 'JUST_EDIT_LOGIN_PASS']) {
    assert(shot.title.indexOf(kw) >= 0, 'title 的修法里缺 ' + kw + '：' + shot.title);
  }
  for (const secret of [LOGIN_PASS, LOGIN_PASS2, LOGIN_WRONG_PASS, activePass]) {
    assert(shot.title.indexOf(secret) < 0, '徽标 title 泄漏了口令：' + shot.title);
  }
  const risky = await frpBadgeState();
  assert(risky.hasRiskSpan, '警示文案没包在 .frp-risk 里（CSS 无从下手）：' + fmt(risky.cls));
  assert(risky.w > 0 && risky.h >= 16, '警示徽标在屏幕上没有实际尺寸：' + fmt(risky));

  // 2) 深色 / 浅色两套主题下都必须在 DOM 里、都读得清（对比度 ≥ 4.5:1）。
  const perTheme = {};
  for (const mode of ['dark', 'light']) {
    await switchTheme(mode);
    const s = await frpBadgeState();
    assert(s && !s.hidden, mode + ' 主题下 frp 徽标不在 DOM 里：' + fmt(s));
    assertEq(s.theme, mode, '主题没真的切过去');
    assert(/(^|\s)risk(\s|$)/.test(s.cls), mode + ' 主题下警示态丢了：' + s.cls);
    assert(/隧道已开但未启用登录/.test(s.text), mode + ' 主题下警示文案没了：' + s.text);
    assert(s.contrast >= 4.5, mode + ' 主题下警示文字对比度只有 ' + s.contrast +
      '（color=' + s.color + ' bg=' + s.bg + '），要求 ≥ 4.5:1');
    perTheme[mode] = { contrast: s.contrast, color: s.color, bg: s.bg };
  }

  // 3) 点徽标进详情：警示与修法在弹窗里也得看得见（顺带验了点击 → refreshFrpc 这条路）。
  await js('document.querySelector("#frpStatus").click(); return true;');
  const modal = await jsWait([
    'const m = document.querySelector("#modalRoot .modal");',
    'if (!m || !/安全提示/.test(m.textContent) || !/任何人可读可写/.test(m.textContent)) return null;',
    'return { text: m.textContent.replace(/\\s+/g, " ").slice(0, 300), title: (m.querySelector(".modal-head span") || {}).textContent || "" };'
  ].join(' '), 8000, 'frp 详情弹窗里也有「安全提示：…任何人可读可写」');
  assertEq(modal.title, 'frp 隧道状态', '点徽标打开的不是 frp 详情弹窗：' + modal.title);
  for (const kw of ['-login', 'JUST_EDIT_LOGIN_USER', 'JUST_EDIT_LOGIN_PASS']) {
    assert(modal.text.indexOf(kw) >= 0, '弹窗里的修法缺 ' + kw + '：' + modal.text);
  }
  await js('document.querySelector("#modalRoot .modal-ok").click(); return true;');
  await jsWait('return !document.querySelector("#modalRoot .modal");', 5000, 'frp 详情弹窗已关闭');

  // 4) 登录恢复（unprotected=false）→ 警示必须自动收起，徽标退回普通「已连通」态。
  await setFrpcStatusStub({ ok: true, unprotected: false, frpc: running });
  const calm = await jsWait([
    'const b = document.querySelector("#frpStatus");',
    'if (!b || b.hidden || /(^|\\s)risk(\\s|$)/.test(b.className) || /隧道已开但未启用登录/.test(b.textContent)) return null;',
    'return { cls: b.className, text: b.textContent.replace(/\\s+/g, " "), title: b.title };'
  ].join(' '), 15000, 'unprotected=false 之后警示收起（只剩普通 frp 徽标）');
  assert(/frp 已连通/.test(calm.text), '普通态的文案也丢了：' + calm.text);
  assert(calm.title.indexOf('任何人可读可写') < 0, 'title 里的警示没收回去：' + calm.title);

  // 5) 老服务器形状：响应里根本没有 unprotected 字段 → 按本地登录状态判断。
  //    这一整套 e2e 都开着登录（state.authRequired=true），所以绝不该误报成裸奔。
  await setFrpcStatusStub({ ok: true, frpc: running });
  const legacy = await jsWait([
    'const b = document.querySelector("#frpStatus");',
    'if (!b || b.hidden || /(^|\\s)risk(\\s|$)/.test(b.className)) return null;',
    'return { cls: b.className, text: b.textContent.replace(/\\s+/g, " ") };'
  ].join(' '), 15000, '没有 unprotected 字段时按本地登录状态判断，不该进警示态');
  assert(/frp 已连通/.test(legacy.text), '老服务器形状下徽标文案不对：' + legacy.text);

  // 6) 撤桩：回到被测服务的真实形状（没配 frpc → 徽标整条收起）。
  await clearFrpcStatusStub();
  await jsWait('const b = document.querySelector("#frpStatus"); return !!b && b.hidden;', 15000,
    '撤掉桩之后徽标回到 hidden（真实服务没配 -frpc-config）');
  if (themeBefore !== 'dark' && themeBefore !== 'light') await switchTheme(themeBefore);

  observations.push('frp 鉴权缺口警示跑通：unprotected=true 时徽标 class 带 risk、文案「隧道已开但未启用登录：/api/* 任何人可读可写」，' +
    '深色对比度 ' + perTheme.dark.contrast + '（bg ' + perTheme.dark.bg + '）、浅色 ' + perTheme.light.contrast +
    '（bg ' + perTheme.light.bg + '）；unprotected=false 与「字段缺失 + 已登录」两种情形都退回普通态；' +
    '详情弹窗里也给了 -login / -password 与两个环境变量的修法');
});

testCase(20, '全程零 console 错误 / 零未捕获异常', async function () {
  const bad = problems.filter(function (p) { return p.kind === 'exception'; });
  const logs = problems.filter(function (p) { return p.kind !== 'exception'; });
  assertEq(logs.length, 0, 'console error/warning 不为 0：' + clip(fmt(logs), 600));
  assertEq(bad.length, 0, '未捕获异常不为 0：' + clip(fmt(bad), 600));
});

// ---------------- 用例 21：稿件正文的并发水位（乐观锁） ----------------
// 被测事实：GET /api/file 带 X-Content-Hash，app.js 把它记成 state.contentHash；
// 保存经 If-Content-Hash 回带，对不上服务端 409（不写盘），前端把这一类 409 翻成
// 「稿件在别处被改过，已阻止覆盖」+ 一个三个出口的确认框。
// 每条断言都落在用户看得见 / 摸得着的东西上：状态栏文案、弹窗文案、盘上那一份字节、标题栏的星号。
testCase(21, '稿件正文水位：外面改过就 409 拦住（不写盘、三个出口各有结果），水位从保存响应里刷新且不回头 GET', async function () {
  const DOC = 'ch01.md';
  await loadDocAndWait(DOC);
  const loaded = readDocFile(DOC);
  assert(loaded.length > 200, '夹具正文太短，比不出「谁把谁盖了」：' + loaded.length);
  const localA = loaded + '\n\n## 编辑器里这一笔 e21-local-A\n\n这一段绝不该被写进盘上。\n';
  const externalA = loaded + '\n\n## 外面改的这一笔 e21-external-A\n\n这一段是「Obsidian」写的。\n';

  // ---- 1) 本地改一笔 → Node 侧直接改盘（= 别处改过）→ 页内点保存：被拦下，且一个字没写 ----
  await setSourceText(localA);
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === " + JSON.stringify(DOC + ' *') + ';',
    4000, '改动后 #docTitle 带上未保存星号'
  );
  writeDocFile(DOC, externalA);

  await startStatusRecorder();
  await js("document.querySelector('#btnSave').click(); return true;");
  const blocked = await waitStatusMatch(/^稿件在别处被改过，已阻止覆盖$/, 10000, '点保存之后状态栏该说明被水位拦下');
  assertEq(await js("return document.querySelector('#status').textContent.trim();"), blocked,
    '状态栏最后停着的不是那句水位提示');
  await jsWait("return !!document.querySelector('#modalRoot .modal');", 6000, '稿件冲突确认框出现');
  const dlg = await modalTexts({ overwrite: '#mcOverwrite' });
  assert(dlg, '状态栏已经说了被拦下，弹窗却不在：#modalRoot 里没有任何 .modal');
  assertEq(dlg.head, '稿件在别处被改过', '确认框标题不对');
  assertEq(dlg.ok, '载入服务器版本', '确认框主按钮（默认那一个）文案不对');
  assertEq(dlg.cancel, '取消', '确认框「取消」文案不对');
  assertEq(dlg.overwrite, '仍要覆盖（顶掉服务器那版）', '正文里那颗「仍要覆盖」文案不对');
  assert(dlg.body.indexOf('没有写盘') >= 0, '确认框正文该明说这次没写盘：' + clip(dlg.body, 300));
  assertSameText(readDocFile(DOC), externalA, '被 409 拦下的保存动了盘：盘上应还是外面写的那一份');
  // 撞车本身也不该碰编辑器：先把内容拍下来，等点完「取消」再比一次，
  // 才知道「内容变了」到底发生在 409 那一刻还是发生在关掉弹窗那一步。
  const atConflict = await js(
    "return { source: document.querySelector('#source').value," +
    " title: document.querySelector('#docTitle').textContent.trim() };"
  );
  assertSameText(atConflict.source, localA, '409 那一刻编辑器内容就该原样留着');
  assertEq(atConflict.title, DOC + ' *', '409 那一刻标题栏仍应带着未保存星号');

  // ---- 2) 取消：编辑器内容一字不动，标题上那颗 * 也还在（= 仍是未保存） ----
  await js("document.querySelector('#modalRoot .modal-cancel').click(); return true;");
  await jsWait("return document.querySelector('#modalRoot').innerHTML === '';", 4000, '点「取消」之后弹窗整块清空');
  const kept = await js(
    "return { source: document.querySelector('#source').value," +
    " title: document.querySelector('#docTitle').textContent.trim() };"
  );
  assertSameText(kept.source, localA, '「取消」之后编辑器里的内容不该被动');
  assertEq(kept.title, DOC + ' *', '「取消」之后标题栏仍应带着未保存星号');
  assertSameText(readDocFile(DOC), externalA, '「取消」这一路不该写盘');

  // ---- 3) 仍要覆盖：不带水位重发一次，盘上换成编辑器那一份，星号收回 ----
  await js("document.querySelector('#btnSave').click(); return true;"); // 本地水位还是过期那份 → 再次 409
  await jsWait("return !!document.querySelector('#mcOverwrite');", 8000, '第二次 409 的确认框（带「仍要覆盖」）');
  await startStatusRecorder();
  await js("document.querySelector('#mcOverwrite').click(); return true;");
  const overwritten = await waitStatusMatch(/^已覆盖保存 \d+ 字节$/, 12000, '「仍要覆盖」之后的状态栏');
  assertSameText(readDocFile(DOC), localA, '「仍要覆盖」之后盘上该换成编辑器里那一份');
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === " + JSON.stringify(DOC) + ';',
    6000, '覆盖保存之后标题栏不该再带星号'
  );
  const afterOver = await js("return document.querySelector('#status').textContent.trim();");
  assertEq(afterOver, overwritten, '覆盖保存之后，状态栏最后停着的文案该还是那句「已覆盖保存 …」');

  // ---- 4) 载入服务器版本：先 confirm；这次点「取消」→ 本地改动保住、盘上不动 ----
  const localB = localA + '\n\n## 编辑器里又写了一笔 e21-local-B\n';
  const externalB = localA + '\n\n## 外面又改的一笔 e21-external-B\n';
  await setSourceText(localB);
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === " + JSON.stringify(DOC + ' *') + ';',
    4000, '改动后 #docTitle 带上未保存星号'
  );
  writeDocFile(DOC, externalB);
  await js("document.querySelector('#btnSave').click(); return true;");
  await jsWait("return !!document.querySelector('#mcOverwrite');", 8000, '第三次 409 的确认框');
  // 走 confirm 这条路的前提是「编辑器里确实有未保存改动」：先钉住那颗星号还在，
  // 再钉住原生 confirm 真的弹出来了（弹没弹，Node 侧从 Page.javascriptDialogOpening 记账里看得见）。
  const tBeforeOk = await js("return document.querySelector('#docTitle').textContent.trim();");
  assertEq(tBeforeOk, DOC + ' *', '点「载入服务器版本」之前标题栏该还带着未保存星号（没有星号就不会弹 confirm）');
  const dialogsBefore = dialogLog.length;
  planDialog({ accept: false }); // 原生 confirm：未保存改动会被丢掉 → 这一轮选「取消」
  await startStatusRecorder();
  await js("document.querySelector('#modalRoot .modal-ok').click(); return true;");
  const dialogDeadline = Date.now() + 8000;
  while (dialogLog.length === dialogsBefore && Date.now() < dialogDeadline) await sleep(100);
  assert(dialogLog.length > dialogsBefore,
    '点「载入服务器版本」时该弹一次原生 confirm「编辑器里有未保存的改动，载入服务器版本会丢掉它们，继续？」，' +
    '但整个跑到现在没看到新的原生对话框；最后一次记录 ' + clip(fmt(dialogLog.slice(-2)), 300));
  const kept2 = await waitStatusMatch(/^已保留本地未保存的改动/, 10000, 'confirm 里选「取消」之后状态栏该说没丢');
  assertEq(kept2, '已保留本地未保存的改动（' + DOC + '）', 'confirm 取消后的状态栏文案不对');
  const kept3 = await js(
    "return { source: document.querySelector('#source').value," +
    " title: document.querySelector('#docTitle').textContent.trim() };"
  );
  assertSameText(kept3.source, localB, 'confirm 里选「取消」之后编辑器内容不该被服务器版本顶掉');
  assertEq(kept3.title, DOC + ' *', 'confirm 里选「取消」之后仍应带着未保存星号');
  assertSameText(readDocFile(DOC), externalB, 'confirm 里选「取消」既不该写盘也不该改盘');

  // ---- 4b) 同一处再撞一次，这次 confirm 选「继续」→ 编辑器换成服务器那版 ----
  await js("document.querySelector('#btnSave').click(); return true;");
  await jsWait("return !!document.querySelector('#mcOverwrite');", 8000, '第四次 409 的确认框');
  const tBeforeOk2 = await js("return document.querySelector('#docTitle').textContent.trim();");
  assertEq(tBeforeOk2, DOC + ' *', 'confirm 选「取消」之后本地改动仍在，标题上的星号不该收');
  const dialogsBefore2 = dialogLog.length;
  planDialog({ accept: true });
  await startStatusRecorder();
  await js("document.querySelector('#modalRoot .modal-ok').click(); return true;");
  const dialogDeadline2 = Date.now() + 8000;
  while (dialogLog.length === dialogsBefore2 && Date.now() < dialogDeadline2) await sleep(100);
  assert(dialogLog.length > dialogsBefore2, '这一轮同样该先问一句 confirm（编辑器里还是有未保存改动）');
  await jsWait(
    "return document.querySelector('#source').value === " + JSON.stringify(externalB) + ';',
    12000, '编辑器内容换成服务器那一份'
  );
  const reloaded = await waitStatusMatch(/^已加载 \d+ 条标注$/, 12000, '载入服务器版本之后状态栏');
  await jsWait(
    "return document.querySelector('#docTitle').textContent.trim() === " + JSON.stringify(DOC) + ';',
    6000, '载入服务器版本之后不该再带未保存星号'
  );
  assertSameText(readDocFile(DOC), externalB, '「载入服务器版本」只是读，不该动盘');

  // ---- 5) 水位是从保存响应里的 contentHash 刷新的：连点两次保存，第二次不该 409，
  //        而且这一整轮一次 GET /api/file 都不许多发 ----
  await startRequestHeaderProbe();
  await startStatusRecorder();
  const localC = externalB + '\n\n## 存一次 e21-save-C\n';
  const localD = localC + '\n\n## 再存一次 e21-save-D\n';
  await setSourceText(localC);
  await js("document.querySelector('#btnSave').click(); return true;");
  const saved1 = await waitStatusMatch(/^已保存 \d+ 字节$/, 12000, '第一次保存');
  await startStatusRecorder(); // 各清一次：否则第二次会在同一条记录里撞上第一次那句「已保存 …」
  await setSourceText(localD);
  await js("document.querySelector('#btnSave').click(); return true;");
  const saved2 = await waitStatusMatch(/^已保存 \d+ 字节$/, 12000, '第二次保存（水位该从上一次响应里刷新，不该再撞 409）');
  assertEq(await js("return document.querySelector('#modalRoot').innerHTML;"), '',
    '第二次保存不该再弹冲突确认框（水位没从响应里刷新？）');
  await waitNetSettled('/api/file?path=' + DOC, 2, 10000);
  const fileReqs = netRequestsLike('/api/file?path=' + DOC);
  const gets = fileReqs.filter(function (r) { return r.method === 'GET'; });
  const posts = fileReqs.filter(function (r) { return r.method === 'POST'; });
  assertEq(gets.length, 0, '保存之后不该为了拿水位回头 GET /api/file：' + fmt(gets.map(function (r) { return r.url; })));
  assertEq(posts.length, 2, '这两次保存应各发一条 POST /api/file：' + fmt(posts.map(function (r) { return r.status; })));
  assert(posts.every(function (r) { return r.status === 200; }), '两条保存请求里出现了非 200：' + fmt(posts));
  assertSameText(readDocFile(DOC), localD, '第二次保存没把编辑器内容写进盘上');
  await stopRequestHeaderProbe();

  observations.push('稿件正文水位跑通：外部改盘后点保存 →「' + blocked + '」+ 确认框三个出口（' +
    dlg.ok + ' / ' + dlg.overwrite + ' / ' + dlg.cancel + '），被拦下的两次一个字没写进盘上；' +
    '「仍要覆盖」→「' + overwritten + '」且盘上换成编辑器那份；confirm 选「取消」→「' + kept2 + '」（本地那份还在、星号还在），' +
    '选「继续」→ 编辑器换成服务器那份 +「' + reloaded + '」；两次连点保存 →「' + saved1 + '」「' + saved2 +
    '」，这一轮 GET /api/file ' + gets.length + ' 次、POST ' + posts.length + ' 次');
});

// ---------------- 用例 22：上传带水位 ----------------
// 被测事实：上传弹窗在「勾了覆盖 + 目标就是当前打开的稿件 + 本地记到了水位」三条同时成立时
// 带上 ifContentHash；服务端两类 409（没勾覆盖 / 水位过期）在前端必须是两句不同的话。
testCase(22, '上传带水位：说明行跟着目标走；水位过期就拦住不覆盖、没勾覆盖是另一句；上传成功后保存不再 409', async function () {
  const DOC = 'ch01.md';
  const NOTE_NO_OVERWRITE = '没勾「覆盖」：目标位置上已有同名文件时服务器会拒绝这次上传，不会动它。';
  const NOTE_WATERMARK = '目标是当前打开的稿件，会带上它的内容水位：服务器上的正文已经变过时，这次上传会被拦下，不会覆盖。';
  const NOTE_OTHER_TARGET = '不是当前打开的那篇稿件';

  await loadDocAndWait(DOC);
  const diskAtOpen = readDocFile(DOC);

  // 上传源文件放在稿件根目录之外（tmpRoot 下），免得 /api/files 里冒出一份不该有的稿件。
  const srcDir = path.join(tmpRoot, 'upload-src');
  fs.mkdirSync(srcDir, { recursive: true });
  const srcFile = path.join(srcDir, DOC); // 与当前打开的稿件同名
  const UP = '# 上传进来的那一份 e22\n\n这份正文由端到端测试通过 #upFile 挑进来，内容与盘上那一份一眼不同，好看出谁赢了。\n';
  fs.writeFileSync(srcFile, UP, 'utf8');
  const OTHER_NAME = 'zz-e22-other-name.md'; // 与当前稿件不同名的一份（只用来验说明行，从不上传）
  const srcFileOther = path.join(srcDir, OTHER_NAME);
  fs.writeFileSync(srcFileOther, '# 另一份稿件 e22\n\n这份只是拿来验「目标不是当前稿件」那一句说明，不会真上传上去。\n', 'utf8');

  const openUploadModal = async function (stepLabel) {
    await js("document.querySelector('#ddFile').click();" +
      "document.querySelector('#ddFileMenu button[data-act=\"upload\"]').click(); return true;");
    await jsWait(
      "return !!document.querySelector('#upFile') && !!document.querySelector('#upOver') &&" +
      " !!document.querySelector('#upHash') && !!document.querySelector('#upMsg');",
      6000, stepLabel + '：上传弹窗四件套齐全（#upFile / #upOver / #upHash / #upMsg）'
    );
  };
  const setField = async function (sel, value) {
    await js('const el = document.querySelector(' + JSON.stringify(sel) + ');' +
      'el.value = ' + JSON.stringify(value) + ';' +
      "el.dispatchEvent(new Event('input', { bubbles: true }));" +
      "el.dispatchEvent(new Event('change', { bubbles: true })); return el.value;");
  };
  const setChecked = async function (sel, on) {
    await js('const el = document.querySelector(' + JSON.stringify(sel) + ');' +
      'el.checked = ' + (on ? 'true' : 'false') + ';' +
      "el.dispatchEvent(new Event('change', { bubbles: true })); return el.checked;");
  };
  const noteText = async function () {
    return js("return document.querySelector('#upHash').textContent.trim();");
  };

  // ---- 1) 说明行：算不出目标时不说话；挑了文件就必须说话，且与发请求那一路同一个 target ----
  // 弹窗刚开、什么也没挑、「目标子目录 / 另存文件名」都留空 → 目标算不出来，说明行就该空着
  // （不许瞎猜一个目标吓唬用户）。
  await openUploadModal('第一次打开');
  const picked0 = await js(
    "return { over: document.querySelector('#upOver').checked, rename: document.querySelector('#upRename').value," +
    " dir: document.querySelector('#upDir').value, files: document.querySelector('#upFile').files.length };"
  );
  assertEq(picked0.over, false, '「同名文件存在时覆盖」默认不该勾着');
  assertEq(picked0.files, 0, '弹窗刚开时文件框该是空的');
  assertEq(await noteText(), '', '什么都没挑、两个字段也留空时，说明行不该瞎说话');

  // 自然形状（这才是用户实际会走的那条路）：只挑一份与当前稿件同名的文件，
  // 「目标子目录 / 另存文件名」一概留空。以前这一路说明行是空的（syncUploadHashNote 拿空串算目标），
  // 现在钉住：说明行必须说话，并且说的就是发请求那一路真正会用的那个目标。
  const f = await setFileInput('#upFile', [srcFile]);
  assertEq(f.name, DOC, 'DOM.setFileInputFiles 挑进来的文件名不对：' + fmt(f));
  assert(f.size > 20, '挑进来的文件太小：' + fmt(f));
  const blankFields = await js(
    "return { rename: document.querySelector('#upRename').value, dir: document.querySelector('#upDir').value };"
  );
  assertEq(blankFields.rename + '|' + blankFields.dir, '|', '这一段钉的就是「两个字段都留空」的自然形状');
  const noteBlank = await noteText();
  assert(noteBlank !== '', '只挑了同名文件、两个字段留空时说明行必须说话：' + fmt(noteBlank));
  assertEq(noteBlank, NOTE_NO_OVERWRITE, '同一形状下没勾覆盖，说明行该是「服务器会拒绝这次上传」那句');
  await setChecked('#upOver', true);
  assertEq(await noteText(), NOTE_WATERMARK, '同一形状下勾上覆盖，说明行该换成「会带上它的内容水位」那句');

  // 换成一份与当前稿件**不同名**的文件（两个字段照旧留空）→ 说明行必须点名那个新目标
  const fOther = await setFileInput('#upFile', [srcFileOther]);
  assertEq(fOther.name, OTHER_NAME, '挑第二份（不同名的）文件失败：' + fmt(fOther));
  const noteOther = await noteText();
  assertEq(noteOther, '目标是 ' + OTHER_NAME + '：它不是当前打开的那篇稿件，本地没有它的内容水位，' +
    '这次覆盖会直接写（不带比对）。', '目标是别的稿件时说明行不对：' + fmt(noteOther));
  assert(noteOther.indexOf(NOTE_OTHER_TARGET) >= 0, '说明行里要有「不是当前打开的那篇稿件」这句实话：' + fmt(noteOther));
  await setChecked('#upOver', false);
  assertEq(await noteText(), NOTE_NO_OVERWRITE, '同一个目标下把覆盖取消掉，说明行必须换成另一句（两种 409 才不会被互相接管）');
  await setChecked('#upOver', true);

  // 「另存文件名」填了就赢过挑中的文件名（发请求那一路也是 rename || 文件名 这个口径）
  await setField('#upRename', 'zz-e22-renamed.md');
  const noteRenamed = await noteText();
  assert(noteRenamed.indexOf('zz-e22-renamed.md') >= 0,
    '填了「另存文件名」之后说明行要点名那个改名后的目标：' + fmt(noteRenamed));
  assert(noteRenamed.indexOf(OTHER_NAME) < 0, '改名赢过挑中的文件名，别把两个名字混在一句里：' + fmt(noteRenamed));
  await setField('#upRename', ''); // 清空，回到自然形状
  await setFileInput('#upFile', [srcFile]); // 换回同名那份（后面几步都在它上面跑）
  assertEq(await noteText(), NOTE_WATERMARK, '换回同名文件、两个字段留空之后，说明行该仍是水位那句');

  // ---- 2) 外面先把盘改掉（本地水位过期）→ 上传被拦下，且不动盘 ----
  const external = diskAtOpen + '\n\n外面在 Obsidian 里补的一笔 e22-external\n';
  writeDocFile(DOC, external);
  await startRequestHeaderProbe();
  await startStatusRecorder();
  await js("document.querySelector('#modalRoot .modal-ok').click(); return true;");
  const upBlocked = await waitStatusMatch(/^稿件在别处被改过，已阻止覆盖$/, 12000, '上传撞水位之后的状态栏');
  const upMsg1 = await js("return document.querySelector('#upMsg').textContent;");
  assert(upMsg1.indexOf('已阻止覆盖：') === 0, '#upMsg 该以「已阻止覆盖：」开头：' + clip(upMsg1, 300));
  assert(upMsg1.indexOf(DOC) >= 0, '#upMsg 里该点名是哪个文件被拦下：' + clip(upMsg1, 300));
  assert(upMsg1.indexOf('先在左侧加载它') >= 0, '#upMsg 里该给下一步：' + clip(upMsg1, 300));
  assertEq(await js("return !!document.querySelector('#upMsg');"), true, '上传被拦下时弹窗不该自己关掉');
  assertSameText(readDocFile(DOC), external, '被水位拦下的上传动了盘：盘上应还是外面写的那一份');
  const ups1 = await waitNetSettled('/api/upload', 1, 10000);
  assertEq(ups1.length, 1, '这次上传应当只发一条 /api/upload：' + fmt(ups1.map(function (r) { return r.status; })));
  assertEq(ups1[0].status, 409, '带过期水位的上传应被 409 拦下：' + fmt(ups1));

  // ---- 3) 不勾覆盖 + 同名 → 另一句 409（两种 409 没被互相接管） ----
  await setChecked('#upOver', false);
  assertEq(await noteText(), NOTE_NO_OVERWRITE, '把覆盖取消掉之后说明行要跟着换回去');
  await startStatusRecorder();
  await js("document.querySelector('#modalRoot .modal-ok').click(); return true;");
  const existsBlocked = await waitStatusMatch(/^上传被拦下：目标位置已有同名文件（没勾覆盖）$/, 12000, '没勾覆盖撞上同名文件的状态栏');
  const upMsg2 = await js("return document.querySelector('#upMsg').textContent;");
  assert(upMsg2.indexOf('同名文件存在时覆盖') >= 0, '#upMsg 里要说清勾哪一颗才允许盖：' + clip(upMsg2, 300));
  assert(upMsg2.indexOf('已阻止覆盖：') < 0, '「没勾覆盖」这条 409 不该被水位那句文案接管：' + clip(upMsg2, 300));
  assert(upMsg1.indexOf('没勾「同名文件存在时覆盖」') < 0, '反过来，水位那条也不该套用没勾覆盖的说法：' + clip(upMsg1, 300));
  assertSameText(readDocFile(DOC), external, '没勾覆盖被拦下时也不该动盘');
  const ups2 = await waitNetSettled('/api/upload', 2, 10000);
  assertEq(ups2.length, 2, '两次上传各一条 /api/upload：' + fmt(ups2.map(function (r) { return r.status; })));
  assertEq(ups2[1].status, 409, '没勾覆盖撞同名应回 409：' + fmt(ups2));

  // ---- 4) 重新加载稿件把水位刷新 → 上传成功（盘上换成上传那一份）→ 随后保存不再 409 ----
  await js("document.querySelector('#modalRoot .modal-cancel').click(); return true;");
  await jsWait("return document.querySelector('#modalRoot').innerHTML === '';", 4000, '关掉上传弹窗');
  await loadDocAndWait(DOC); // 本地水位 = 盘上这一份的哈希
  assertSameText(readDocFile(DOC), external, '重新加载稿件不该改盘');
  await openUploadModal('第二轮打开');
  await setFileInput('#upFile', [srcFile]); // 两个字段照旧留空：走的一直是自然形状
  await setChecked('#upOver', true);
  assertEq(await noteText(), NOTE_WATERMARK, '第二轮上传的说明行该是水位那句');
  const blank2 = await js(
    "return { rename: document.querySelector('#upRename').value, dir: document.querySelector('#upDir').value };"
  );
  assertEq(blank2.rename + '|' + blank2.dir, '|', '第二轮也没填「另存文件名 / 目标子目录」');
  await startStatusRecorder();
  await js("document.querySelector('#modalRoot .modal-ok').click(); return true;");
  const uploaded = await waitStatusMatch(/^已上传 ch01\.md$/, 15000, '上传成功的状态栏');
  assertEq(uploaded, '已上传 ' + DOC, '上传成功的文案该点名落到哪份稿件');
  assertSameText(readDocFile(DOC), UP, '上传成功后盘上该是挑进来的那一份');
  assertEq(await js("return document.querySelector('#modalRoot').innerHTML;"), '', '上传成功后弹窗应自动关掉');

  // 水位已由上传响应同步：编辑器里还是 external 那份，点保存应当正常落盘，不再吃 409
  await startStatusRecorder();
  await js("document.querySelector('#btnSave').click(); return true;");
  const afterUp = await waitStatusMatch(/^已保存 \d+ 字节$/, 15000, '上传之后紧接着保存');
  assertSameText(readDocFile(DOC), external, '上传之后的那次保存应把编辑器里那份写回盘上');
  assertEq(await js("return document.querySelector('#modalRoot').innerHTML;"), '',
    '上传之后紧接着保存不该弹冲突确认框（说明水位没从上传响应里刷新回来）');

  await stopRequestHeaderProbe();
  observations.push('上传带水位跑通：说明行在「只挑文件、目标子目录与另存文件名都留空」这个自然形状下就说话' +
    '（没勾覆盖 →「' + clip(NOTE_NO_OVERWRITE, 34) + '」；勾上覆盖 →「' + clip(NOTE_WATERMARK, 34) + '…」；' +
    '换不同名文件 → 点名 ' + OTHER_NAME + ' 并说「不是当前打开的那篇稿件」；填了另存文件名 → 目标跟着换成改名后那份）；' +
    '水位过期 →「' + upBlocked + '」+ #upMsg「已阻止覆盖：…」、盘上不动；' +
    '没勾覆盖 →「' + existsBlocked + '」+ #upMsg 另一句（两条 409 文案互不接管）、盘上也不动；' +
    '重新加载稿件后上传 →「' + uploaded + '」，紧接着点保存 →「' + afterUp + '」（水位已同步）');
});

// ---------------- 用例 23：Git 单文件 diff 面板 ----------------
// 夹具要临时 git init + 一次提交，收尾删 .git（稿件根本来就不是仓库，用例 17 也只碰了失败路径）。
// 表里三行都是这条用例自己造的：改过的 ch01.md、从没 add 过的新稿件、删掉的 unsafe.md。
testCase(23, 'Git 单文件 diff 面板：整行可点、上色与转义、口径切暂存区、复制、长行不撑破、没差异 / 未跟踪 / 读不到各有说法', async function () {
  const MOD = 'ch01.md';
  const NEW = 'zz-e23-untracked.md';
  const DEL = 'unsafe.md';
  const XSS_A = '<script>alert(1)</script>';
  const XSS_B = '<img src=x onerror=alert(1)>';
  const LONG_UNIT = 'e23-long-line 长行撑破布局测试 ';
  const longLine = LONG_UNIT.repeat(140); // 23 字符 × 140 = 3220 字符：一行足够宽，横向滚才装得下
  const themeBefore = await js("return document.querySelector('#theme').value;");

  // ---- 夹具：git init + 基线提交，然后造出三种状态 ----
  const repo = fixtures.gitInitRepo(docsDir);
  const committed = readDocFile(MOD);
  const lines = committed.split('\n');
  let victim = -1;
  for (let i = 0; i < lines.length; i++) {
    if (lines[i].trim() !== '' && lines[i].charAt(0) !== '#') { victim = i; break; }
  }
  assert(victim > 0, '夹具里找不到一段可改掉的正文，diff 造不出删除行：' + fmt(lines.slice(0, 4)));
  const xssLine = '这一行故意放载荷 ' + XSS_A + ' 与 ' + XSS_B + '，看面板会不会把它当标签执行';
  lines[victim] = xssLine; // 同一行换掉 → diff 里既有 - 也有 +
  const modified = lines.join('\n') + '\n' + longLine + '\n新增的一行 e23-added\n';
  writeDocFile(MOD, modified);
  writeDocFile(NEW, '# 从没 add 过的稿件 e23\n\n未跟踪文件在 git status 里是 ??，服务端要自己拼一份「全是新增」的 diff。\n');
  fs.rmSync(docAbs(DEL)); // 已跟踪但被删掉 → 状态 D，盘上已没有这个文件
  observations.push('用例 23 的 Git 夹具：临时 git init（分支 ' + repo.branch + '）+ 一次基线提交，改动 ' +
    MOD + '（含 XSS 载荷与 ' + longLine.length + ' 字符的长行）、新建 ' + NEW + '（未跟踪）、删掉 ' + DEL);

  const diffURL = function (rel, staged) {
    return appUrl() + 'api/git/diff?path=' + encodeURIComponent(rel) + (staged ? '&staged=1' : '');
  };
  const openStatusPanel = async function () {
    await js("document.querySelector('#ddGit').click();" +
      "document.querySelector('#ddGitMenu button[data-act=\"git-status\"]').click(); return true;");
    await jsWait("return !!document.querySelector('#modalRoot .git-status-table');", 10000,
      'Git 状态面板出现（含改动文件表）；不是仓库的话这里不会有表');
  };
  const closePanel = async function (expectOkText) {
    const btn = await js("var b = document.querySelector('#modalRoot .modal-ok'); return b ? b.textContent.trim() : '';");
    assertEq(btn, expectOkText, '弹窗右下角那颗按钮文案不对');
    await js("document.querySelector('#modalRoot .modal-ok').click(); return true;");
    await jsWait("return document.querySelector('#modalRoot').innerHTML === '';", 6000, '关闭之后 #modalRoot 该是空的');
  };

  // ---- 1) 状态表：三列表头 + 三行入口 ----
  await openStatusPanel();
  const head = await js(
    "return Array.prototype.slice.call(document.querySelectorAll('.git-status-table thead th'))" +
    ".map(function (t) { return t.textContent.trim(); });"
  );
  assertEq(head.join('|'), '状态|文件|差异', '状态表的三列表头不对：' + fmt(head));
  const rows = await js(
    "return Array.prototype.slice.call(document.querySelectorAll('.git-status-table tbody tr'))" +
    ".map(function (tr) { return { file: tr.getAttribute('data-diff-file'), status: (tr.querySelector('td') || {}).textContent || ''," +
    " btn: !!tr.querySelector('button.diff-btn') }; });"
  );
  const rowOf = function (rel) { return rows.filter(function (r) { return r.file === rel; })[0]; };
  assert(!!rowOf(MOD), '改动列表里没有 ' + MOD + '：' + fmt(rows));
  assertEq(rowOf(MOD).btn, true, MOD + ' 那一行该有 diff 按钮');
  assertEq(rowOf(MOD).status.trim(), 'M', MOD + ' 的状态列应是 M：' + fmt(rowOf(MOD)));
  assert(!!rowOf(NEW), '改动列表里没有未跟踪的 ' + NEW + '：' + fmt(rows));
  assertEq(rowOf(NEW).status.trim(), '??', NEW + ' 的状态列应是 ??：' + fmt(rowOf(NEW)));
  assert(!!rowOf(DEL), '改动列表里没有被删掉的 ' + DEL + '：' + fmt(rows));
  assertEq(rowOf(DEL).status.trim(), 'D', DEL + ' 的状态列应是 D：' + fmt(rowOf(DEL)));
  const hint = await js("var tr = document.querySelector('tr[data-diff-file=\"ch01.md\"]');" +
    "return tr ? tr.getAttribute('title') : '';");
  assert(hint.indexOf('diff') >= 0, '整行可点这件事得写在行上的 title 里：' + fmt(hint));

  // ---- 2) 点整行打开面板：标题、宽版、口径、字节数 ----
  await startRequestHeaderProbe();
  await js("document.querySelector('tr[data-diff-file=\"ch01.md\"]').click(); return true;");
  await jsWait("var s = document.querySelector('#modalRoot .modal-head span');" +
    "return !!s && s.textContent === " + JSON.stringify('diff · ' + MOD) + ';', 8000, 'diff 面板标题是 diff · ch01.md');
  // diff 是异步读的：先等 #dfMeta 落地，再一次性掏面板上的各处文案，
  // 否则读到的还是「正在读取…」那一份现场。
  await jsWait("var m = document.querySelector('#dfMeta');" +
    "return !!m && /^diff \\d+ 字节$/.test(m.textContent) &&" +
    " document.querySelectorAll('#dfBody .diff-line').length > 0;",
    15000, 'diff 读完了（#dfMeta 变成「diff N 字节」、正文区有行）');
  const panel = await js(
    "return { cls: document.querySelector('#modalRoot .modal').className," +
    " scope: document.querySelector('#dfScope').textContent," +
    " meta: document.querySelector('#dfMeta').textContent," +
    " staged: (function (c) { return c ? (c.type + '|' + c.checked) : ''; })(document.querySelector('#dfStaged'))," +
    " copy: (function (b) { return b ? b.textContent.trim() : ''; })(document.querySelector('#dfCopy')) };"
  );
  assert(/modal-wide/.test(panel.cls), 'diff 面板要走宽版，长行才挤不成一竖条：' + panel.cls);
  assert(panel.scope.indexOf('口径：与上一次提交比对') === 0, '口径行该说「与上一次提交比对」：' + fmt(panel.scope));
  assert(/^diff \d+ 字节$/.test(panel.meta), '#dfMeta 该是「diff N 字节」：' + fmt(panel.meta));
  assertEq(panel.staged, 'checkbox|false', '#dfStaged 默认不该勾着');
  assertEq(panel.copy, '复制 diff 文本', '#dfCopy 文案不对');

  // ---- 3) 上色：增 / 删 / hunk / 文件头 四类各至少一行 ----
  const cls = await js(
    "const counts = {};" +
    "document.querySelectorAll('#dfBody .diff-line').forEach(function (d) {" +
    "  Array.prototype.forEach.call(d.classList, function (c) { if (c.indexOf('diff-') === 0) counts[c] = (counts[c] || 0) + 1; });" +
    "}); return counts;"
  );
  for (const need of ['diff-add', 'diff-del', 'diff-hunk', 'diff-meta']) {
    assert((cls[need] || 0) >= 1, 'diff 正文里该至少有一行 ' + need + '：' + fmt(cls));
  }

  // ---- 4) 转义：载荷只许是可见文字，不许成为标签 ----
  const xss = await js(
    "const b = document.querySelector('#dfBody');" +
    "const lines = Array.prototype.slice.call(b.querySelectorAll('.diff-line'));" +
    "const hit = lines.filter(function (d) { return d.textContent.indexOf('onerror') >= 0; })[0];" +
    "return { tags: b.querySelectorAll('script,img').length, text: b.textContent," +
    " lineHtml: hit ? hit.innerHTML : '', lineText: hit ? hit.textContent : '' };"
  );
  assertEq(xss.tags, 0, 'diff 正文里出现了真标签（转义漏了）：script/img 共 ' + xss.tags + ' 个');
  assert(xss.text.indexOf(XSS_A) >= 0, '载荷原文该按字面显示在 diff 里：' + clip(xss.text, 200));
  assert(xss.text.indexOf(XSS_B) >= 0, '图片载荷也应按字面显示：' + clip(xss.text, 200));
  assert(xss.lineText.indexOf(XSS_A) >= 0 && xss.lineText.indexOf(XSS_B) >= 0,
    'diff 里找不到带着两个载荷的那一行：' + clip(xss.text, 300));
  assert(xss.lineHtml.indexOf('&lt;script&gt;') >= 0, '那一行的 HTML 源码里该是转义过的一份：' + clip(xss.lineHtml, 300));
  assert(xss.lineHtml.indexOf('<script') < 0 && xss.lineHtml.indexOf('<img') < 0,
    '那一行的 HTML 源码里不该出现真标签：' + clip(xss.lineHtml, 300));

  // ---- 5) 长行只在 diff 区里横向滚，不撑破页面 ----
  const geom = await js(
    "const b = document.querySelector('#dfBody');" +
    "return { sw: b.scrollWidth, cw: b.clientWidth, docsw: document.documentElement.scrollWidth," +
    " iw: window.innerWidth, lines: b.querySelectorAll('.diff-line').length };"
  );
  assert(geom.sw > geom.cw, '3500 字符那一行该让 diff 区横向滚起来（scrollWidth > clientWidth）：' + fmt(geom));
  assert(geom.docsw <= geom.iw, '长行把整页撑出了横向滚动，弹窗宽度没兜住：' + fmt(geom));

  // ---- 6) 复制：真鼠标点 + 剪贴板授权，状态栏给结论 ----
  const granted = await grantClipboard();
  await startStatusRecorder();
  await trustedClick('#dfCopy');
  const copied = await waitStatusMatch(/^已复制 diff/, 10000, '点「复制 diff 文本」之后的状态栏');
  assert(/^已复制 diff（\d+ 字符）$/.test(copied), '复制成功的文案该带上字符数：' + fmt(copied));
  assertEq(await js("return document.querySelector('#dfMsg').textContent;"), '', '复制成功时 #dfMsg 该清空');
  const clipText = await js(
    "if (!navigator.clipboard || !navigator.clipboard.readText) return { ok: false, text: '' };" +
    "try { const t = await navigator.clipboard.readText(); return { ok: true, text: t }; }" +
    "catch (e) { return { ok: false, text: String(e && e.name) }; }"
  );
  if (clipText.ok) {
    assert(clipText.text.indexOf(longLine) >= 0, '剪贴板里那份文本该就是 diff 原文（含那条长行）：' + clip(clipText.text, 200));
    assert(clipText.text.indexOf(XSS_A) >= 0, '剪贴板里的原文该带着载荷原样（复制的是文本，不是渲染结果）');
  } else {
    observations.push('剪贴板读不回来（' + clipText.text + '），复制这一路只钉了状态栏文案；clipboard 授权' + (granted ? '已 grant' : '没 grant 上'));
  }

  // ---- 7) 深浅两套主题下 add / del 两行都读得清（与用例 19 同一算法，≥4.5） ----
  const perTheme = {};
  for (const mode of ['dark', 'light']) {
    await switchTheme(mode);
    for (const sel of ['#dfBody .diff-add', '#dfBody .diff-del']) {
      const c = await contrastOf(sel);
      assert(!!c, mode + ' 主题下取不到 ' + sel + ' 的颜色（这一行的类名改了？）');
      assert(c.contrast >= 4.5, mode + ' 主题下 ' + sel + ' 的对比度只有 ' + c.contrast +
        '（color=' + c.color + ' bg=' + c.bg + '），要求 ≥ 4.5:1');
      perTheme[mode + ' ' + sel] = c.contrast;
    }
  }
  await switchTheme(themeBefore);

  // ---- 8) 关闭：右下角那颗是「关闭」，关掉之后 #modalRoot 整块清空 ----
  await closePanel('关闭');

  // ---- 8b) 把改动 git add 上去：未暂存口径下没有差异，切到暂存区口径才有 diff ----
  fixtures.gitRun(docsDir, ['add', MOD]);
  await openStatusPanel();
  await js("document.querySelector('tr[data-diff-file=\"ch01.md\"]').click(); return true;");
  await jsWait("return /^diff \\d+ 字节$/.test(document.querySelector('#dfMeta').textContent);", 10000,
    '第二次打开 diff 读完');
  assertEq(await js("return document.querySelector('#dfMeta').textContent;"), 'diff 0 字节',
    '改动已暂存时，与上一次提交比对的 diff 该是 0 字节');
  const noDiff = await js(
    "const n = document.querySelector('#dfNote');" +
    "return { hidden: n.hidden, text: n.textContent.trim(), body: document.querySelector('#dfBody').textContent.trim() };"
  );
  assertEq(noDiff.hidden, false, '没有差异时 #dfNote 该显示出来');
  assertEq(noDiff.text, '与上一版没有差异', '没有差异时的状态文案不对：' + fmt(noDiff));
  // 正文区那一句与 #dfNote 是两套话：已经有一句状态说明时，正文区不重复「没有差异」
  // （见 app.js showDiff 里的注释：两者会打架），这里钉的就是这个分工。
  assertEq(noDiff.body, '（这里没有可显示的 diff 正文）', '正文区该说没有可显示的正文：' + fmt(noDiff));

  await js("const c = document.querySelector('#dfStaged'); c.checked = true;" +
    "c.dispatchEvent(new Event('change', { bubbles: true })); return c.checked;");
  await jsWait("return /^diff [1-9]\\d* 字节$/.test(document.querySelector('#dfMeta').textContent);", 10000,
    '切到「与暂存区比对」之后 diff 读出来');
  const staged = await js(
    "return { scope: document.querySelector('#dfScope').textContent," +
    " note: (function (n) { return n.hidden ? '' : n.textContent.trim(); })(document.querySelector('#dfNote'))," +
    " add: document.querySelectorAll('#dfBody .diff-add').length };"
  );
  assert(staged.scope.indexOf('口径：与暂存区比对') === 0, '口径行该换成「与暂存区比对」：' + fmt(staged.scope));
  assertEq(staged.note, '', '有 diff 正文时不该再挂着状态说明：' + fmt(staged));
  assert(staged.add >= 1, '暂存区口径下也该有新增行：' + fmt(staged));
  assertEq(netRequests(diffURL(MOD, true)).length, 1, '勾上「看已暂存」应发一条带 &staged=1 的请求：' +
    fmt(netRequestsLike('/api/git/diff').map(function (r) { return String(r.url).replace(appUrl(), ''); })));
  await js("const c = document.querySelector('#dfStaged'); c.checked = false;" +
    "c.dispatchEvent(new Event('change', { bubbles: true })); return c.checked;");
  await jsWait("return document.querySelector('#dfMeta').textContent === 'diff 0 字节';", 10000, '切回未暂存口径');
  const unstaged = netRequestsLike('/api/git/diff?path=' + MOD).filter(function (r) {
    return String(r.url).indexOf('staged=') < 0;
  });
  assert(unstaged.length >= 2, '不勾「已暂存」的那几次请求 URL 里干脆不带 staged=：' +
    fmt(netRequestsLike('/api/git/diff').map(function (r) { return String(r.url).replace(appUrl(), ''); })));
  assertEq(netRequestsLike('staged=0').length, 0, '前端不该发 staged=0 这种写法（后端只认真/1/yes）');

  // ---- 8c) 未跟踪的新稿件：#dfNote 说「未跟踪」，正文全是新增 ----
  await closePanel('关闭');
  await openStatusPanel();
  await js('const tr = document.querySelector(\'tr[data-diff-file="' + NEW + '"]\'); tr.click(); return true;');
  await jsWait("return /^diff [1-9]\\d* 字节$/.test(document.querySelector('#dfMeta').textContent);", 10000,
    '未跟踪稿件的 diff 读出来（服务端自己拼的那一份）');
  const unw = await js(
    "return { head: document.querySelector('#modalRoot .modal-head span').textContent," +
    " note: document.querySelector('#dfNote').textContent.trim(), hidden: document.querySelector('#dfNote').hidden," +
    " add: document.querySelectorAll('#dfBody .diff-add').length," +
    " del: document.querySelectorAll('#dfBody .diff-del').length };"
  );
  assertEq(unw.head, 'diff · ' + NEW, '未跟踪那行的弹窗标题不对：' + fmt(unw));
  assertEq(unw.hidden, false, '未跟踪的说明该显示在 #dfNote 里');
  assert(unw.note.indexOf('未跟踪') >= 0, '#dfNote 里要点明这是未跟踪文件：' + fmt(unw));
  assert(unw.add >= 2, '未跟踪全文按新增展示，至少两行 +：' + fmt(unw));

  // ---- 8d) 已跟踪但被删掉的文件：盘上没了 → 一行可读提示，不是后端 JSON ----
  await closePanel('关闭');
  await openStatusPanel();
  await startStatusRecorder();
  await js('const tr = document.querySelector(\'tr[data-diff-file="' + DEL + '"]\'); tr.click(); return true;');
  const gone = await jsWait(
    "const m = document.querySelector('#dfMsg');" +
    "return (m && m.textContent.trim()) ? m.textContent.trim() : '';",
    10000, '删掉的稿件点 diff 之后 #dfMsg 给一行提示'
  );
  assertEq(gone, '看不了 diff：服务器上找不到这个稿件文件', '文件不在盘上时的提示不对：' + fmt(gone));
  assertEq(await js("return document.querySelector('#dfMeta').textContent;"), '读取失败', '读不到时 #dfMeta 该说读取失败');
  assertEq(await js("return document.querySelector('#dfBody').textContent.trim();"), '（读不到 diff）',
    '读不到时正文区该留一句人话：' + clip(await js("return document.querySelector('#dfBody').textContent;"), 200));
  await waitStatusMatch(/^读取 diff 失败：/, 10000, '读不到的那次状态栏');
  await waitNetSettled('/api/git/diff?path=' + DEL, 1, 10000);
  const goneReq = netRequests(diffURL(DEL, false));
  assertEq(goneReq.length, 1, '这一路只该发一条 diff 请求：' + fmt(goneReq));
  assertEq(goneReq[0].status, 404, '盘上没有的稿件，diff 接口应回 404：' + fmt(goneReq));

  // ---- 9) 收尾：删掉 .git，稿件根目录回到用例开始前 ----
  await closePanel('关闭');
  const rmGit = await fixtures.removeGitDir(docsDir);
  assertEq(rmGit.ok, true, '用例结束时 .git 没删掉：' + fmt(rmGit.notes));
  assertEq(await js("return document.querySelector('#modalRoot').innerHTML;"), '', '关掉 diff 面板之后 #modalRoot 该是空的');

  observations.push('Git 单文件 diff 面板跑通：状态表三列（' + head.join('/') + '）里 ' + MOD + '=M、' + NEW + '=??、' +
    DEL + '=D 三行都带 diff 按钮，点整行就开面板（标题 diff · ' + MOD + '，宽版 modal-wide）；' +
    '上色 ' + fmt(cls).slice(0, 120) + '；XSS 载荷按字面显示、DOM 里 0 个 script/img；' +
    '3220 字符那一行只在 #dfBody 里横向滚（scrollWidth ' + geom.sw + ' > clientWidth ' + geom.cw + '，整页 scrollWidth ' + geom.docsw +
    ' <= innerWidth ' + geom.iw + '）；复制走真鼠标点击 + 剪贴板授权 →「' + copied + '」；' +
    '对比度 ' + fmt(perTheme).replace(/[{}"]/g, '').slice(0, 220) + '；已暂存时未暂存口径「与上一版没有差异」，' +
    '勾上 #dfStaged 后口径换成「与暂存区比对」且 URL 带 &staged=1、不勾时不带 staged=；' +
    '未跟踪 → #dfNote「' + unw.note + '」；删掉的 → #dfMsg「' + gone + '」（接口那边是 404）；' +
    '「关闭」按钮之后 #modalRoot 清空，收尾删掉 .git');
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
    // planDialog 排的是「下一次原生对话框怎么答」，是一个跨用例的队列：
    // 计划了却压根没弹（例如给 loadFile 预定了一次 confirm，而 loadFile 根本不问），
    // 那条应答就会顶掉后面用例真正要的那一次 —— 用例 21 的 accept:false 就是这么被
    // 用例 12 留下的一条 accept:true 吃掉的。每条用例结束都清一次并记进观察，队列不再跨用例。
    if (dialogPlan.length) {
      observations.push('用例 ' + c.num + ' 结束时还剩 ' + dialogPlan.length +
        ' 条没用掉的原生对话框预定（计划了却没弹出来），已清掉，免得顶掉后面用例的应答');
      dialogPlan.length = 0;
    }
    // 每条用例后取一次覆盖率并累积：刷新页面前执行过的代码只存在于旧脚本实例里，
    // 等到最后一次性取会漏掉它们。
    if (coverageOn) {
      const covErr = await harvestCoverage();
      if (covErr) observations.push(covErr);
    }
  }

  console.log('');
  console.log('原生对话框交互 ' + dialogLog.length + ' 次：' + clip(fmt(dialogLog.map(function (d) {
    return '[' + d.c.split('.')[0] + '] ' + d.type +
      (d.type === 'confirm' ? (d.accept ? '(继续)' : '(取消)') : '(答:' + clip(d.promptText, 24) + ')');
  })), 900));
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
