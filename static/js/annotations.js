// annotations.js —— 审阅标注引擎。
// 核心思想：用"渲染后纯文本镜像"的绝对字符偏移定位一段选区。
// 绝对偏移只与可见文本序列有关，与是否已包裹 <span> 无关，
// 因此在同一份稿件内容不变时，标注可稳定持久化与还原。
(function (global) {
  'use strict';

  // 收集容器内所有文本节点（跳过已经包裹的标注外壳内层，避免重复计数）。
  function textNodes(root) {
    var walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
      acceptNode: function (n) {
        if (!n.parentElement) return NodeFilter.FILTER_REJECT;
        // 已在标注 span 内的文本，其内容仍属于纯文本镜像，照常计入。
        return n.nodeValue.length ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_REJECT;
      }
    });
    var arr = [];
    var n;
    while ((n = walker.nextNode())) arr.push(n);
    return arr;
  }

  // 把 (container, offset) 端点转换成相对 root 纯文本序列的绝对偏移。
  function absOffset(root, container, offset) {
    var r = document.createRange();
    r.selectNodeContents(root);
    try {
      r.setEnd(container, offset);
    } catch (e) {
      return root.textContent.length;
    }
    return r.toString().length;
  }

  // 由 DOM Selection 得到 {start, end, text}。无有效选区返回 null。
  function rangeFromSelection(root) {
    var sel = global.getSelection();
    if (!sel || sel.isCollapsed || sel.rangeCount === 0) return null;
    var range = sel.getRangeAt(0);
    if (!root.contains(range.commonAncestorContainer)) return null;
    var start = absOffset(root, range.startContainer, range.startOffset);
    var end = absOffset(root, range.endContainer, range.endOffset);
    if (start > end) { var t = start; start = end; end = t; }
    if (start === end) return null;
    return { start: start, end: end, text: sel.toString() };
  }

  // 在 root 内按 [start,end) 包裹一个标注 span（跨文本节点安全，逆序处理）。
  function wrapRange(root, start, end, ann) {
    var nodes = textNodes(root);
    var pos = 0;
    var segs = [];
    for (var k = 0; k < nodes.length; k++) {
      var node = nodes[k];
      var len = node.nodeValue.length;
      var nStart = pos, nEnd = pos + len;
      if (nEnd > start && nStart < end) {
        segs.push({
          node: node,
          a: Math.max(start, nStart) - nStart,
          b: Math.min(end, nEnd) - nStart
        });
      }
      pos = nEnd;
    }
    // 逆序：先包裹靠后的段，避免靠前节点被 DOM 改写后引用/偏移失效。
    for (var s = segs.length - 1; s >= 0; s--) {
      var seg = segs[s];
      var r = document.createRange();
      try {
        r.setStart(seg.node, seg.a);
        r.setEnd(seg.node, seg.b);
      } catch (e) { continue; }
      var span = document.createElement('span');
      span.className = 'ann ann-' + ann.type;
      span.setAttribute('data-ann-id', ann.id);
      if (ann.note) span.setAttribute('title', ann.note);
      try {
        r.surroundContents(span);
      } catch (e) {
        // 兜底：surroundContents 失败时手动搬移。
        var frag = r.extractContents();
        span.appendChild(frag);
        r.insertNode(span);
      }
    }
  }

  // 依据标注列表，在干净的 root 上还原全部高亮。
  function renderAnnotations(root, list) {
    list.forEach(function (a) {
      if (typeof a.range.start !== 'number' || typeof a.range.end !== 'number') return;
      if (a.range.start >= a.range.end) return;
      wrapRange(root, a.range.start, a.range.end, {
        id: a.id, type: a.type, note: a.note
      });
    });
  }

  // 点击某个标注 span 时返回其 ann-id。
  function annIdFromEvent(root, evt) {
    var el = evt.target;
    while (el && el !== root) {
      if (el.classList && el.classList.contains('ann')) return el.getAttribute('data-ann-id');
      el = el.parentElement;
    }
    return null;
  }

  global.Ann = {
    rangeFromSelection: rangeFromSelection,
    renderAnnotations: renderAnnotations,
    annIdFromEvent: annIdFromEvent,
    textLength: function (root) { return root.textContent.length; }
  };
})(window);
