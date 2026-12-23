// app.js —— 组装：加载稿件、渲染、编辑、查找替换、审阅标注、导出。
(function () {
  'use strict';

  var state = {
    path: '',
    annotations: [],
    annSavedAt: '', // 标注文件的 savedAt 水位（GET 时记下、保存后刷新）：保存时回带 ifSavedAt，对不上服务器就 409
    annUnsaved: false, // 标注保存被 409 挡下时为 true：本地列表还在，但没落盘，界面要提示
    dirty: false,
    mode: 'preview', // preview | edit
    fileList: [], // 下拉里的稿件路径（后端已按路径排序），供「上一个 / 下一个」与相对链接校验用
    sel: null, // 预览区最近一次选中的 {start,end,text}：切类型 / 点按钮 / 触摸长按后选区被系统收掉，标注仍落在这一段上
    authRequired: false, // 服务器要不要登录（/api/auth-status 的 required）
    authHeader: '' // 登录成功后存下的 "Basic xxx"；只在内存里，不进 localStorage，刷新页面就要重新登录
  };

  // Git 凭据状态：用户名 / host 等可公开信息。密码与令牌从不进浏览器存储，
  // 只在弹窗输入框里短暂存在，保存后交由服务器持有（服务器也只放内存）。
  var gitCred = { configured: false, username: '', host: '', source: '' };
  var gitIsRepo = false; // 当前稿件根目录是不是 git 仓库（决定「克隆 (clone)…」露不露）

  // booted：界面真正开始初始化（绑定事件、加载稿件列表）的标志。
  // 需要登录的服务器上，这一步要等登录成功之后才做。
  var booted = false;

  // frp 隧道状态：服务器启动时若给了 -frpc-config 会拉起 frpc，这里只读展示它的状态。
  var frpSt = null; // { ok, frpc: {...}, admin?: {...} }

  var els = {};
  function $(id) { return document.getElementById(id); }
  function q(sel) { return document.querySelector(sel); }

  function cacheEls() {
    els.fileSel = $('fileSelect');
    els.btnPrevFile = $('btnPrevFile');
    els.btnNextFile = $('btnNextFile');
    els.btnLoad = $('btnLoad');
    els.btnNew = $('btnNew');
    els.btnSave = $('btnSave');
    els.btnMode = $('btnMode');
    els.btnFind = $('btnFind');
    els.btnExportJson = $('btnExportJson');
    els.btnExportMd = $('btnExportMd');
    els.source = $('source');
    els.preview = $('preview');
    els.title = $('docTitle');
    els.status = $('status');
    els.annType = $('annType');
    els.btnAnnotate = $('btnAnnotate');
    els.annList = $('annList');
    els.annCount = $('annCount');
    els.annDirty = $('annDirty');
    els.author = $('author');
    els.themeSel = $('theme');
    els.menuAlpha = $('menuAlpha');
    els.menuAlphaVal = $('menuAlphaVal');
    els.frp = $('frpStatus');
    els.findPanel = $('findPanel');
    els.findInput = $('findInput');
    els.replaceInput = $('replaceInput');
    els.btnFindNext = $('btnFindNext');
    els.btnReplace = $('btnReplace');
    els.btnReplaceAll = $('btnReplaceAll');
    els.btnCloseFind = $('btnCloseFind');
    els.loginMask = $('loginMask');
    els.loginForm = $('loginForm');
    els.loginUser = $('loginUser');
    els.loginPass = $('loginPass');
    els.loginMsg = $('loginMsg');
    els.gitClone = $('gitClone');
  }

  function setStatus(msg) { els.status.textContent = msg; }

  // ---------- 主题：浅色 / 深色 / 跟随系统 ----------
  var THEME_KEY = 'just-edit.theme'; // 只存用户选择（auto|light|dark），不存稿件内容

  function readThemePref() {
    try {
      var v = localStorage.getItem(THEME_KEY);
      return (v === 'light' || v === 'dark' || v === 'auto') ? v : 'auto';
    } catch (e) { return 'auto'; } // 隐私模式 / 禁用存储时退回跟随系统
  }

  function systemPrefersDark() {
    return !!(window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
  }

  // 把选择解析成实际的 data-theme：CSS 只认 light / dark 两种。
  function applyTheme(pref) {
    var dark = pref === 'dark' || (pref === 'auto' && systemPrefersDark());
    document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light');
    var meta = document.querySelector('meta[name="color-scheme"]');
    if (meta) meta.setAttribute('content', dark ? 'dark' : 'light'); // 原生控件 / 滚动条同步
    return dark ? 'dark' : 'light';
  }

  function setupTheme() {
    var pref = readThemePref();
    applyTheme(pref);
    if (els.themeSel) {
      els.themeSel.value = pref;
      els.themeSel.onchange = function () {
        pref = els.themeSel.value;
        try { localStorage.setItem(THEME_KEY, pref); } catch (e) {}
        var mode = applyTheme(pref);
        setStatus('主题：' + (pref === 'auto' ? '跟随系统 → ' + (mode === 'dark' ? '深色' : '浅色') : (mode === 'dark' ? '深色' : '浅色')));
      };
    }
    // "跟随系统" 下，系统配色变了要即时跟上
    if (window.matchMedia) {
      var mq = window.matchMedia('(prefers-color-scheme: dark)');
      var onChange = function () { if (readThemePref() === 'auto') applyTheme('auto'); };
      if (mq.addEventListener) mq.addEventListener('change', onChange);
      else if (mq.addListener) mq.addListener(onChange); // 老 Safari
    }
  }

  // ---------- 浮层菜单的不透明度（顶栏滑块） ----------
  // 只影响 --menu-alpha，选区标注条等半透明浮层用它；与主题一样存 localStorage。
  var ALPHA_KEY = 'just-edit.menuAlpha';
  var ALPHA_MIN = 35, ALPHA_MAX = 100, ALPHA_DEFAULT = 86;

  function readAlphaPref() {
    try {
      var v = parseInt(localStorage.getItem(ALPHA_KEY), 10);
      if (v >= ALPHA_MIN && v <= ALPHA_MAX) return v;
    } catch (e) {} // 隐私模式 / 禁用存储时用默认值
    return ALPHA_DEFAULT;
  }

  function applyAlpha(v) {
    if (!(v >= ALPHA_MIN && v <= ALPHA_MAX)) v = ALPHA_DEFAULT;
    document.documentElement.style.setProperty('--menu-alpha', (v / 100).toFixed(2));
    if (els.menuAlphaVal) els.menuAlphaVal.textContent = v + '%';
    return v;
  }

  function setupMenuAlpha() {
    var v = readAlphaPref();
    applyAlpha(v);
    if (!els.menuAlpha) return;
    els.menuAlpha.value = String(v);
    els.menuAlpha.min = String(ALPHA_MIN);
    els.menuAlpha.max = String(ALPHA_MAX);
    els.menuAlpha.oninput = function () {
      v = applyAlpha(parseInt(els.menuAlpha.value, 10));
      try { localStorage.setItem(ALPHA_KEY, String(v)); } catch (e) {}
      if (selBar && selBar.classList.contains('show')) showSelBar(); // 重算一次位置，保险
    };
  }

  // ---------- frp 隧道状态（服务器启动时可能已拉起 frpc） ----------
  var FRP_POLL_MS = 6000;

  // 鉴权缺口的文案：-frpc-config 把本服务原样送到 frps 那边，登录没开时 /api/* 就是谁都能读能写。
  // 与 Go 侧启动日志那两句警告同一件事（见 auth.go 的 frpExposureWarning）。
  var FRP_RISK_TEXT = '隧道已开但未启用登录：/api/* 任何人可读可写';
  var FRP_RISK_FIX = '修法：启动时同时给 -login / -password（或环境变量 JUST_EDIT_LOGIN_USER / JUST_EDIT_LOGIN_PASS），' +
    '两个都非空才启用登录；登录一开，这条警示就自动收起。';

  // frpUnprotected 判定「这条隧道现在算不算裸奔」：
  //   1) 只有 frpc 被配上了（enabled）才谈得上暴露；
  //   2) 隧道真的在跑 / 已连上（connected || running）才把徽标切警示态 ——
  //      bad-config / no-frpc / exited 这些相位由 frpView 的 err 配色去说明，不再叠一层红；
  //   3) 有没有登录以后端 unprotected 为准（服务器最清楚自己的配置），
  //      老服务器不带这个字段时退回本地判断：界面没被要求登录 = 登录未启用。
  function frpUnprotected(d, f) {
    if (!f || !f.enabled) return false;
    if (!f.connected && !f.running) return false;
    if (d && typeof d.unprotected === 'boolean') return d.unprotected;
    return !state.authRequired;
  }

  // frpView 把后端的 phase / connected / running 折算成一句人话 + 配色档位。
  function frpView(f) {
    if (!f || !f.enabled) return null;
    var phase = f.phase || 'off';
    if (phase === 'bad-config') return { cls: 'err', text: 'frp 配置无效' };
    if (phase === 'no-frpc') return { cls: 'err', text: 'frp 未安装' };
    if (f.connected) {
      var n = (f.readyProxies && f.readyProxies.length) || (f.proxies && f.proxies.length) || 0;
      return { cls: 'ok', text: 'frp 已连通' + (n ? ' · ' + n + ' 条代理' : '') };
    }
    if (f.running) return { cls: 'warn', text: 'frp 未连通' };
    if (phase === 'exited') return { cls: 'err', text: 'frp 已退出' };
    return { cls: 'warn', text: 'frp 启动中' };
  }

  function paintFrp() {
    if (!els.frp) return;
    var f = frpSt && frpSt.frpc;
    var v = frpView(f);
    if (!v) { els.frp.hidden = true; return; }
    var risk = frpUnprotected(frpSt, f);
    els.frp.hidden = false;
    // risk 与 ok / warn / err 叠加：徽标换成实心危险色，并把那句「无法忽视」的提示直接写进顶栏。
    els.frp.className = 'frp-status ' + v.cls + (risk ? ' risk' : '');
    els.frp.innerHTML = '<span class="frp-dot"></span>' + esc(v.text) +
      (risk ? ' <span class="frp-risk">⚠ ' + esc(FRP_RISK_TEXT) + '</span>' : '');
    els.frp.title = (f.note || v.text) +
      '\n配置：' + (f.configPath || '—') +
      '\nfrpc：' + (f.binPath || '—') +
      (f.uptimeSeconds ? '\n已运行 ' + Math.floor(f.uptimeSeconds) + ' 秒' : '') +
      (risk ? '\n' + FRP_RISK_TEXT + '\n' + FRP_RISK_FIX : '') +
      '\n点击查看详情与最近日志';
  }

  function refreshFrpc() {
    return api('/api/frp/status').then(function (r) { return r.json(); })
      .then(function (d) { frpSt = d; paintFrp(); })
      .catch(function () { frpSt = null; if (els.frp) els.frp.hidden = true; });
  }

  function openFrpcStatus() {
    if (!frpSt || !frpSt.frpc || !frpSt.frpc.enabled) {
      setStatus('未启用 frp 隧道：启动时加 -frpc-config 或环境变量 ' + 'JUST_EDIT_FRPC_CONFIG');
      return;
    }
    refreshFrpc().then(function () {
      var f = frpSt.frpc;
      var v = frpView(f) || { text: '—' };
      var rows = [
        ['状态', v.text + (f.note ? '（' + f.note + '）' : '')],
        ['配置文件', f.configPath || '—'],
        ['frpc 程序', f.binPath || '—'],
        ['进程', f.running ? '运行中，PID ' + f.pid
          : '未运行' + (f.exitedAt ? '（' + f.exitedAt + ' 退出：' + (f.exitError || '未知') + '）' : '')],
        ['运行时长', (f.uptimeSeconds || 0) + ' 秒'],
        ['run id', f.runID || '—'],
        ['配置中的代理', (f.proxies || []).join('，') || '—'],
        ['已就绪的代理', (f.readyProxies || []).join('，') || '—'],
        ['最近错误', f.lastError || '无']
      ];
      var html = '<div class="frp-meta">' + rows.map(function (kv) {
        return '<div><b>' + esc(kv[0]) + '：</b>' + esc(String(kv[1])) + '</div>';
      }).join('') + '</div>';

      // 详情里也要看得见鉴权缺口：徽标只有一行，修法写在详情与 title 里。
      if (frpUnprotected(frpSt, f)) {
        html = '<div class="modal-note frp-risk-note"><b>安全提示：</b>' + esc(FRP_RISK_TEXT) +
          '<br>' + esc(FRP_RISK_FIX) + '</div>' + html;
      }

      if (frpSt.admin) {
        var a = frpSt.admin;
        var detail = a.reachable
          ? '状态 ' + esc(a.status || '—') + (a.reconnecting ? '（正在重连）' : '') +
            ((a.connections || []).length
              ? '；' + a.connections.map(function (c) {
                  return esc(c.name + '/' + c.type + (c.lastErr ? ' ← ' + c.lastErr : ''));
                }).join('，')
              : '') + (a.note ? '<br>' + esc(a.note) : '')
          : '不可达：' + esc(a.error || ('HTTP ' + (a.httpStatus || '?')));
        html += '<div class="modal-note"><b>frpc 管理接口</b> ' + esc(a.url) + '<br>' + detail + '</div>';
      } else {
        html += '<div class="modal-note">配置里没有 webServer 段，连线状态取自 frpc 日志。' +
          '想额外拿到 frpc 自身的管理接口，可在 frpc.toml 里加两行：' +
          '<br>webServer.addr = "127.0.0.1"<br>webServer.port = 7500' +
          '<br>（frpc 0.7x 的 /api/status 实测返回为空，连线仍以这里的日志判断为准）</div>';
      }
      html += '<pre class="git-out">' + esc((f.recentLog || []).slice(-25).join('\n') || '（暂无 frpc 日志）') + '</pre>';
      openModal('frp 隧道状态', html, null, '关闭');
    });
  }

  // 所有后台调用都走这里：登录后带上 Authorization 头，并把非 2xx 变成 Error。
  function api(url, opts) {
    var o = opts || {};
    if (state.authHeader) {
      o.headers = Object.assign({ Authorization: state.authHeader }, o.headers || {});
    }
    return fetch(url, o).then(function (res) {
      if (res.status === 401) {
        // 服务器要登录（或者凭据因为服务器重启之类的原因失效了）：把界面退回登录态。
        // 这里刻意不去读服务端那句 "login required"：调用方的 catch 会把它拼成
        // 「加载失败: login required」这种技术文案顶掉状态栏，用户看了也不知道该干什么。
        requireLoginNow('登录已失效，请重新登录');
        var e = new Error('登录已失效，请重新登录');
        e.authRequired = true; // 想让状态栏别再被覆盖的调用方可以认这个标记
        throw e;
      }
      if (!res.ok) return res.json().catch(function () { return {}; }).then(function (b) {
        var err = new Error((b && b.error) || ('HTTP ' + res.status));
        // category 也带上：git 远端操作的正文往往是 git 原话，光看它不知道该干什么，
        // 要按分类补一句「下一步怎么办」（见 gitHint）。
        if (b && b.category) err.category = b.category;
        throw err;
      });
      return res;
    });
  }

  // ---------- 登录 ----------
  // 服务器同时配了 JUST_EDIT_LOGIN_USER 与 JUST_EDIT_LOGIN_PASS 就必须登录。
  // 流程：先问 /api/auth-status（这个接口不要凭据，只回答要不要登录）→ 要登录就把遮罩挂上，
  // 后面的界面绑定与稿件加载一概不做；登录成功后把 "Basic …" 存在内存里，api() 每次调用都带上。
  // 口令不进 localStorage / sessionStorage，所以刷新页面要重新登录 —— 故意的。
  function basicHeader(user, pass) {
    // btoa 只吃 Latin-1：用户名或口令里有中文就得先按 UTF-8 转一遍再编码
    return 'Basic ' + btoa(unescape(encodeURIComponent(user + ':' + pass)));
  }

  function showLogin(text) {
    if (els.loginMask) els.loginMask.hidden = false;
    if (els.loginMsg) {
      els.loginMsg.textContent = text || '';
      els.loginMsg.className = 'login-msg';
    }
    if (els.loginUser) els.loginUser.focus();
  }

  function hideLogin() {
    if (els.loginMask) els.loginMask.hidden = true;
    if (els.loginPass) els.loginPass.value = ''; // 口令不留在输入框里
  }

  // requireLoginNow：任何接口回 401 时退回登录态（凭据清空 + 遮罩挂回）。
  function requireLoginNow(text) {
    state.authHeader = '';
    state.authRequired = true;
    showLogin(text);
    setStatus(text);
  }

  function loginFeedback(text, ok) {
    if (!els.loginMsg) return;
    els.loginMsg.textContent = text;
    els.loginMsg.className = ok ? 'login-msg ok' : 'login-msg';
  }

  function attemptLogin() {
    // 用户名按和服务端一样的口径清掉两侧空格（服务端读环境变量时也 TrimSpace），
    // 否则「复制粘贴多带一个空格」只会得到一句令人困惑的「用户名或口令不对」。
    // 口令不动：空格可能就是口令的一部分。
    var user = ((els.loginUser && els.loginUser.value) || '').trim();
    var pass = (els.loginPass && els.loginPass.value) || '';
    if (!user || !pass) { loginFeedback('用户名和口令都要填', false); return Promise.resolve(false); }
    var header = basicHeader(user, pass);
    // 拿 /api/files 当探针：它要凭据、很便宜，200 就说明这套用户名口令可用。
    return fetch('/api/files', { headers: { Authorization: header } }).then(function (res) {
      if (res.status === 401) { loginFeedback('用户名或口令不对', false); return false; }
      if (!res.ok) { return res.text().then(function () { loginFeedback('登录失败：HTTP ' + res.status, false); return false; }); }
      state.authHeader = header;
      loginFeedback('已登录', true);
      hideLogin();
      setStatus('已登录');
      if (!booted) { booted = true; startApp(); }
      return true;
    }).catch(function (e) {
      loginFeedback('登录失败：' + e.message, false);
      return false;
    });
  }

  // ---------- 文件 ----------
  function loadFileList() {
    return api('/api/files').then(function (r) { return r.json(); }).then(function (data) {
      var files = data.files || [];
      state.fileList = files.map(function (f) { return f.path; });
      els.fileSel.innerHTML = '';
      var ph = document.createElement('option');
      ph.value = ''; ph.textContent = '选择稿件…';
      els.fileSel.appendChild(ph);
      files.forEach(function (f) {
        var o = document.createElement('option');
        o.value = f.path; o.textContent = f.path;
        els.fileSel.appendChild(o);
      });
      updateFileNav();
      els.fileSel.value = state.path; // 列表刷新后把当前稿件重新选上（刷新前已加载的稿件不丢）
      setStatus('共 ' + files.length + ' 个稿件');
    });
  }

  // 上一个 / 下一个：按后端返回的顺序（路径字典序）在列表里走一步。
  // 两端到头就把按钮置灰，省得用户点了没反应。
  function updateFileNav() {
    var i = state.path ? state.fileList.indexOf(state.path) : -1;
    var last = state.fileList.length - 1;
    if (els.btnPrevFile) els.btnPrevFile.disabled = i < 1;
    if (els.btnNextFile) els.btnNextFile.disabled = last < 0 || i >= last;
  }

  function stepFile(delta) {
    if (!state.fileList.length) { setStatus('没有可切换的稿件'); return; }
    var i = state.path ? state.fileList.indexOf(state.path) : -1;
    var j = i < 0 ? (delta > 0 ? 0 : state.fileList.length - 1) : i + delta;
    if (j < 0 || j >= state.fileList.length) {
      setStatus(delta > 0 ? '已经是最后一个稿件' : '已经是第一个稿件');
      return;
    }
    if (state.dirty && !confirm('当前稿件有未保存改动，切换后会丢失，继续？')) return;
    loadFile(state.fileList[j]);
  }

  function loadFile(path) {
    if (!path) return;
    return api('/api/file?path=' + encodeURIComponent(path)).then(function (r) { return r.text(); })
      .then(function (md) {
        state.path = path;
        state.dirty = false;
        state.annSavedAt = ''; // 换稿件先把上一份的水位清掉，别把 A 稿的 ifSavedAt 带到 B 稿
    state.annUnsaved = false;
    updateAnnDirty();
        els.source.value = md;
        els.title.textContent = path;
        els.fileSel.value = path;
        return api('/api/annotations?path=' + encodeURIComponent(path)).then(function (r) { return r.json(); })
          .catch(function (e) {
            // 标注读取失败：必须把上一份稿件的标注列表清掉。
            // 否则「新稿件还没有标注文件」时，state.path 已经是新稿件、
            // state.annotations 还是旧稿件那一份，一保存就被整表覆盖写进新稿件。
            state.annotations = [];
            state.annSavedAt = ''; // 水位同步清掉：读不到就不带旧水位去保存
            renderPreview();
            renderAnnList();
            return { failed: true, message: e && e.message ? e.message : String(e) };
          });
      })
      .then(function (a) {
        if (a && a.failed) { // 正文已加载成功、只是标注读失败：状态栏说明，不走成功分支
          updateFileNav();
          setStatus('标注读取失败: ' + a.message);
          return;
        }
        state.annotations = a.annotations || [];
        state.annSavedAt = a.savedAt || ''; // 没有标注文件时是空串，保存时照样带上（服务端对空串 = 文件不存在）
        renderPreview();
        renderAnnList();
        updateFileNav();
        setStatus('已加载 ' + state.annotations.length + ' 条标注');
      })
      .catch(function (e) { updateFileNav(); setStatus('加载失败: ' + e.message); });
  }

  function saveFile() {
    if (!state.path) { setStatus('请先选择或新建稿件'); return; }
    return api('/api/file?path=' + encodeURIComponent(state.path), {
      method: 'POST',
      headers: { 'Content-Type': 'text/plain; charset=utf-8' },
      body: els.source.value
    }).then(function (r) { return r.json(); }).then(function (res) {
      markClean(); // 正文落盘了，标题栏上的 * 也要去掉，否则一直显示「有未保存改动」
      setStatus('已保存 ' + (res.saved_bytes || 0) + ' 字节');
    }).catch(function (e) { setStatus('保存失败: ' + e.message); });
  }

  function persistAnnotations() {
    if (!state.path) return Promise.resolve();
    return api('/api/annotations?path=' + encodeURIComponent(state.path), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      // ifSavedAt 永远带上（空串也一样）：服务端拿它和标注文件的 savedAt 比对，对不上就 409。
      body: JSON.stringify({ annotations: state.annotations, ifSavedAt: state.annSavedAt })
    }).then(function (r) { return r.json(); }).then(function (res) {
      state.annSavedAt = res.savedAt || ''; // 写成功后水位刷新，下一次保存比对的就是这一版
      state.annUnsaved = false;
      updateAnnDirty();
    }).catch(function (e) {
      // api() 把非 2xx 变成 Error，message 就是服务端 {"error":…} 里的文案；
      // 409 那句固定是 "annotations changed concurrently, reload first"，按它判定水位撞车。
      // 撞车时只提示，不覆盖本地 state.annotations：让用户先重新加载稿件，别把别人的改动顶掉。
      if (e && /changed concurrently/.test(e.message)) {
        state.annUnsaved = true; // 本地这几条还在，但没落盘，界面上要看得见
        updateAnnDirty();
        setStatus('标注已被别处改动，请重新加载稿件后再编辑');
        return;
      }
      setStatus('标注保存失败: ' + e.message);
    });
  }

  function newFile() {
    var name = prompt('新建稿件文件名（如 chapters/ch01.md）：', 'draft.md');
    if (!name) return;
    if (!/\.(md|markdown|txt)$/i.test(name)) name += '.md';
    api('/api/file?path=' + encodeURIComponent(name), {
      method: 'POST', headers: { 'Content-Type': 'text/plain; charset=utf-8' }, body: '# ' + name + '\n\n'
    }).then(function () { return loadFileList(); }).then(function () { return loadFile(name); });
  }

  // ---------- 预览区里的相对链接：解析成稿件路径后就地打开 ----------
  // 渲染器把相对链接标成 <a data-md-link>（见 markdown.js），这里负责把 href 按
  // 当前稿件所在目录解析成 root 内的相对路径，再走正常的 loadFile 流程 —— 于是
  // [第二章](ch02.md)、[上一节](../index.md)、[子篇](parts/a.md) 都会切稿件，
  // 而不是让浏览器去请求 http://服务地址/ch02.md（必然 404）。
  var DOC_EXT = /\.(?:md|markdown|txt)$/i;

  function decodeHref(h) {
    try { return decodeURIComponent(h); } catch (e) { return h; }
  }

  // 手工消掉 . 与 ..：base 是当前稿件路径，href 是相对路径。
  function resolveDocPath(base, href) {
    var parts = base.indexOf('/') >= 0 ? base.slice(0, base.lastIndexOf('/')).split('/') : [];
    var segs = href.split('/');
    for (var k = 0; k < segs.length; k++) {
      var s = segs[k];
      if (s === '' || s === '.') continue;
      if (s === '..') { parts.pop(); continue; }
      parts.push(s);
    }
    return parts.join('/');
  }

  // 锚点：渲染器给的 id 是 h-<行号>（#h-3），所以正文里的 #h-N 能跳；
  // 按标题文字生成的锚点本工具不生成，找不到就在状态栏说明。
  function scrollToAnchor(hash) {
    if (!hash) return;
    var nodes = els.preview.querySelectorAll('[id]');
    for (var k = 0; k < nodes.length; k++) {
      if (nodes[k].id === hash) { nodes[k].scrollIntoView({ block: 'start' }); return; }
    }
    setStatus('没找到锚点：#' + hash);
  }

  function openRelativeLink(raw) {
    var href = (raw || '').trim();
    if (!href) return;
    if (!state.path) { setStatus('先加载一个稿件，才能解析相对链接'); return; }

    var hash = '';
    var hi = href.indexOf('#');
    if (hi >= 0) { hash = href.slice(hi + 1); href = href.slice(0, hi); }
    href = href.split('?')[0];
    if (href.indexOf('\\') >= 0) href = href.replace(/\\/g, '/'); // 有人爱写 Windows 风格路径
    href = decodeHref(href);

    // 以 / 开头按稿件根目录的绝对路径处理，其余相对当前稿件所在目录
    var target = href.charAt(0) === '/' ? href.replace(/^\/+/, '') : resolveDocPath(state.path, href);
    if (!target) { scrollToAnchor(hash); return; }          // 只写了 #锚点：页内跳转
    if (target === state.path) { scrollToAnchor(hash); return; }
    if (!DOC_EXT.test(target)) { setStatus('链接不是稿件文件：' + target); return; }

    function go() {
      if (state.dirty && !confirm('当前稿件有未保存改动，打开「' + target + '」会丢失，继续？')) return;
      loadFile(target).then(function () { if (hash) scrollToAnchor(hash); });
    }
    // 只在服务器列出的稿件里找，越界路径（..、绝对路径）自然进不了列表
    if (state.fileList.indexOf(target) >= 0) { go(); return; }
    setStatus('正在确认链接目标：' + target);
    loadFileList().then(function () {
      if (state.fileList.indexOf(target) < 0) { setStatus('链接指向的稿件不存在：' + target); return; }
      go();
    });
  }

  // ---------- 渲染 ----------
  function renderPreview() {
    els.preview.innerHTML = window.MD.render(els.source.value);
    window.Ann.renderAnnotations(els.preview, state.annotations);
    state.sel = null; // 重渲染后 DOM 变了，旧的选区快照不再可靠
    updateSelHint();
    hideSelBar();
  }

  function setMode(mode) {
    state.mode = mode;
    if (mode === 'edit') {
      els.source.style.display = 'block';
      els.preview.style.display = 'none';
      els.btnMode.textContent = '预览';
      els.btnAnnotate.disabled = true;
      hideSelBar(); // 编辑区里的选区不能拿来打标注
    } else {
      els.source.style.display = 'none';
      els.preview.style.display = 'block';
      els.btnMode.textContent = '编辑';
      els.btnAnnotate.disabled = false;
    }
  }

  // ---------- 标注 ----------
  // 选区快照：预览区里选中文字，就把 {start,end,text} 记进 state.sel。
  // 之后就算去切标注类型、点顶栏按钮、或者触摸屏上选区被系统收掉（失焦），
  // 标注还是落在刚才那一段文字上 —— 标注存的是纯文本镜像的偏移，不需要选区还活着。
  function updateSelHint() {
    var n = state.sel ? state.sel.text.length : 0;
    els.btnAnnotate.textContent = n ? '添加标注（已选 ' + n + ' 字）' : '添加标注';
    if (n) {
      var t = state.sel.text;
      els.btnAnnotate.title = '标注：「' + (t.length > 40 ? t.slice(0, 40) + '…' : t) + '」';
    } else {
      els.btnAnnotate.title = '先在预览区选中文字';
    }
  }

  function onSelectionChange() {
    if (state.mode !== 'preview') { hideSelBar(); return; }
    var r = window.Ann.rangeFromSelection(els.preview);
    if (r && r.text.trim()) { state.sel = r; updateSelHint(); scheduleSelBar(); return; }
    hideSelBar(); // 选区没了、只剩空白、或者跑到预览区之外：条收起，快照该清的清掉
    var s = window.getSelection();
    if (s && s.rangeCount > 0 && !s.isCollapsed) { state.sel = null; updateSelHint(); }
  }

  // type 可空：空 = 用顶栏下拉里选的类型；右键菜单会把类型直接传进来。
  function addAnnotation(type) {
    if (!state.path) { setStatus('请先加载稿件'); return; }
    if (state.mode !== 'preview') { setStatus('请先切回预览模式再标注'); return; }
    var range = window.Ann.rangeFromSelection(els.preview) || state.sel;
    if (!range) { setStatus('请先在预览区选中要标注的文字'); return; }
    if (type) els.annType.value = type;
    type = els.annType.value;
    var note = prompt('批注内容（可留空）：', '');
    if (note === null) return;
    var ann = {
      id: 'ann_' + Date.now() + '_' + Math.floor(Math.random() * 1e4),
      type: type,
      author: els.author.value || 'reviewer',
      note: note,
      range: range,
      status: 'open',
      created_at: new Date().toISOString(),
      updated_at: new Date().toISOString()
    };
    state.annotations.push(ann);
    renderPreview();
    renderAnnList();
    persistAnnotations();
    window.getSelection().removeAllRanges();
    state.sel = null; // 这条标完了，快照作废（renderPreview 也会清，这里显式清一遍更清楚）
    updateSelHint();
    hideSelBar();
    setStatus('已添加 1 条' + typeLabel(type));
  }

  function typeLabel(t) {
    return { highlight: '高亮', insert: '增补建议', delete: '删除标记', replace: '替换', comment: '批注' }[t] || t;
  }

  function renderAnnList() {
    els.annCount.textContent = state.annotations.length;
    els.annList.innerHTML = '';
    state.annotations.forEach(function (a) {
      var card = document.createElement('div');
      card.className = 'ann-card ' + (a.status === 'resolved' ? 'resolved' : '');
      card.setAttribute('data-id', a.id);

      var head = document.createElement('div');
      head.className = 'ann-head';
      head.innerHTML = '<span class="ann-badge ann-' + a.type + '">' + typeLabel(a.type) + '</span>' +
        '<span class="ann-author">' + window.MD.escapeHtml(a.author) + '</span>';
      card.appendChild(head);

      if (a.range && a.range.text) {
        var quote = document.createElement('div');
        quote.className = 'ann-quote';
        quote.textContent = '"' + a.range.text + '"';
        card.appendChild(quote);
      }
      if (a.note) {
        var note = document.createElement('div');
        note.className = 'ann-note';
        note.textContent = a.note;
        card.appendChild(note);
      }

      var ops = document.createElement('div');
      ops.className = 'ann-ops';
      var btnResolve = document.createElement('button');
      btnResolve.textContent = a.status === 'resolved' ? '重新打开' : '标记解决';
      btnResolve.onclick = function () {
        a.status = a.status === 'resolved' ? 'open' : 'resolved';
        a.updated_at = new Date().toISOString();
        renderAnnList(); persistAnnotations();
      };
      var btnGoto = document.createElement('button');
      btnGoto.textContent = '定位';
      btnGoto.onclick = function () {
        setMode('preview');
        var el = els.preview.querySelector('[data-ann-id="' + a.id + '"]');
        if (el) { el.scrollIntoView({ behavior: 'smooth', block: 'center' }); el.classList.add('flash'); setTimeout(function () { el.classList.remove('flash'); }, 1200); }
      };
      var btnDel = document.createElement('button');
      btnDel.className = 'danger';
      btnDel.textContent = '删除';
      btnDel.onclick = function () {
        if (!confirm('删除这条标注？')) return;
        state.annotations = state.annotations.filter(function (x) { return x.id !== a.id; });
        renderPreview(); renderAnnList(); persistAnnotations();
      };
      var btnEdit = document.createElement('button');
      btnEdit.textContent = '修改';
      btnEdit.onclick = function () { editAnnotation(a); };
      ops.appendChild(btnGoto); ops.appendChild(btnEdit); ops.appendChild(btnResolve); ops.appendChild(btnDel);
      card.appendChild(ops);
      els.annList.appendChild(card);
    });
  }

  // 改一条标注：类型 / 审阅人 / 批注内容都能改；标错位置了也能换成另外一段文字，
  // 不用「删了重做」。换范围要先在预览区选中新的那段（弹窗挡着页面，没法在弹窗里选），
  // 选区就算因为点按钮丢了也没关系，用的是刚才那份选区快照。
  function shortText(s, n) {
    s = String(s || '');
    n = n || 60;
    return s.length > n ? s.slice(0, n) + '…' : s;
  }

  function editAnnotation(a) {
    if (!a || !a.range) { setStatus('这条标注没有范围，删掉重标即可'); return; }
    var newRange = null;
    var opts = ANN_TYPES.map(function (t) {
      return '<option value="' + t[0] + '"' + (t[0] === a.type ? ' selected' : '') + '>' + t[1] + '</option>';
    }).join('');
    var html =
      '<div class="ann-quote" id="edRange">范围：「' + esc(shortText(a.range.text)) + '」</div>' +
      '<button class="btn-line" type="button" id="edResel">范围换成刚选中的那段</button>' +
      '<div class="modal-msg" id="edMsg"></div>' +
      '<label>标注类型<select id="edType">' + opts + '</select></label>' +
      '<label>审阅人<input type="text" id="edAuthor" value="' + esc(a.author || '') + '"></label>' +
      '<label>批注内容<textarea id="edNote" rows="5" placeholder="可留空">' + esc(a.note || '') + '</textarea></label>';
    var close = openModal('修改标注', html, function (root, done) {
      a.type = mval(root, '#edType') || a.type;
      a.author = (mval(root, '#edAuthor').trim()) || 'reviewer';
      var ta = root.querySelector('#edNote');
      a.note = ta ? ta.value : a.note;
      if (newRange) a.range = newRange;
      a.updated_at = new Date().toISOString();
      renderPreview();
      renderAnnList();
      persistAnnotations();
      setStatus('已修改标注（' + typeLabel(a.type) + '）');
      done();
    }, '保存修改');
    var root = $('modalRoot');
    root.querySelector('#edResel').onclick = function () {
      var r = window.Ann.rangeFromSelection(els.preview) || state.sel;
      if (!r) { msg(root, '#edMsg', '先在预览区选中新的那段文字，再点这个按钮'); return; }
      newRange = r;
      var box = root.querySelector('#edRange');
      if (box) box.textContent = '范围（保存后换成）：「' + shortText(r.text) + '」';
      msg(root, '#edMsg', '');
    };
    return close;
  }

  // ---------- 查找替换 ----------
  function toggleFind() {
    els.findPanel.style.display = els.findPanel.style.display === 'none' ? 'block' : 'none';
    if (els.findPanel.style.display === 'block') {
      if (state.mode !== 'edit') setMode('edit');
      els.findInput.focus();
    }
  }
  function findNext() {
    var kw = els.findInput.value;
    if (!kw) return;
    var v = els.source.value;
    var from = els.source.selectionEnd || 0;
    var idx = v.indexOf(kw, from);
    if (idx === -1) idx = v.indexOf(kw);
    if (idx === -1) { setStatus('未找到：' + kw); return; }
    els.source.focus();
    els.source.setSelectionRange(idx, idx + kw.length);
    setStatus('已定位：' + kw);
  }
  function replaceOne() {
    var kw = els.findInput.value;
    if (!kw) return;
    var v = els.source.value;
    if (v.slice(els.source.selectionStart, els.source.selectionEnd) === kw) {
      var rep = els.replaceInput.value;
      els.source.value = v.slice(0, els.source.selectionStart) + rep + v.slice(els.source.selectionEnd);
      state.dirty = true;
      markDirty();
    }
    findNext();
  }
  function replaceAll() {
    var kw = els.findInput.value;
    if (!kw) return;
    if (!confirm('替换全部 "' + kw + '"？')) return;
    var before = els.source.value.length;
    els.source.value = els.source.value.split(kw).join(els.replaceInput.value);
    var delta = before - els.source.value.length;
    state.dirty = true; markDirty();
    setStatus('已替换（长度变化 ' + delta + ' 字符），记得保存');
    renderPreview();
  }

  function markDirty() {
    if (!state.dirty) { state.dirty = true; }
    els.title.textContent = state.path + ' *';
    if (state.sel) { state.sel = null; updateSelHint(); } // 正文要变了，纯文本偏移不再可靠
  }

  // markClean 是 markDirty 的反向：正文真的落盘了，把标题栏的 * 收回。
  function markClean() {
    state.dirty = false;
    els.title.textContent = state.path;
  }

  // updateAnnDirty 显示/收起「标注未保存」提示。409 时本地列表是干净的（没被别人的改动顶掉），
  // 但那几条确实没落盘，界面上必须留一个可见的痕迹，否则用户以为已经存上了。
  function updateAnnDirty() {
    if (!els.annDirty) return;
    els.annDirty.hidden = !state.annUnsaved;
  }

  // ---------- 导出 ----------
  // 导出走 fetch + blob 下载，不再用 window.location.href 导航：
  // 服务器要求登录时，导航带不上 Authorization 头（浏览器只会用弹原生框的方式要凭据），
  // 走 fetch 就能复用 api() 里那份凭据，文件名也从 Content-Disposition 里取。
  // 从 Content-Disposition 取下载名。服务端两个名字都发：filename*=UTF-8''… 是真名（RFC 5987），
  // filename="…" 只是给不认 filename* 的老浏览器的 ASCII 兜底（中文会被换成下划线）。
  function filenameFromDisposition(v) {
    if (!v) return '';
    var m = v.match(/filename\*\s*=\s*UTF-8''([^;]+)/i);
    if (m) {
      try { return decodeURIComponent(m[1]); } catch (e) { /* 编码坏了就落到兜底名 */ }
    }
    m = v.match(/filename\s*=\s*"([^"]*)"/); // 引号里允许分号，别再在分号处截一刀
    if (m) return m[1];
    m = v.match(/filename\s*=\s*([^;]+)/);
    return m ? m[1].trim() : '';
  }

  function saveBlob(name, blob) {
    var a = document.createElement('a');
    var href = URL.createObjectURL(blob);
    a.href = href;
    a.download = name;
    document.body.appendChild(a);
    a.click();
    setTimeout(function () { URL.revokeObjectURL(href); a.remove(); }, 1000);
  }

  function exportAs(kind) {
    if (!state.path) { setStatus('请先加载稿件'); return Promise.resolve(false); }
    var url = '/api/export/' + kind + '?path=' + encodeURIComponent(state.path);
    return api(url).then(function (res) {
      var name = filenameFromDisposition(res.headers.get('Content-Disposition'));
      if (!name) {
        // 服务端没给文件名就自己拼一个，与后端那套命名保持一致（去掉稿件扩展名 + 用途后缀）
        name = state.path.replace(/\.[^.]+$/, '') + (kind === 'json' ? '.annotations.json' : '.reviewed.md');
      }
      return res.blob().then(function (b) { saveBlob(name, b); return name; });
    }).then(function (name) { setStatus('已导出 ' + name); return true; })
      .catch(function (e) { setStatus('导出失败: ' + e.message); return false; });
  }

  function exportJSON() { return exportAs('json'); }
  function exportMD() { return exportAs('md'); }

  // ---------- 上传 / Git / 弹窗 ----------
  function esc(s) {
    if (window.MD && window.MD.escapeHtml) return window.MD.escapeHtml(String(s == null ? '' : s));
    return String(s == null ? '' : s);
  }
  function mval(root, sel) { var el = root.querySelector(sel); return el ? el.value : ''; }
  function msg(root, sel, text) { var el = root.querySelector(sel); if (el) el.textContent = text; }

  // onClose：模态关掉时要停掉的东西（诊断面板的日志轮询就是靠它收尾）。
  // 不传就跟以前一样，什么也不多做。
  function openModal(title, bodyHtml, onOk, okText, onClose) {
    var root = $('modalRoot');
    root.innerHTML =
      '<div class="modal-mask"><div class="modal">' +
      '<div class="modal-head"><span>' + esc(title) + '</span><button class="modal-x" type="button">&times;</button></div>' +
      '<div class="modal-body">' + bodyHtml + '</div>' +
      '<div class="modal-foot"><button class="modal-cancel" type="button">取消</button>' +
      '<button class="modal-ok" type="button">' + esc(okText || '确定') + '</button></div>' +
      '</div></div>';
    var mask = root.querySelector('.modal-mask');
    function close() {
      // 先跑 onClose 再拆 DOM：回调里要读的就是这几个节点（比如停定时器前看一眼复选框）。
      if (onClose) onClose();
      root.innerHTML = '';
    }
    root.querySelector('.modal-x').onclick = close;
    root.querySelector('.modal-cancel').onclick = close;
    mask.addEventListener('click', function (e) { if (e.target === mask) close(); });
    root.querySelector('.modal-ok').onclick = function () { if (onOk) onOk(root, close); else close(); };
    if (onOk === null) { root.querySelector('.modal-cancel').style.display = 'none'; }
    return close;
  }

  function openUpload() {
    var html =
      '<label>选择文件<input type="file" id="upFile" accept=".md,.markdown,.txt,.json"></label>' +
      '<label>目标子目录（相对稿件根，可空）<input type="text" id="upDir" placeholder="如 chapters"></label>' +
      '<label>另存文件名（重命名，留空 = 用原名）<input type="text" id="upRename" placeholder="如 ch01.md"></label>' +
      '<label class="chk"><input type="checkbox" id="upOver"> 同名文件存在时覆盖</label>' +
      '<div id="upMsg" class="modal-msg"></div>';
    openModal('上传稿件 (MD/JSON)', html, function (root, close) {
      var f = root.querySelector('#upFile').files[0];
      if (!f) { msg(root, '#upMsg', '请先选择文件'); return; }
      var fd = new FormData();
      fd.append('file', f);
      fd.append('dir', mval(root, '#upDir'));
      fd.append('rename', mval(root, '#upRename'));
      fd.append('overwrite', root.querySelector('#upOver').checked ? 'true' : 'false');
      api('/api/upload', { method: 'POST', body: fd }).then(function (r) { return r.json(); })
        .then(function (res) { setStatus('已上传 ' + res.path); close(); loadFileList(); })
        .catch(function (e) { msg(root, '#upMsg', e.message); });
    }, '上传');
  }

  function gitStatusPanel() {
    api('/api/git/status').then(function (r) { return r.json(); }).then(function (d) {
      if (!d.isRepo) { setStatus('当前稿件目录不是 Git 仓库'); return; }
      var changes = d.changes || [];
      var rows = changes.map(function (c) {
        return '<tr><td>' + esc(c.status) + '</td><td>' + esc(c.file) + '</td></tr>';
      }).join('') || '<tr><td colspan="2">工作区干净</td></tr>';
      var recent = (d.recent || '').split('\n').filter(function (x) { return x.trim(); }).map(esc).join('<br>');
      var html =
        '<div class="git-line">当前分支：<b>' + esc(d.branch || '') + '</b>　改动 ' + changes.length + ' 个文件</div>' +
        '<table class="git-table"><thead><tr><th>状态</th><th>文件</th></tr></thead><tbody>' + rows + '</tbody></table>' +
        (recent ? '<div class="git-log"><b>最近提交</b><br>' + recent + '</div>' : '');
      openModal('Git 仓库状态', html, null, '关闭');
    }).catch(function (e) { setStatus('读取 Git 状态失败: ' + e.message); });
  }

  function openNewBranch() {
    api('/api/git/branches').then(function (r) { return r.json(); }).then(function (d) {
      var opts = (d.branches || []).map(function (b) { return '<option value="' + esc(b) + '">' + esc(b) + '</option>'; }).join('');
      var html =
        '<label>新分支名<input type="text" id="nbName" placeholder="如 review/ch01"></label>' +
        '<label>基于<select id="nbFrom"><option value="">当前分支 HEAD</option>' + opts + '</select></label>' +
        '<label class="chk"><input type="checkbox" id="nbCo" checked> 创建后立即切换过去</label>' +
        '<div id="nbMsg" class="modal-msg"></div>';
      openModal('新建 Git 分支', html, function (root, close) {
        var name = mval(root, '#nbName').trim();
        if (!name) { msg(root, '#nbMsg', '分支名不能为空'); return; }
        var body = { name: name, from: mval(root, '#nbFrom'), checkout: root.querySelector('#nbCo').checked };
        api('/api/git/branch', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
          .then(function (r) { return r.json(); }).then(function (res) { setStatus('已创建分支 ' + res.branch); close(); })
          .catch(function (e) { msg(root, '#nbMsg', e.message); });
      }, '创建');
    }).catch(function (e) { setStatus(e.message); });
  }

  function openCheckout() {
    api('/api/git/branches').then(function (r) { return r.json(); }).then(function (d) {
      var opts = (d.branches || []).map(function (b) { return '<option value="' + esc(b) + '">' + esc(b) + '</option>'; }).join('');
      if (!opts) { setStatus('没有可切换的分支'); return; }
      var html = '<label>切换到<select id="ckName">' + opts + '</select></label><div id="ckMsg" class="modal-msg"></div>';
      openModal('切换分支', html, function (root, close) {
        var name = mval(root, '#ckName');
        api('/api/git/checkout', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name: name }) })
          .then(function (r) { return r.json(); }).then(function () { setStatus('已切换到 ' + name); close(); loadFileList(); })
          .catch(function (e) { msg(root, '#ckMsg', e.message); });
      }, '切换');
    }).catch(function (e) { setStatus(e.message); });
  }

  function openCommit() {
    api('/api/git/status').then(function (r) { return r.json(); }).then(function (d) {
      if (!d.isRepo) { setStatus('当前稿件目录不是 Git 仓库'); return; }
      var list = d.changes || [];
      var boxes = list.map(function (c) {
        return '<label class="chk"><input type="checkbox" class="cmFile" value="' + esc(c.file) + '" checked> ' + esc(c.status) + ' ' + esc(c.file) + '</label>';
      }).join('') || '<div class="modal-msg">工作区没有改动</div>';
      var html =
        (gitCred.identitySet
          ? '<div class="git-line">提交身份：<b>' + esc(gitCred.name) + '</b> &lt;' + esc(gitCred.email) +
            '&gt;（存在服务器内存里，只作用于这一条 git 命令）</div>'
          : '<div class="modal-note">没有提交身份：git 会去读仓库 / 全局配置。<b>容器里通常什么都没配，会报 Author identity unknown</b>；' +
            '可以先点 Git 菜单里的「提交身份…」填一份。</div>') +
        '<label>提交信息<textarea id="cmMsg" rows="3" placeholder="如 完成第一章初审"></textarea></label>' +
        '<label class="chk"><input type="checkbox" id="cmAll" checked> 提交全部改动 (git add -A)</label>' +
        '<div class="cm-files">' + boxes + '</div><div id="cmErr" class="modal-msg"></div>';
      openModal('提交变更（分支 ' + (d.branch || '') + '）', html, function (root, close) {
        var m = mval(root, '#cmMsg').trim();
        if (!m) { msg(root, '#cmErr', '提交信息不能为空'); return; }
        var all = root.querySelector('#cmAll').checked;
        var files = [];
        if (!all) { root.querySelectorAll('.cmFile:checked').forEach(function (x) { files.push(x.value); }); }
        api('/api/git/commit', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ message: m, all: all, files: files }) })
          .then(function (r) { return r.json(); }).then(function () { setStatus('已提交'); close(); })
          .catch(function (e) { msg(root, '#cmErr', e.message); });
      }, '提交');
    }).catch(function (e) { setStatus(e.message); });
  }

  // ---------- Git 凭据（手动登录）与远端操作 ----------
  function refreshGitCred() {
    return api('/api/git/cred-status').then(function (r) { return r.json(); })
      .then(function (d) { if (d) { gitCred = d; maybeFillAuthor(); } })
      .catch(function () {})
      .then(refreshGitCloneItem); // 菜单项要看「有没有凭据 + 是不是仓库」，两者都刷新过再判
  }

  // Git 菜单里的「克隆 (clone)…」只在「已配好账户」且「当前稿件目录还不是仓库」时露出来。
  // 服务端有同样的守卫（POST /api/git/clone：是仓库 → 409，目录里已有 .git → 409），
  // 这里只是不让用户点进一条必然失败的路。
  function refreshGitCloneItem() {
    if (!els.gitClone) return Promise.resolve(false);
    return api('/api/git/status').then(function (r) { return r.json(); }).then(function (d) {
      gitIsRepo = !!(d && d.isRepo);
      var show = !!gitCred.configured && !gitIsRepo;
      els.gitClone.hidden = !show;
      return show;
    }).catch(function () {
      els.gitClone.hidden = true; // 问不到就按「不可用」处理，别让用户点了才知道不行
      return false;
    });
  }

  // 登录过 Git（或服务器用 JUST_EDIT_GIT_USER 预置了凭据）就把用户名自动填进「审阅人」框。
  // 只填 空值 和 没改过的默认值 "me"，用户自己写过的名字一律不覆盖。
  var AUTHOR_DEFAULT = 'me';
  function maybeFillAuthor() {
    if (!els.author || !gitCred.configured || !gitCred.username) return false;
    var cur = (els.author.value || '').trim();
    if (cur && cur !== AUTHOR_DEFAULT) return false;
    els.author.value = gitCred.username;
    return true;
  }

  function credHintHtml() {
    if (gitCred.configured) {
      return '<div class="git-line">当前凭据：<b>' + esc(gitCred.username) + '</b>' +
        (gitCred.host ? ' @ ' + esc(gitCred.host) : '') +
        '　来源：' + (gitCred.source === 'env' ? '环境变量' : '服务器内存') + '</div>';
    }
    return '<div class="git-line">未设置凭据：公开远端或已配好 ssh-agent 的 SSH 远端可直接操作；私有 HTTPS 远端请先「Git 登录」。</div>';
  }

  function showGitResult(title, text) {
    openModal(title, '<pre class="git-out">' + esc(text || '（无输出）') + '</pre>', null, '关闭');
  }

  function loadGitRemotes(cb) {
    api('/api/git/remotes').then(function (r) { return r.json(); })
      .then(function (d) { cb((d && d.remotes) || []); })
      .catch(function (e) { setStatus(e.message); });
  }

  function remoteOptions(remotes) {
    return remotes.map(function (m) {
      return '<option value="' + esc(m.name) + '">' + esc(m.name) + ' — ' + esc(m.url || '') + '</option>';
    }).join('');
  }

  function openGitAuth() {
    loadGitRemotes(function (remotes) {
      var html = credHintHtml() +
        '<label>用户名（GitHub 用户名 / 邮箱）<input type="text" id="gaUser" placeholder="如 octocat" autocomplete="off"></label>' +
        '<label>密码或 Personal Access Token<input type="password" id="gaPass" placeholder="建议用最小权限 token" autocomplete="new-password"></label>' +
        '<label>限定 host（可空 = 对所有 host 生效）<input type="text" id="gaHost" placeholder="如 github.com"></label>' +
        '<div class="modal-note" id="gaNote">凭据只存在于本页标签与服务器进程内存：<b>不写入磁盘、不写 .git/config</b>；重启服务或点「清除」即失效。</div>' +
        '<div class="modal-row"><label class="grow">测试远端<select id="gaRemote">' + remoteOptions(remotes) + '</select></label>' +
        '<button type="button" id="gaTest">测试登录</button>' +
        '<button type="button" id="gaClear">清除凭据</button></div>' +
        opProgHtml() +
        '<div id="gaMsg" class="modal-msg"></div>';
      openModal('Git 登录（凭据）', html, function (root, close) {
        var user = mval(root, '#gaUser').trim();
        var pass = mval(root, '#gaPass');
        if (!user || !pass) { msg(root, '#gaMsg', '用户名与密码 / Token 都不能为空'); return; }
        api('/api/git/cred', {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ username: user, password: pass, host: mval(root, '#gaHost').trim() })
        }).then(function (r) { return r.json(); }).then(function (d) {
          gitCred = d;
          var filled = maybeFillAuthor();
          setStatus('已加载 Git 凭据：' + d.username + (filled ? '（审阅人已填入）' : ''));
          close();
          refreshGitCloneItem(); // 有了账户、且当前目录不是仓库 → 「克隆 (clone)…」就该露出来
        }).catch(function (e) { msg(root, '#gaMsg', e.message); });
      }, '保存');

      var test = document.getElementById('gaTest');
      if (test) test.onclick = function () {
        var remote = mval(document, '#gaRemote');
        if (!remote) { msg(document, '#gaMsg', '没有可测试的远端（该仓库未配置 git remote）'); return; }
        test.disabled = true; test.textContent = '探测中…';
        msg(document, '#gaMsg', '');
        resetOpProgress(document);
        // 走同一套进度轮询：ls-remote 也是走网络的 git 命令，凭据不对 / 网络不通时
        // 「转圈 + 一句失败」和推送一样定位不了问题。
        runGitOp('ls-remote', '/api/git/ls-remote', { remote: remote }).then(function (r) {
          if (r.ok) {
            var list = r.body.branches || [];
            var note = document.getElementById('gaNote');
            if (note) note.innerHTML = '登录成功：远端 <b>' + esc(remote) + '</b> 上有 ' + list.length + ' 个分支：' +
              esc(list.slice(0, 8).join(', ')) + (list.length > 8 ? ' …' : '');
            setStatus('凭据可用（' + remote + '）');
          } else {
            msg(document, '#gaMsg', '登录失败：' + gitErrText(r));
          }
          test.disabled = false; test.textContent = '测试登录';
        });
      };

      var clear = document.getElementById('gaClear');
      if (clear) clear.onclick = function () {
        api('/api/git/cred-clear', { method: 'POST' }).then(function (r) { return r.json(); })
          .then(function (d) {
            gitCred = { configured: false, username: '', host: '', source: '' };
            var line = document.querySelector('.git-line');
            if (line) line.textContent = (d && d.note) || '凭据已清除';
            setStatus('已清除 Git 凭据');
            refreshGitCloneItem(); // 没有账户了 → 克隆项收回去
          })
          .catch(function (e) { msg(document, '#gaMsg', e.message); });
      };
    });
  }

  // 提交身份：git commit 需要 user.name / user.email。服务器（尤其容器）里通常两者都没配，
  // git 会直接 `Author identity unknown … unable to auto-detect email address`。
  // 这里填的只存在服务器内存里，提交时以 `-c user.name=… -c user.email=…` 传给那一条命令 ——
  // 不写 .git/config，也不动容器里的全局配置（换镜像就没了，还会影响同一容器里的其它仓库）。
  function openGitIdent() {
    var cur = gitCred || {};
    var html =
      '<label>user.name（提交里显示的作者名，可留空）<input type="text" id="giName" placeholder="留空 = 自动用登录账户名" autocomplete="off" value="' + esc(cur.name || '') + '"></label>' +
      '<label>user.email（必填，它才决定提交归谁）<input type="text" id="giEmail" placeholder="如 you@example.com" autocomplete="off" value="' + esc(cur.email || '') + '"></label>' +
      '<div class="modal-note">只存在于服务器进程内存：提交时以 <code>-c user.name=… -c user.email=…</code> 传给那一条 git 命令，' +
      '<b>不改仓库配置、不改全局配置</b>。name 留空会自动补（先用登录账户名，没有账户时用 email 的 @ 前面那段）；' +
      'email 不猜 —— 猜错要改写历史才能修。两个都留空 = 清除，回到 git 原生行为（读仓库 / 全局配置）。' +
      '想在部署里固化：环境变量 <code>JUST_EDIT_GIT_EMAIL</code>（必需）与 <code>JUST_EDIT_GIT_NAME</code>（可省）。</div>' +
      '<div id="giMsg" class="modal-msg"></div>';
    openModal('提交身份（git commit 用的 user.name / user.email）', html, function (root, close) {
      var name = mval(root, '#giName').trim();
      var email = mval(root, '#giEmail').trim();
      if (!email && name) { msg(root, '#giMsg', '只有 name 不够：email 才决定提交归谁。name 可以留空（会自动补），两个都留空是清除'); return; }
      // 两个都空 → 走服务端「清除身份」那条路
      api('/api/git/ident', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: name, email: email })
      }).then(function (r) { return r.json(); }).then(function (d) {
        gitCred = d;
        close();
        if (!d.identitySet) { setStatus('已清除提交身份（git 会去读仓库 / 全局配置）'); return; }
        var by = d.nameSource === 'account' ? '（name 用了登录账户名）'
          : d.nameSource === 'email-prefix' ? '（name 用了 email 的 @ 前缀）' : '';
        setStatus('提交身份已设为 ' + d.name + ' <' + d.email + '>' + by);
      }).catch(function (e) { msg(root, '#giMsg', e.message); });
    }, '保存');
  }

  // 克隆进度：POST 还挂着的时候，每 800ms 问一次 /api/git/clone-status，把后端的现场
  // （第几步、百分比、最新一行、最近几条输出、已经等了多久）显示在对话框里；
  // 对话框被关掉时也镜像到状态栏 —— 网络卡死时用户要的不是转圈，而是
  // 「到哪一步了 / 多久没新东西了 / 最晚等多久」。
  var clonePoll = null;  // setInterval 句柄
  var cloneAttempt0 = 0; // 发起前看到的 attempt 计数：用它认出「这份现场是不是我刚点的那次」

  function stopClonePoll() {
    if (clonePoll) { clearInterval(clonePoll); clonePoll = null; }
  }

  function fmtDur(ms) {
    var s = Math.max(0, Math.round((ms || 0) / 1000));
    if (s < 60) return s + ' 秒';
    var m = Math.floor(s / 60);
    if (m < 60) return m + ' 分 ' + (s % 60) + ' 秒';
    return Math.floor(m / 60) + ' 小时 ' + (m % 60) + ' 分';
  }

  function renderCloneProgress(st) {
    if (!st || !(st.attempt > cloneAttempt0)) return; // 上一轮留下的现场，别当本轮显示
    var pct = (typeof st.percent === 'number' && st.percent >= 0) ? st.percent : -1;
    var line = st.line || '（git 还没输出进度）';
    if (st.sinceLineMs > 8000) line += '（已经 ' + fmtDur(st.sinceLineMs) + ' 没有新输出）';
    var head = (st.active ? '克隆中：' : '本轮克隆：') + (st.phase || '…') +
      (pct >= 0 ? ' ' + pct + '%' : '') + ' ｜ 已用 ' + fmtDur(st.elapsedMs) +
      (st.timeoutMs ? ' ｜ 上限 ' + fmtDur(st.timeoutMs) : ' ｜ 不限时');
    setStatus(head);
    var box = document.getElementById('gcProg');
    if (!box) return; // 对话框已关：只留状态栏那份
    box.hidden = false;
    var set = function (id, text) { var n = document.getElementById(id); if (n) n.textContent = text; };
    set('gcHead', head);
    set('gcPhase', '当前步骤：' + (st.phase || '…'));
    set('gcPct', pct >= 0 ? pct + '%' : '（git 未给百分比）');
    set('gcLine', line);
    var bar = document.getElementById('gcBar');
    if (bar) {
      bar.style.width = (pct >= 0 ? pct : 6) + '%';
      bar.className = pct >= 0 ? 'gc-bar-fill' : 'gc-bar-fill gc-run';
    }
    var log = document.getElementById('gcLog');
    if (log) {
      var txt = (st.log || []).slice(-8).join('\n');
      log.textContent = txt;
      log.hidden = !txt;
      log.scrollTop = log.scrollHeight;
    }
  }

  function pollCloneStatus() {
    return api('/api/git/clone-status').then(function (r) { return r.json(); })
      .then(renderCloneProgress)
      .catch(function () { /* 轮询本身失败不打扰用户：POST 那条才是结论 */ });
  }

  function resetCloneProgress(root) {
    var box = root.querySelector('#gcProg');
    if (!box) return;
    box.hidden = true;
    ['gcHead', 'gcPhase', 'gcPct', 'gcLine'].forEach(function (id) {
      var n = root.querySelector('#' + id);
      if (n) n.textContent = '';
    });
    var log = root.querySelector('#gcLog');
    if (log) { log.textContent = ''; log.hidden = true; }
    var bar = root.querySelector('#gcBar');
    if (bar) { bar.style.width = '0'; bar.className = 'gc-bar-fill'; }
  }

  // 克隆：把远程仓库装进「当前稿件根目录本身」—— .git 直接落在根目录，不会多套一层与仓库同名的子目录。
  // 后端走 init + remote add + fetch --progress + checkout（不是 `git clone url .`，因为根目录里通常已有稿件，
  // git 会拒绝「目标目录非空」）；已有同名文件时 git 会拒绝检出并列出清单（409），这里原样显示。
  function openClone() {
    var html =
      '<label>远程仓库地址（只支持 http / https 的完整地址）<input type="text" id="gcUrl" placeholder="https://github.com/you/books.git" autocomplete="off"></label>' +
      '<label>分支（留空 = 用远端默认分支；远端分支多又没默认指针时必填）<input type="text" id="gcBranch" placeholder="如 main" autocomplete="off"></label>' +
      '<div class="modal-note">仓库会装进<b>当前稿件根目录</b>（<code>.git</code> 直接建在该目录下），已有的稿件不会被覆盖。' +
      '远端账户用当前已登录的 Git 凭据：<span id="gcWho"></span>。</div>' +
      '<div id="gcProg" class="gc-prog" hidden>' +
      '<div class="gc-head" id="gcHead"></div>' +
      '<div class="gc-prog-head"><span id="gcPhase"></span><span id="gcPct"></span></div>' +
      '<div class="gc-bar"><i id="gcBar" class="gc-bar-fill"></i></div>' +
      '<div class="gc-line" id="gcLine"></div>' +
      '<pre class="gc-log" id="gcLog" hidden></pre>' +
      '</div>' +
      '<div id="gcMsg" class="modal-msg"></div>';
    openModal('克隆远程仓库到当前目录', html, function (root, close) {
      var url = mval(root, '#gcUrl').trim();
      if (!url) { msg(root, '#gcMsg', '请把远程仓库地址填上（https://…）'); return; }
      var body = { url: url, branch: mval(root, '#gcBranch').trim() };
      var ok = root.querySelector('.modal-ok');
      if (ok) { ok.disabled = true; ok.textContent = '克隆中…（仓库大会比较久）'; }
      msg(root, '#gcMsg', '');
      resetCloneProgress(root);
      // 收尾时再读一次状态：一两秒就失败的情况轮询周期内来不及看到，
      // 但「停在哪一步、git 最后说了什么」正是用户最想知道的。
      var settle = function () { stopClonePoll(); return pollCloneStatus(); };
      api('/api/git/clone-status').then(function (r) { return r.json(); }).then(function (st0) {
        cloneAttempt0 = (st0 && typeof st0.attempt === 'number') ? st0.attempt : 0;
        clonePoll = setInterval(pollCloneStatus, 800);
        return api('/api/git/clone', {
          method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
        });
      }).then(function (r) { return r.json(); }).then(function (d) {
        return settle().then(function () {
          close();
          setStatus('已克隆到当前目录（分支 ' + (d.branch || '?') + '，remote=' + (d.remote || 'origin') + '）');
          refreshGitCloneItem(); // 已经是仓库 → 这一项收起，fetch / pull / push 那几项才真能用
          loadFileList();        // 仓库里的稿件是新出现的，稿件列表要重取
          if (d.output) showGitResult('git clone 输出', d.output);
        });
      }).catch(function (e) {
        settle().then(function () {
          msg(root, '#gcMsg', '克隆失败：' + e.message);
          if (ok) { ok.disabled = false; ok.textContent = '开始克隆'; }
        });
      });
    }, '开始克隆');
    var who = document.getElementById('gcWho');
    if (who) {
      who.textContent = gitCred.username
        ? (gitCred.username + (gitCred.host ? ' @ ' + gitCred.host : ''))
        : '（还没有登录，公开仓库能克隆，私有仓库会失败）';
    }
    pollCloneStatus(); // 打开时先取一次：上一轮失败留下的现场能看到，也顺手校准 attempt 基准
  }

  // ---------- 远端操作（push / fetch / pull / 测试登录）的进度 ----------
  // 后端每跑一条走网络的 git 命令，都会把现场（哪条命令、哪一步、最后一行输出、多久没新东西、
  // 已用/上限）记在 GET /api/git/op-status 上，这里每 800ms 取一次，跟克隆那套同一个路子。
  // 为什么非做不可：容器里点「推送」之后，请求可以闷着跑满 5 分钟再回 504，
  // 界面上一路只有「正在推送…」四个字 —— 用户既不知道卡在哪一步，也不知道还要不要等下去。
  var OP_POLL_MS = 800;
  var SILENT_MS = 8000; // 超过这个数没有新输出就明说：八成是网络到不了远端
  var opPoll = null;    // setInterval 句柄
  var opBase = 0;       // 发起前 recent.length 的基准：用它认出「recent 里那条是不是我刚点的这次」
  var opKind = '';      // 本轮发起的操作种类（push / fetch / pull / ls-remote）
  var opCapMs = 0;      // 轮询时看到过的上限：recent 条目里没有这个字段，收尾显示时要借用

  var OP_LABEL = { push: '推送', fetch: '抓取', pull: '拉取', 'ls-remote': '探测远端', clone: '克隆' };

  function stopOpPoll() {
    if (opPoll) { clearInterval(opPoll); opPoll = null; }
  }

  // opView：把一份 op-status 快照折成界面上要显示的那几行；返回 null 表示「这份快照里没有本轮的东西」，
  // 界面上一个字都不改。这道闸是关键：上一轮失败留下的现场会一直躺在 recent 里，
  // 不认基准与种类的话，本轮哪怕在服务端校验阶段就被 400 拒了（一次 git 都没跑），
  // 界面上也会把上一轮的输出当本轮显示出来 —— 那比什么都不显示更糟。
  function opView(snap, base, kind, capMs) {
    if (!snap || !kind) return null;
    var label = OP_LABEL[kind] || kind;
    var a = snap.active;
    if (a && a.kind === kind) {
      var head = '正在' + label + ' (' + kind + ')' + ' ｜ 已用 ' + fmtDur(a.elapsedMs) +
        (a.timeoutMs ? ' ｜ 上限 ' + fmtDur(a.timeoutMs) : ' ｜ 不限时');
      var line = a.line || '（git 还没输出）';
      // 光有「已用 3 分」看不出是在动还是卡住，所以「多久没新东西」单独说一句
      if (a.sinceLineMs > SILENT_MS) {
        line += '（已经 ' + fmtDur(a.sinceLineMs) + ' 没有新输出 —— 很可能是网络到不了远端）';
      }
      return {
        running: true, head: head, capMs: a.timeoutMs || 0,
        step: '当前步骤：' + (a.phase || kind), line: line,
        log: (a.log || []).slice(-8).join('\n')
      };
    }
    // 已经结束的那次：只认本轮基准之后、种类相符的条目（别人的克隆不算本轮）
    var recent = snap.recent || [];
    var mine = null;
    for (var i = recent.length - 1; i >= base; i--) {
      if (recent[i] && recent[i].kind === kind) { mine = recent[i]; break; }
    }
    if (!mine) return null;
    // phase 由后端写进历史条目（克隆那次也有）：现场（active）收了之后，「停在哪一步」就只剩这一份。
    // 标题行里只在失败那次带「停在：」—— 成功的那次没必要问停在哪，说了反而像出过事。
    return {
      running: false,
      head: '本轮' + label + ' (' + kind + ')' +
        (!mine.ok && mine.phase ? ' ｜ 停在：' + mine.phase : '') +
        ' ｜ 已用 ' + fmtDur(mine.durationMs) +
        (capMs ? ' ｜ 上限 ' + fmtDur(capMs) : '') +
        (mine.ok ? ' ｜ 成功' : ' ｜ 失败' + (mine.category ? '（' + mine.category + '）' : '')),
      capMs: 0,
      // brief 是 git 最后那一行：一两秒就失败的操作，「停在哪一步 + git 说了什么」全靠这两样
      step: '最后步骤：' + (mine.phase || mine.kind || kind),
      line: mine.brief || '（git 没有输出）', log: ''
    };
  }

  function renderOpProgress(snap) {
    var v = opView(snap, opBase, opKind, opCapMs);
    if (!v) return;
    if (v.capMs) opCapMs = v.capMs; // 上限只有现场里有，记下来给收尾那次用
    setStatus(v.head); // 对话框被关掉也继续镜像：关掉不等于不想看进度，往往只是想先干点别的
    var box = document.getElementById('opProg');
    if (!box) return; // 对话框已关：只留状态栏那份
    box.hidden = false;
    var set = function (id, text) { var n = document.getElementById(id); if (n) n.textContent = text; };
    set('opHead', v.head);
    set('opStep', v.step);
    set('opLine', v.line);
    var log = document.getElementById('opLog');
    if (log) {
      log.textContent = v.log;
      log.hidden = !v.log;
      if (v.log) log.scrollTop = log.scrollHeight;
    }
  }

  function pollOpStatus() {
    return api('/api/git/op-status').then(function (r) { return r.json(); })
      .then(renderOpProgress)
      .catch(function () { /* 轮询本身失败不打扰用户：POST 那条才是结论 */ });
  }

  // 进度区：复用对话框里 gc-prog / gc-head / gc-line / gc-log 那套配色与字号，
  // 只是没有百分比条 —— 后端对 push / fetch / pull 拿不到 git 的百分比，画一条假进度比不画更坏。
  function opProgHtml() {
    return '<div id="opProg" class="gc-prog" hidden>' +
      '<div class="gc-head" id="opHead"></div>' +
      '<div class="gc-prog-head"><span id="opStep"></span></div>' +
      '<div class="gc-line" id="opLine"></div>' +
      '<pre class="gc-log" id="opLog" hidden></pre>' +
      '</div>';
  }

  function resetOpProgress(root) {
    var box = root.querySelector('#opProg');
    if (!box) return;
    box.hidden = true;
    ['opHead', 'opStep', 'opLine'].forEach(function (id) {
      var n = root.querySelector('#' + id);
      if (n) n.textContent = '';
    });
    var log = root.querySelector('#opLog');
    if (log) { log.textContent = ''; log.hidden = true; }
  }

  // category → 一句「下一步怎么办」。后端已经把 git 的原话分类好了，但用户要的不是原话，
  // 是「我该改哪个设置 / 该先做什么」。没见过的分类不给提示（宁可不多说，也别瞎指路）。
  var GIT_HINT = {
    timeout: '跑满了上限被中止：多半是容器到不了这个远端（GitHub 在部分网络下会这样）。' +
      '可以调大服务器环境变量 JUST_EDIT_GIT_REMOTE_TIMEOUT（如 30m），或先确认容器能否访问该 host。',
    busy: '已经有另一个 Git 操作在跑，等它结束再试。',
    auth: '凭据不对或没配对这个 host：先「Git 登录」，注意 GitHub 已不支持密码，要用 token。',
    network: '连不上远端或中途断开：检查容器网络 / DNS / 代理。',
    conflict: '远端拒绝或本地有冲突：通常需要先 fetch/pull 再推。',
    'ref-missing': '远端上没有这个分支或引用：核对分支名（留空 = 当前分支），必要时先推一次建立它。',
    identity: '服务器里没有提交身份：点 Git 菜单里的「提交身份…」填 user.name / user.email。'
  };

  function gitHint(category) { return GIT_HINT[category] || ''; }

  // 失败文案：正文 + 分类指引（分两行，.modal-msg 允许换行）
  function gitErrText(f) {
    var t = (f && f.message) || '请求失败';
    var hint = gitHint(f && f.category);
    return hint ? t + '\n→ ' + hint : t;
  }

  // 一次远端操作的完整跑法：记 recent 基准 → 挂轮询 → POST → 收尾再读一次现场。
  // 收尾那次读不能省：一两秒就失败的操作落不进 800ms 的轮询周期，
  // 可「停在哪一步、git 说了什么」恰恰是这种失败里用户唯一能拿来自救的信息。
  // 返回 { ok, body } 或 { ok:false, message, category }，调用方只管显示，不必碰定时器。
  function runGitOp(kind, url, body) {
    opKind = kind;
    opCapMs = 0;
    var settle = function () { stopOpPoll(); return pollOpStatus(); };
    return api('/api/git/op-status').then(function (r) { return r.json(); }).then(function (s0) {
      opBase = ((s0 && s0.recent) || []).length;
      opPoll = setInterval(pollOpStatus, OP_POLL_MS);
      return api(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    }).then(function (r) { return r.json(); })
      .then(function (d) {
        return settle().then(function () { return { ok: true, body: d || {} }; });
      })
      .catch(function (e) {
        return settle().then(function () {
          return { ok: false, message: (e && e.message) || String(e), category: (e && e.category) || '' };
        });
      });
  }

  // 进行中把确定按钮按下去：既防连点两次（后端会回 409 busy，但那条文案对用户是噪声），
  // 也让「点了没动静」变成「按钮写着推送中…」—— 本次报障的一半就是「完全没反应」。
  function armOpButton(root, text) {
    var ok = root.querySelector('.modal-ok');
    if (!ok) return null;
    ok.disabled = true;
    ok.textContent = text;
    return ok;
  }

  function openFetch() {
    loadGitRemotes(function (remotes) {
      if (!remotes.length) { setStatus('该仓库没有配置远端 (git remote)'); return; }
      var html = credHintHtml() +
        '<label>远端<select id="ftRemote">' + remoteOptions(remotes) + '</select></label>' +
        '<label class="chk"><input type="checkbox" id="ftPrune"> 同时清理已删除的远端分支 (--prune)</label>' +
        opProgHtml() +
        '<div id="ftMsg" class="modal-msg"></div>';
      openModal('抓取 (git fetch)', html, function (root, close) {
        var body = { remote: mval(root, '#ftRemote'), prune: root.querySelector('#ftPrune').checked };
        var ok = armOpButton(root, '抓取中…');
        msg(root, '#ftMsg', '');
        resetOpProgress(root);
        runGitOp('fetch', '/api/git/fetch', body).then(function (r) {
          if (r.ok) {
            close();
            setStatus('已抓取');
            showGitResult('git fetch 输出', r.body.output);
            return;
          }
          msg(root, '#ftMsg', gitErrText(r));
          if (ok) { ok.disabled = false; ok.textContent = '抓取'; }
        });
      }, '抓取');
    });
  }

  function openPull() {
    loadGitRemotes(function (remotes) {
      if (!remotes.length) { setStatus('该仓库没有配置远端 (git remote)'); return; }
      var html = credHintHtml() +
        '<label>远端<select id="plRemote">' + remoteOptions(remotes) + '</select></label>' +
        '<label>分支（留空 = 该远端的默认分支）<input type="text" id="plBranch" placeholder="如 main"></label>' +
        '<label class="chk"><input type="checkbox" id="plRebase"> 以 rebase 方式拉取 (git pull --rebase)</label>' +
        '<div class="modal-note">拉取会改写稿件文件；若编辑器里有未保存内容，请先保存。</div>' +
        opProgHtml() +
        '<div id="plMsg" class="modal-msg"></div>';
      openModal('拉取 (git pull)', html, function (root, close) {
        if (state.dirty && !confirm('当前稿件有未保存改动，拉取后会被覆盖，继续？')) return;
        var body = { remote: mval(root, '#plRemote'), branch: mval(root, '#plBranch').trim(), rebase: root.querySelector('#plRebase').checked };
        var ok = armOpButton(root, '拉取中…');
        msg(root, '#plMsg', '');
        resetOpProgress(root);
        runGitOp('pull', '/api/git/pull', body).then(function (r) {
          if (r.ok) {
            close();
            setStatus('已拉取');
            showGitResult('git pull 输出', r.body.output);
            loadFileList().then(function () { if (state.path) loadFile(state.path); });
            return;
          }
          msg(root, '#plMsg', gitErrText(r));
          if (ok) { ok.disabled = false; ok.textContent = '拉取'; }
        });
      }, '拉取');
    });
  }

  function openPush() {
    Promise.all([
      api('/api/git/remotes').then(function (r) { return r.json(); }),
      api('/api/git/status').then(function (r) { return r.json(); })
    ]).then(function (res) {
      var remotes = (res[0] && res[0].remotes) || [];
      var st = res[1] || {};
      if (!remotes.length) { setStatus('该仓库没有配置远端 (git remote)'); return; }
      var html = credHintHtml() +
        '<label>远端<select id="psRemote">' + remoteOptions(remotes) + '</select></label>' +
        '<label>分支（留空 = 当前分支）<input type="text" id="psBranch" placeholder="' + esc(st.branch || '当前分支') + '"></label>' +
        '<label class="chk"><input type="checkbox" id="psUp"> 建立上游跟踪 (--set-upstream)</label>' +
        opProgHtml() +
        '<div id="psMsg" class="modal-msg"></div>';
      openModal('推送 (git push)', html, function (root, close) {
        var body = { remote: mval(root, '#psRemote'), branch: mval(root, '#psBranch').trim(), setUpstream: root.querySelector('#psUp').checked };
        var ok = armOpButton(root, '推送中…');
        msg(root, '#psMsg', '');
        resetOpProgress(root);
        runGitOp('push', '/api/git/push', body).then(function (r) {
          if (r.ok) {
            close();
            setStatus('已推送');
            showGitResult('git push 输出', r.body.output);
            return;
          }
          msg(root, '#psMsg', gitErrText(r));
          if (ok) { ok.disabled = false; ok.textContent = '推送'; }
        });
      }, '推送');
    }).catch(function (e) { setStatus(e.message); });
  }

  // ---------- 服务器日志 / 诊断 ----------
  // 「点了推送页面没反应」这类问题，光看界面回答不了：得看到服务器那侧有没有操作在跑、
  // 上一次远端操作停在哪一步、以及日志里 [git] 那几行。三块放一个模态里 ——
  // 不用进容器，也不用 docker logs。
  var DG_POLL_MS = 2000; // 日志增量刷新的节奏；服务端把 /api/logs 算「轮询路径」，不会为它写访问日志，所以这么刷不脏日志
  var DG_FIRST = 200;    // 打开时先取最近这么多行
  var DG_STEP = 500;     // 之后按游标增量取（服务端 limit 的上限也是 500）
  var DG_KEEP = 400;     // 界面上最多留这么多行，再多就从头上裁掉
  var diagPoll = null;   // 刷新定时器
  var diagSince = 0;     // /api/logs 的游标：只要 seq 比它新的行
  var diagLines = [];    // 已经显示在 <pre> 里的行

  function stopDiagPoll() { if (diagPoll) { clearInterval(diagPoll); diagPoll = null; } }

  function clipText(s, n) {
    s = String(s == null ? '' : s);
    return s.length > n ? s.slice(0, n) + '…' : s;
  }

  // fmtAt：后端给的是 RFC3339（UTC），界面按本机时区显示 时:分:秒 —— 要跟 docker logs 对齐时，
  // 容器与浏览器常常不在一个时区，这里刻意只显示时分秒，把「差几小时」这种干扰挡在门外。
  function fmtAt(iso) {
    if (iso == null || iso === '') return ''; // new Date(null) 是 1970 年，会显示成莫名其妙的一个时刻
    var d = new Date(iso);
    if (isNaN(d.getTime())) return String(iso); // 认不出来就原样给出去，别把信息抹成空白
    var p2 = function (n) { return (n < 10 ? '0' : '') + n; };
    return p2(d.getHours()) + ':' + p2(d.getMinutes()) + ':' + p2(d.getSeconds());
  }

  // 当前在跑的那次操作（含克隆，它的现场另在 clone-status，但 op-status 会带 cloneActive）。
  function diagActiveText(snap) {
    var a = snap && snap.active;
    if (a) {
      var label = OP_LABEL[a.kind] || a.kind || '操作';
      var t = '正在' + label + ' (' + (a.kind || '?') + ')：远端 ' + (a.remote || '—') +
        (a.branch ? ' 分支 ' + a.branch : '') +
        ' ｜ 步骤 ' + (a.phase || a.kind || '?') +
        ' ｜ 已用 ' + fmtDur(a.elapsedMs) +
        (a.timeoutMs ? ' ｜ 上限 ' + fmtDur(a.timeoutMs) : ' ｜ 不限时') +
        ' ｜ ' + (a.line || '（git 还没输出）');
      if (a.sinceLineMs > SILENT_MS) {
        t += '（已经 ' + fmtDur(a.sinceLineMs) + ' 没有新输出 —— 很可能是网络到不了远端）';
      }
      return t;
    }
    if (snap && snap.cloneActive) return '正在克隆（已用 ' + fmtDur(snap.cloneElapsedMs) + '）';
    return '没有正在进行的 Git 操作';
  }

  // recent 是时间正序（最新在末尾），界面上倒过来：排查时要先看到刚发生的那一次。
  // 这里拼 HTML，所有字段一律 esc()：brief 是 git 的原话，什么都有可能。
  function diagRecentHtml(recent) {
    var list = (recent || []).slice().reverse();
    if (!list.length) {
      return '<div class="diag-empty">还没有 Git 远端操作记录：跑一次推送 / 抓取 / 拉取 / 测试登录，这里就有了。</div>';
    }
    var rows = list.map(function (m) {
      var who = esc((m && m.remote) || '—') + (m && m.branch ? ' / ' + esc(m.branch) : '');
      var res = (m && m.ok) ? '成功' : '失败' + (m && m.category ? '（' + esc(m.category) + '）' : '');
      return '<tr>' +
        '<td class="diag-at">' + esc(fmtAt(m && m.startedAt)) + '</td>' +
        '<td>' + esc(OP_LABEL[(m && m.kind) || ''] || (m && m.kind) || '?') + '</td>' +
        '<td class="diag-phase">' + esc((m && m.phase) || '—') + '</td>' +
        '<td>' + who + '</td>' +
        '<td class="diag-dur">' + esc(fmtDur(m && m.durationMs)) + '</td>' +
        '<td class="' + (m && m.ok ? 'diag-ok' : 'diag-bad') + '">' + res + '</td>' +
        '<td class="diag-brief">' + esc(clipText(m && m.brief, 160)) + '</td>' +
        '</tr>';
    }).join('');
    return '<table class="git-table diag-table"><thead><tr>' +
      '<th>时间</th><th>操作</th><th>最后一步</th><th>远端 / 分支</th><th>用时</th><th>结果</th>' +
      '<th>git 最后说了什么</th>' +
      '</tr></thead><tbody>' + rows + '</tbody></table>';
  }

  // 一轮日志行怎么显示：text 里往往已经带着 std log 自己的时间戳
  // （形如 "2026/12/19 14:49:23.193101 [git] …"，而且与 docker logs 里那一份一字不差）。
  // 再把 ring 的 at 拼在前面会变成「一行两个时间戳、还差一个时区」，用户只会先问「哪个才是真的」。
  // 所以：行首已有时间戳就原样显示（能直接对 docker logs），没有才补 at。
  function logRowText(at, text) {
    at = at == null ? '' : String(at);
    text = text == null ? '' : String(text);
    if (!at) return text;
    if (/^\d{4}[\/-]\d{2}[\/-]\d{2}[ T]\d{2}:\d{2}(:\d{2})?([.,]\d+)?\s/.test(text)) return text;
    return at + '  ' + text;
  }

  // 一轮刷新：现场 + recent + 日志增量。读不到就保持上一屏 ——
  // 诊断面板自己出毛病时，把已有的信息擦掉是最坏的结果。
  function refreshDiag() {
    if (!document.getElementById('dgRecent')) { stopDiagPoll(); return; } // 模态已被顶掉 / 关掉：定时器顺手停
    var auto = document.getElementById('dgAuto');
    if (auto && !auto.checked) return; // 暂停自动刷新：让这一屏停在原地，方便逐行看
    api('/api/git/op-status').then(function (r) { return r.json(); }).then(function (snap) {
      var a = document.getElementById('dgActive');
      if (a) a.textContent = diagActiveText(snap);
      var t = document.getElementById('dgRecent');
      if (t) t.innerHTML = diagRecentHtml(snap && snap.recent);
      var rm = document.getElementById('dgRecentMeta');
      if (rm) rm.textContent = '最多 20 次 · 最新在最上';
    }).catch(function () {});
    var url = '/api/logs?since=' + diagSince + '&limit=' + (diagLines.length ? DG_STEP : DG_FIRST);
    api(url).then(function (r) { return r.json(); }).then(function (d) {
      var lines = (d && d.lines) || [];
      for (var i = 0; i < lines.length; i++) {
        diagLines.push(logRowText(lines[i] && lines[i].at, lines[i] && lines[i].text));
      }
      if (diagLines.length > DG_KEEP) diagLines = diagLines.slice(diagLines.length - DG_KEEP);
      if (d && typeof d.latest === 'number') diagSince = d.latest; // 游标推进到 latest：下一轮只拿新增的
      var pre = document.getElementById('dgLog');
      if (pre) {
        pre.textContent = diagLines.join('\n') || '（日志为空：日志级别可能比 info 还高，或者还没有请求进来过）';
        pre.scrollTop = pre.scrollHeight; // 日志往下长，停在底部才看得到最新一行
      }
      var m = document.getElementById('dgLogMeta');
      if (m) {
        m.textContent = '级别 ' + ((d && d.level) || '?') + ' · 服务器留最近 ' + ((d && d.kept) || '?') +
          ' 行 · 这里显示 ' + diagLines.length + ' 行 · 时间戳与 docker logs 同口径（服务器本地时间）';
      }
    }).catch(function () {});
  }

  function openDiag() {
    stopDiagPoll(); // 上一轮的定时器（比如面板还开着又从菜单点了一次）先停掉，别叠着刷
    diagSince = 0;
    diagLines = [];
    var html =
      '<div class="modal-note">服务器这侧看到了什么：<b>不用进容器、不用 docker logs</b>。' +
      '推送 / 拉取没反应时，先看第一块有没有操作在跑，再看第二块上一次是什么分类，' +
      '最后在第三块找 <code>[git]</code> 开头的行（里面写了目标 host、带没带凭据、上限多久）。</div>' +
      '<div class="diag-sec">当前在跑的 Git 操作</div>' +
      '<div class="gc-prog" id="dgActive">（正在读取…）</div>' +
      '<div class="diag-sec">最近 Git 远端操作<span class="diag-meta" id="dgRecentMeta"></span></div>' +
      '<div class="diag-recent" id="dgRecent"></div>' +
      '<div class="diag-sec">服务器最近日志' +
      '<label class="chk diag-auto"><input type="checkbox" id="dgAuto" checked> 自动刷新</label>' +
      '<span class="diag-meta" id="dgLogMeta"></span></div>' +
      '<pre class="git-out diag-log" id="dgLog">（正在读取…）</pre>';
    // onClose：关掉模态必须停掉日志轮询，否则界面没了它还在背后每 2 秒打一次接口。
    openModal('服务器日志 / 诊断', html, null, '关闭', stopDiagPoll);
    var wide = document.querySelector('.modal');
    if (wide) wide.classList.add('modal-wide'); // 默认 520px 装不下 recent 表，会把 brief 挤成一列竖字
    var auto = document.getElementById('dgAuto');
    if (auto) auto.onchange = function () { refreshDiag(); }; // 勾回来立刻补一轮，不用干等下一个 2 秒
    refreshDiag();
    diagPoll = setInterval(refreshDiag, DG_POLL_MS);
  }

  function dispatch(act) {
    switch (act) {
      case 'reload': loadFileList(); break;
      case 'upload': openUpload(); break;
      case 'new': newFile(); break;
      case 'save': saveFile(); break;
      case 'export-json': exportJSON(); break;
      case 'export-md': exportMD(); break;
      case 'git-status': gitStatusPanel(); break;
      case 'git-branch': openNewBranch(); break;
      case 'git-checkout': openCheckout(); break;
      case 'git-commit': openCommit(); break;
      case 'git-auth': openGitAuth(); break;
      case 'git-ident': openGitIdent(); break;
      case 'git-clone': openClone(); break;
      case 'git-fetch': openFetch(); break;
      case 'git-pull': openPull(); break;
      case 'git-push': openPush(); break;
      case 'git-diag': openDiag(); break;
    }
  }

  function setupDropdowns() {
    [['ddFile', 'ddFileMenu'], ['ddGit', 'ddGitMenu']].forEach(function (pair) {
      var btn = $(pair[0]), menu = $(pair[1]);
      if (!btn || !menu) return;
      btn.addEventListener('click', function (e) {
        e.stopPropagation();
        var open = menu.classList.contains('show');
        document.querySelectorAll('.dd-menu.show').forEach(function (m) { m.classList.remove('show'); });
        if (!open) menu.classList.add('show');
      });
      menu.addEventListener('click', function (e) {
        var b = e.target.closest('button[data-act]'); if (!b) return;
        menu.classList.remove('show');
        dispatch(b.getAttribute('data-act'));
      });
    });
    document.addEventListener('click', function () {
      document.querySelectorAll('.dd-menu.show').forEach(function (m) { m.classList.remove('show'); });
    });
  }

  // ---------- 选区标注条（横排按钮，贴在选中文字下方） ----------
  // 选中文字就出现，只放五个类型关键字，尽量窄；位置排在选区下沿之下，下方不够就翻到上方，
  // 并随选区 / 滚动 / 窗口变化重新定位，所以不会盖住正在选的文字。
  // 右键（触摸屏上是长按）也用它：有选区时接管原生菜单，没有选区时不管。
  var ANN_TYPES = [
    ['comment', '批注'], ['highlight', '高亮'], ['insert', '增补建议'],
    ['delete', '删除标记'], ['replace', '替换']
  ];
  var ANN_SHORT = { comment: '批注', highlight: '高亮', insert: '增补', delete: '删除', replace: '替换' };
  var selBar = null;
  var selBarTimer = 0;
  var SEL_BAR_GAP = 8;

  function buildSelBar() {
    selBar = document.createElement('div');
    selBar.className = 'sel-bar';
    selBar.setAttribute('role', 'toolbar');
    selBar.setAttribute('aria-label', '给选中的文字打标注');
    ANN_TYPES.forEach(function (t) {
      var b = document.createElement('button');
      b.type = 'button';
      b.setAttribute('data-type', t[0]);
      b.title = '把选中的文字标为' + t[1];
      b.textContent = ANN_SHORT[t[0]] || t[1];
      selBar.appendChild(b);
    });
    // 关键：pointerdown 不走默认行为，浏览器就不会在按下时先把选区收掉；
    // 顺手再存一份快照，收掉了也还能标到那一段。
    selBar.addEventListener('pointerdown', function (e) {
      e.preventDefault();
      var r = window.Ann.rangeFromSelection(els.preview);
      if (r) { state.sel = r; updateSelHint(); }
    });
    selBar.addEventListener('click', function (e) {
      var b = e.target.closest ? e.target.closest('button[data-type]') : null;
      if (!b) return;
      addAnnotation(b.getAttribute('data-type')); // 里面会清选区，选区没了条也就跟着收起
    });
    document.body.appendChild(selBar);
  }

  // 选区在视口里的包围盒（跨行选区取所有行的并集）
  function selBox() {
    var sel = window.getSelection();
    if (!sel || !sel.rangeCount) return null;
    var rects = sel.getRangeAt(0).getClientRects();
    var left = Infinity, right = -Infinity, top = Infinity, bottom = -Infinity, n = 0;
    for (var i = 0; i < rects.length; i++) {
      var rc = rects[i];
      if (!rc || rc.width === 0) continue;
      n++;
      if (rc.left < left) left = rc.left;
      if (rc.right > right) right = rc.right;
      if (rc.top < top) top = rc.top;
      if (rc.bottom > bottom) bottom = rc.bottom;
    }
    return n ? { left: left, right: right, top: top, bottom: bottom } : null;
  }

  function showSelBar() {
    if (state.mode !== 'preview') { hideSelBar(); return; }
    if (!selBar) buildSelBar();
    var box = selBox();
    if (!box || box.bottom < 0 || box.top > window.innerHeight) { hideSelBar(); return; }
    selBar.classList.add('show'); // 先显示才能量出宽高
    var w = selBar.offsetWidth, h = selBar.offsetHeight;
    var top = box.bottom + SEL_BAR_GAP;
    if (top + h > window.innerHeight - 8) { // 下面放不下就翻到选区上方
      var above = box.top - SEL_BAR_GAP - h;
      top = above >= 8 ? above : Math.max(8, window.innerHeight - h - 8);
    }
    var cx = (box.left + box.right) / 2;
    selBar.style.left = Math.max(8, Math.min(cx - w / 2, window.innerWidth - w - 8)) + 'px';
    selBar.style.top = top + 'px';
  }

  function hideSelBar() { if (selBar) selBar.classList.remove('show'); }

  // 拖动选区时 selectionchange 会连着触发，隔一小会儿再定位，省得一边选一边跳
  function scheduleSelBar() {
    if (selBarTimer) clearTimeout(selBarTimer);
    selBarTimer = setTimeout(function () { selBarTimer = 0; showSelBar(); }, 120);
  }

  // ---------- 绑定 ----------
  function bind() {
    els.btnLoad.onclick = function () { loadFile(els.fileSel.value); };
    els.btnPrevFile.onclick = function () { stepFile(-1); };
    els.btnNextFile.onclick = function () { stepFile(1); };
    els.btnNew.onclick = newFile;
    els.btnSave.onclick = saveFile;
    els.btnMode.onclick = function () {
      if (state.mode === 'edit') { renderPreview(); }
      setMode(state.mode === 'edit' ? 'preview' : 'edit');
    };
    els.btnFind.onclick = toggleFind;
    els.btnCloseFind.onclick = toggleFind;
    els.btnFindNext.onclick = findNext;
    els.btnReplace.onclick = replaceOne;
    els.btnReplaceAll.onclick = replaceAll;
    els.btnAnnotate.onclick = function () { addAnnotation(); }; // 不包一层的话 MouseEvent 会被当成 type 传进去
    els.btnExportJson.onclick = exportJSON;
    els.btnExportMd.onclick = exportMD;
    setupDropdowns();

    els.source.addEventListener('input', function () { state.dirty = true; markDirty(); });
    document.addEventListener('keydown', function (e) {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 's') { e.preventDefault(); saveFile(); }
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'f') {
        e.preventDefault();
        if (els.findPanel.style.display === 'none') toggleFind();
        else els.findInput.focus();
      }
    });
    // 预览区点击：先认稿件内跳转（相对链接），否则认标注 -> 选中侧栏对应卡片
    els.preview.addEventListener('click', function (e) {
      var link = e.target.closest ? e.target.closest('a[data-md-link]') : null;
      if (link) { e.preventDefault(); openRelativeLink(link.getAttribute('href')); return; }
      var id = window.Ann.annIdFromEvent(els.preview, e);
      if (!id) return;
      var card = els.annList.querySelector('[data-id="' + id + '"]');
      if (card) { card.classList.add('active'); card.scrollIntoView({ block: 'nearest' }); setTimeout(function () { card.classList.remove('active'); }, 1200); }
    });
    // 选中文字就记一份快照：之后切类型、点按钮、触摸屏上选区被收掉都不影响标注落点
    document.addEventListener('selectionchange', onSelectionChange);
    // 右键（触摸屏上是长按）：有选区就交给标注条，没选区交给浏览器原生菜单
    els.preview.addEventListener('contextmenu', function (e) {
      var r = window.Ann.rangeFromSelection(els.preview);
      if (!r || state.mode !== 'preview') return;
      state.sel = r;
      updateSelHint();
      e.preventDefault();
      showSelBar();
    });
    document.addEventListener('keydown', function (e) { if (e.key === 'Escape') hideSelBar(); });
    // 滚动 / 改窗口大小时选区还在原地，标注条跟着挪位置，而不是直接关掉
    window.addEventListener('resize', scheduleSelBar);
    window.addEventListener('scroll', scheduleSelBar, true);
    window.addEventListener('beforeunload', function (e) { if (state.dirty) { e.preventDefault(); e.returnValue = ''; } });
    if (els.frp) els.frp.onclick = openFrpcStatus; // 点顶栏徽标看 frp 详情
  }

  function init() {
    cacheEls();
    setupTheme();
    setupMenuAlpha();
    if (els.loginForm) {
      els.loginForm.addEventListener('submit', function (e) {
        e.preventDefault(); // 表单不真的提交，登录走 fetch，凭据才进得来
        attemptLogin();
      });
    }
    // 先问服务器要不要登录（/api/auth-status 不要凭据）。要登录就只挂遮罩，
    // 下面的绑定、稿件加载一概不做 —— 「没登录就打不开主界面」是这么保证的，
    // 而且就算硬去调接口，那边也只有 401。
    fetch('/api/auth-status')
      .then(function (r) { return r.json(); })
      .then(function (d) {
        if (d && d.required) {
          state.authRequired = true;
          showLogin('');
          setStatus('请先登录');
          return;
        }
        startApp();
      })
      .catch(function () {
        // 问不到（老服务器没这个接口之类）就按不需要登录继续；
        // 真需要的话后面任何一次 api() 都会因 401 把遮罩挂回来。
        startApp();
      });
  }

  // startApp 是「已经可以干活」之后的初始化：绑定事件、拉稿件列表。
  function startApp() {
    booted = true;
    bind();
    setMode('preview');
    els.findPanel.style.display = 'none';
    els.source.style.display = 'none';
    refreshGitCred();
    refreshFrpc();
    // 持续监听 frp 连线状态；标签页在后台时不轮询，省点开销
    setInterval(function () { if (!document.hidden) refreshFrpc(); }, FRP_POLL_MS);
    loadFileList().then(function () {
      var first = els.fileSel.querySelector('option[value]:not([value=""])');
      if (first) loadFile(first.value);
    });
  }

  // 挂在 window 上的只读把手：jsunit 那一层（jsunit/app-gitops.test.cjs）只测这几个不碰 DOM 的纯函数。
  // 判定「这份现场算不算本轮」「这个分类该补哪句指引」「recent 表怎么拼」都在这儿，
  // 它们最容易写错，也最容易在改文案时被改坏；要真 DOM 才能验的行为一概交给 e2e 的真浏览器。
  window.JE = {
    fmtDur: fmtDur,
    opView: opView,          // 一次 op-status 快照 → 界面上要显示的那几行（null = 与本轮无关）
    gitHint: gitHint,        // category → 一句「下一步怎么办」
    gitErrText: gitErrText,  // 失败正文 + 指引
    clipText: clipText,
    fmtAt: fmtAt,
    diagActiveText: diagActiveText,  // 诊断面板第一块
    diagRecentHtml: diagRecentHtml,  // 诊断面板第二块（已按字段 esc）
    logRowText: logRowText,          // 诊断面板第三块：一行日志怎么落进 <pre>
    frpView: frpView,                // frpc 快照 → 顶栏徽标的文案与配色档位
    frpUnprotected: frpUnprotected,  // 隧道在跑 + 没有鉴权 = 徽标进警示态（见 /api/frp/status 的 unprotected）
    frpRiskText: FRP_RISK_TEXT,      // 警示文案本体：界面与测试都按它对齐
    frpRiskFix: FRP_RISK_FIX,        // 一句「怎么修」
    labels: OP_LABEL,
    silentMs: SILENT_MS
  };

  document.addEventListener('DOMContentLoaded', init);
})();
