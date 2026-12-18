'use strict';
// cdp.cjs —— 极小的 Chrome DevTools Protocol 客户端 + 进程/端口/HTTP 工具。
// 只允许 Node 内置模块（node:http / node:net / node:child_process）与 Node ≥21 的内置 WebSocket。
// 不做任何用例逻辑，run.cjs 才是入口。

const http = require('node:http');
const net = require('node:net');
const { spawnSync } = require('node:child_process');

const DEFAULT_CMD_TIMEOUT_MS = 20000;

function sleep(ms) {
  return new Promise(function (resolve) { setTimeout(resolve, ms); });
}

// ---------------- CDP 客户端 ----------------

class CdpClient {
  constructor(ws, label) {
    this.label = label || 'cdp';
    this.ws = ws;
    this.nextId = 1;
    this.pending = new Map(); // id -> {resolve, reject, timer, method}
    this.handlers = new Map(); // event -> [fn]
    this.closed = false;
    this.closeInfo = null;

    const self = this;
    ws.addEventListener('message', function (ev) { self._dispatch(String(ev.data)); });
    ws.addEventListener('close', function (ev) {
      self.closed = true;
      self.closeInfo = 'websocket closed (' + (ev.reason || ('code ' + ev.code)) + ')';
      for (const p of self.pending.values()) {
        clearTimeout(p.timer);
        p.reject(new Error(self.label + ': ' + self.closeInfo + ' while waiting ' + p.method));
      }
      self.pending.clear();
    });
    ws.addEventListener('error', function (ev) {
      const msg = (ev && ev.error && ev.error.message) || (ev && ev.message) || 'websocket error';
      for (const p of self.pending.values()) {
        clearTimeout(p.timer);
        p.reject(new Error(self.label + ': ' + msg + ' while waiting ' + p.method));
      }
      self.pending.clear();
    });
  }

  _dispatch(text) {
    let msg;
    try { msg = JSON.parse(text); } catch (e) { return; }
    if (msg && typeof msg.id === 'number') {
      const p = this.pending.get(msg.id);
      if (!p) return;
      this.pending.delete(msg.id);
      clearTimeout(p.timer);
      if (msg.error) {
        p.reject(new Error(p.method + ' 失败: ' + ((msg.error && msg.error.message) || JSON.stringify(msg.error))));
      } else {
        p.resolve(msg.result || {});
      }
      return;
    }
    if (msg && typeof msg.method === 'string') {
      const list = this.handlers.get(msg.method);
      if (!list) return;
      for (const fn of list.slice()) {
        try { fn(msg.params || {}, msg); } catch (e) { /* 事件处理器里不许抛 */ }
      }
    }
  }

  send(method, params, timeoutMs) {
    if (this.closed) return Promise.reject(new Error(this.label + ': ' + (this.closeInfo || 'websocket closed')));
    const id = this.nextId++;
    const payload = JSON.stringify({ id: id, method: method, params: params || {} });
    const limit = timeoutMs || DEFAULT_CMD_TIMEOUT_MS;
    const self = this;
    return new Promise(function (resolve, reject) {
      const timer = setTimeout(function () {
        self.pending.delete(id);
        reject(new Error(self.label + ': ' + method + ' 超时（' + limit + 'ms）'));
      }, limit);
      self.pending.set(id, { resolve: resolve, reject: reject, timer: timer, method: method });
      try {
        self.ws.send(payload);
      } catch (e) {
        clearTimeout(timer);
        self.pending.delete(id);
        reject(new Error(self.label + ': 发送 ' + method + ' 失败: ' + e.message));
      }
    });
  }

  // 订阅事件；重复订阅同一个事件会叠加。返回取消订阅函数。
  on(event, fn) {
    if (!this.handlers.has(event)) this.handlers.set(event, []);
    this.handlers.get(event).push(fn);
    const self = this;
    return function off() {
      const list = self.handlers.get(event) || [];
      const i = list.indexOf(fn);
      if (i >= 0) list.splice(i, 1);
    };
  }

  // 等一个事件（一次性）。超时给明确错误。
  waitForEvent(event, timeoutMs, label) {
    const limit = timeoutMs || DEFAULT_CMD_TIMEOUT_MS;
    const self = this;
    return new Promise(function (resolve, reject) {
      let done = false;
      const off = self.on(event, function (params) {
        if (done) return;
        done = true;
        clearTimeout(timer);
        off();
        resolve(params || {});
      });
      const timer = setTimeout(function () {
        if (done) return;
        done = true;
        off();
        reject(new Error(self.label + ': 等事件 ' + (label || event) + ' 超时（' + limit + 'ms）'));
      }, limit);
    });
  }

  // 在页内执行一段「async 函数体」，await + return 都可用；返回值按 JSON 取回。
  evaluateFn(body, timeoutMs) {
    const expression = '(async function(){\n' + body + '\n})()';
    const self = this;
    return this.send('Runtime.evaluate', {
      expression: expression,
      awaitPromise: true,
      returnByValue: true,
      userGesture: true
    }, timeoutMs).then(function (res) {
      if (res.exceptionDetails) {
        const d = res.exceptionDetails;
        const detail = (d.exception && (d.exception.description || d.exception.value)) || d.text || '页内代码抛异常';
        throw new Error(self.label + ': 页内代码异常: ' + detail);
      }
      if (res.result && res.result.subtype === 'error') {
        throw new Error(self.label + ': 页内代码异常: ' + ((res.result && res.result.description) || 'error'));
      }
      return res.result ? res.result.value : undefined;
    });
  }

  // 轮询页内条件（条件是一段 async 函数体，返回真值即成功）。超时给明确失败信息。
  async waitForFn(body, timeoutMs, label) {
    const limit = timeoutMs || 10000;
    const deadline = Date.now() + limit;
    let lastError = null;
    while (Date.now() < deadline) {
      try {
        const v = await this.evaluateFn(body, Math.min(10000, limit));
        if (v) return v;
      } catch (e) {
        lastError = e; // 重载等瞬间的失败不放弃轮询
      }
      await sleep(50);
    }
    const extra = lastError ? '（最后一次尝试: ' + lastError.message + '）' : '';
    throw new Error(this.label + ': 等待条件超时（' + limit + 'ms）: ' + label + extra);
  }

  close() {
    try { this.ws.close(); } catch (e) { /* 已经关了 */ }
  }
}

// 用内置 WebSocket 连 CDP 端点。
function cdpConnect(wsUrl, label, timeoutMs) {
  const limit = timeoutMs || 15000;
  return new Promise(function (resolve, reject) {
    let settled = false;
    let client = null;
    let ws;
    try {
      ws = new WebSocket(wsUrl);
    } catch (e) {
      reject(new Error('WebSocket 连接失败 (' + wsUrl + '): ' + e.message));
      return;
    }
    const timer = setTimeout(function () {
      if (settled) return;
      settled = true;
      try { ws.close(); } catch (e) { /* noop */ }
      reject(new Error('WebSocket 连接超时（' + limit + 'ms）: ' + wsUrl));
    }, limit);
    ws.addEventListener('open', function () {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      client = new CdpClient(ws, label || 'cdp');
      resolve(client);
    });
    ws.addEventListener('error', function (ev) {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      const msg = (ev && ev.error && ev.error.message) || (ev && ev.message) || 'unknown';
      reject(new Error('WebSocket 连接失败 (' + wsUrl + '): ' + msg));
    });
  });
}

// ---------------- 本地 HTTP（只连 127.0.0.1） ----------------

function httpRequest(url, opts) {
  const options = opts || {};
  return new Promise(function (resolve, reject) {
    let u;
    try { u = new URL(url); } catch (e) { reject(new Error('bad url: ' + url)); return; }
    const req = http.request({
      hostname: u.hostname,
      port: u.port,
      path: u.pathname + u.search,
      method: options.method || 'GET',
      headers: options.headers || {}
    }, function (res) {
      const chunks = [];
      res.on('data', function (c) { chunks.push(c); });
      res.on('end', function () {
        const text = Buffer.concat(chunks).toString('utf8');
        resolve({ status: res.statusCode || 0, headers: res.headers || {}, text: text });
      });
    });
    req.on('error', reject);
    req.setTimeout(options.timeoutMs || 15000, function () {
      req.destroy(new Error('HTTP 超时: ' + url));
    });
    if (options.body !== undefined && options.body !== null) req.write(options.body);
    req.end();
  });
}

async function httpJson(url, opts) {
  const res = await httpRequest(url, opts);
  let data = null;
  try { data = JSON.parse(res.text); } catch (e) { /* 调用方自己看 status/text */ }
  return { status: res.status, headers: res.headers, text: res.text, data: data };
}

// 轮询直到某个 URL 返回 2xx（用来确认被测服务 / DevTools 端口起来了）。
async function waitForHttp(url, timeoutMs, label) {
  const limit = timeoutMs || 20000;
  const deadline = Date.now() + limit;
  let last = null;
  while (Date.now() < deadline) {
    try {
      const res = await httpRequest(url, { timeoutMs: 4000 });
      if (res.status >= 200 && res.status < 400) return res;
      last = 'HTTP ' + res.status;
    } catch (e) {
      last = e.message;
    }
    await sleep(120);
  }
  throw new Error('等待 ' + (label || url) + ' 就绪超时（' + limit + 'ms）：' + last);
}

// 探一个空闲端口：listen 0 拿到端口后关掉。
function getFreePort(host) {
  const h = host || '127.0.0.1';
  return new Promise(function (resolve, reject) {
    const srv = net.createServer();
    srv.once('error', reject);
    srv.listen(0, h, function () {
      const port = srv.address().port;
      srv.close(function () { resolve(port); });
    });
  });
}

// 杀进程树（Windows: taskkill /T；其它平台: 直接 kill）。
// stdio 一律 ignore：某些受限环境里捕获子进程输出会被拒绝（pipe 会 EPERM）。
function killTree(pid, label) {
  if (!pid) return [];
  const notes = [];
  try {
    if (process.platform === 'win32') {
      const r = spawnSync('taskkill', ['/PID', String(pid), '/T', '/F'], { stdio: 'ignore' });
      if (r && r.status !== 0) notes.push((label || pid) + ': taskkill 退出码 ' + r.status);
    } else {
      // 先按进程组杀（run.cjs 用 detached 起子进程，自成一组，能把 zygote / crashpad 一起收掉）；
      // 不是组长时 -pid 会 ESRCH，退一步按单个 pid 杀。两条都失败才算没杀掉。
      try {
        process.kill(-pid, 'SIGKILL');
      } catch (e1) {
        try {
          process.kill(pid, 'SIGKILL');
        } catch (e2) {
          notes.push((label || pid) + ': 杀进程失败 ' + e2.message + '（组杀: ' + e1.message + '）');
        }
      }
    }
  } catch (e) {
    notes.push((label || pid) + ': 杀进程失败 ' + e.message);
  }
  return notes;
}

module.exports = {
  CdpClient: CdpClient,
  cdpConnect: cdpConnect,
  httpRequest: httpRequest,
  httpJson: httpJson,
  waitForHttp: waitForHttp,
  getFreePort: getFreePort,
  killTree: killTree,
  sleep: sleep
};
