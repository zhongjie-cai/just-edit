// jsunit/load.cjs —— 把 static/js 下的浏览器脚本装进一个干净的 vm 上下文里取出来。
//
// 为什么不用 jsdom / 任何 npm 包：这个项目的原则是零第三方依赖，测试也一样。
// markdown.js / annotations.js 都是 `(function (global) { ... })(window)` 的写法，
// 所以只要给 vm 一个 `window` 空对象就能拿到它们挂在上面的 MD / Ann。
// 需要真 DOM 的部分（选区、包裹 span）不在这个层测，交给 e2e/ 里的真浏览器。

const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const STATIC_JS = path.resolve(__dirname, '..', 'static', 'js');

// loadGlobals 执行某个浏览器脚本，返回它写入 window 的那堆全局（例如 { MD: {...} }）。
// stubs：需要额外挂进上下文的全局。app.js 这类 IIFE 最后一行就碰 DOM
// （document.addEventListener('DOMContentLoaded', init)），不挂个空壳根本装不进去。
// 这里给的是「让它装完」用的空壳，不是假 DOM：被测的仍然只能是它挂到 window 上、
// 完全不读不写节点的纯函数（见 app-gitops.test.cjs），要真 DOM 的行为一律归 e2e。
function loadGlobals(name, stubs) {
  const file = path.join(STATIC_JS, name);
  const code = fs.readFileSync(file, 'utf8');
  const sandbox = { window: {} };
  // console 也透传给 vm：脚本里将来加日志时，测试里看得见而不是吞掉。
  sandbox.console = console;
  Object.assign(sandbox, stubs || {});
  vm.createContext(sandbox);
  vm.runInContext(code, sandbox, { filename: file });
  return sandbox.window;
}

module.exports = { loadGlobals, STATIC_JS };
