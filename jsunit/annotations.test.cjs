// jsunit/annotations.test.cjs —— 标注引擎里「不需要真 DOM」的那部分自测。
//
// rangeFromSelection / wrapRange / renderAnnotations 依赖 Selection、TreeWalker、Range.surroundContents，
// 这些在 Node 里造假 DOM 既脆又等于自证，全部交给 e2e/ 的真浏览器去跑（用例 3~8）。
// 这里只钉两件事：点击命中判定（向上找 .ann 祖先、不越过容器）与 textLength 的 UTF-16 计数口径——
// 后者是标注偏移的定义本身，服务端契约里也是按 JS 的 UTF-16 码元下标算的。

const test = require('node:test');
const assert = require('node:assert/strict');
const { loadGlobals } = require('./load.cjs');

const Ann = loadGlobals('annotations.js').Ann;

// fakeNode 造一个只带 annIdFromEvent 会用到的那几个成员的元素替身。
function fakeNode(opts) {
  const cls = opts.cls || [];
  return {
    classList: { contains: function (c) { return cls.indexOf(c) >= 0; } },
    getAttribute: function (name) { return name === 'data-ann-id' ? (opts.id || null) : null; },
    parentElement: opts.parent || null
  };
}

test('annIdFromEvent：点在标注 span 本身上，返回它的 data-ann-id', function () {
  const root = fakeNode({});
  const span = fakeNode({ cls: ['ann', 'ann-highlight'], id: 'a1', parent: root });
  assert.equal(Ann.annIdFromEvent(root, { target: span }), 'a1');
});

test('annIdFromEvent：点在标注内部的子节点上，向上找到标注', function () {
  const root = fakeNode({});
  const span = fakeNode({ cls: ['ann', 'ann-comment'], id: 'a2', parent: root });
  const inner = fakeNode({ cls: ['inner'], parent: span });
  const textish = { classList: undefined, parentElement: inner }; // 文本节点没有 classList
  assert.equal(Ann.annIdFromEvent(root, { target: textish }), 'a2');
});

test('annIdFromEvent：点空白处返回 null，且不会越过容器往上找', function () {
  const body = fakeNode({ cls: ['ann'], id: 'outside-root' });
  const root = fakeNode({ parent: body });
  const p = fakeNode({ cls: ['paragraph'], parent: root });
  assert.equal(Ann.annIdFromEvent(root, { target: p }), null);
});

test('annIdFromEvent：容器自己没有 ann class（只在容器内部判定）', function () {
  const root = fakeNode({ cls: ['preview'] });
  assert.equal(Ann.annIdFromEvent(root, { target: root }), null);
});

test('textLength 按 UTF-16 码元计数：中文 1，emoji 2 —— 标注偏移就是这个口径', function () {
  assert.equal(Ann.textLength({ textContent: '正文一段' }), 4);
  assert.equal(Ann.textLength({ textContent: '👍' }), 2); // 代理对：两个码元，与 JS/浏览器一致
  assert.equal(Ann.textLength({ textContent: '' }), 0);
});

test('renderAnnotations：range 形状不对的条目直接跳过（不炸、不包裹）', function () {
  // 用一个只当占位的假 root：形状不合法的条目根本不该走到 wrapRange，
  // 而 wrapRange 一执行就会因为缺 document 抛错 —— 所以「不抛错」本身就是断言。
  const bad = [
    { id: 'x1', type: 'comment', range: { start: '2', end: 5 } },
    { id: 'x2', type: 'comment', range: { start: 5, end: 5 } },
    { id: 'x3', type: 'comment', range: { start: 7, end: 3 } },
    { id: 'x4', type: 'comment', range: {} }
  ];
  assert.doesNotThrow(function () { Ann.renderAnnotations({ fake: true }, bad); });
});
