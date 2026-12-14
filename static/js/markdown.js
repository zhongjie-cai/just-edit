// markdown.js —— 轻量 Markdown 渲染器（面向长篇书稿，够用的子集）。
// 支持：标题、粗体/斜体、行内代码、围栏代码块、引用、有序/无序列表、
//       分割线、链接、图片、段落。输出带 data-src 的行级锚点，便于回溯。
// 不依赖任何第三方库，纯前端可用。
(function (global) {
  'use strict';

  function escapeHtml(s) {
    return s.replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }

  // 行内解析：先转义，再替换行内语法。代码/链接内部不再二次处理关键字符。
  function inline(text) {
    var out = escapeHtml(text);
    // 行内代码
    out = out.replace(/`([^`]+)`/g, function (m, code) {
      return '<code>' + code + '</code>';
    });
    // 粗斜体 -> 粗体 -> 斜体
    out = out.replace(/\*\*\*([^*]+)\*\*\*/g, '<strong><em>$1</em></strong>');
    out = out.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
    out = out.replace(/(^|[^*])\*([^*\n]+)\*/g, '$1<em>$2</em>');
    out = out.replace(/~~([^~]+)~~/g, '<del>$1</del>');
    // 图片 ![alt](src)
    out = out.replace(/!\[([^\]]*)\]\(([^)\s]+)(?:\s+&quot;([^&]*)&quot;)?\)/g,
      function (m, alt, src, title) {
        return '<img src="' + src + '" alt="' + alt + '"' + (title ? ' title="' + title + '"' : '') + '>';
      });
    // 链接 [text](href)
    // 外链（http/https/mailto/tel/协议相对）新窗口打开；#锚点页内跳转；
    // 其余相对路径打上 data-md-link，交给 app.js 解析成稿件路径后在预览区打开，
    // 不再让浏览器拿它去拼 HTTP 服务的根路径（那样必然 404）。
    out = out.replace(/\[([^\]]+)\]\(([^)\s]+)(?:\s+&quot;([^&]*)&quot;)?\)/g,
      function (m, txt, href, title) {
        var t = title ? ' title="' + title + '"' : '';
        if (/^(?:https?:|mailto:|tel:|\/\/)/i.test(href)) {
          return '<a href="' + href + '" target="_blank" rel="noopener"' + t + '>' + txt + '</a>';
        }
        if (href.charAt(0) === '#') {
          return '<a href="' + href + '"' + t + '>' + txt + '</a>';
        }
        return '<a href="' + href + '" data-md-link="1"' + t + '>' + txt + '</a>';
      });
    // 换行（行尾两个空格 = <br>）
    out = out.replace(/ {2,}$/gm, '<br>');
    return out;
  }

  // 块级解析
  function render(src) {
    if (src == null) return '';
    var lines = String(src).replace(/\r\n?/g, '\n').split('\n');
    var html = [];
    var i = 0;
    var para = [];

    function flushPara() {
      if (para.length) {
        html.push('<p>' + inline(para.join('\n')) + '</p>');
        para = [];
      }
    }

    while (i < lines.length) {
      var line = lines[i];

      // 围栏代码块 ```
      var fence = line.match(/^```(\w*)\s*$/);
      if (fence) {
        flushPara();
        var lang = fence[1] || '';
        var buf = [];
        i++;
        while (i < lines.length && !/^```\s*$/.test(lines[i])) {
          buf.push(lines[i]);
          i++;
        }
        i++; // 跳过结束围栏
        html.push('<pre class="codeblock" data-lang="' + escapeHtml(lang) + '"><code>' +
          escapeHtml(buf.join('\n')) + '</code></pre>');
        continue;
      }

      // 空行 -> 段落结束
      if (/^\s*$/.test(line)) {
        flushPara();
        i++;
        continue;
      }

      // 标题 #..######
      var h = line.match(/^(#{1,6})\s+(.*)$/);
      if (h) {
        flushPara();
        var lvl = h[1].length;
        html.push('<h' + lvl + ' id="h-' + i + '">' + inline(h[2]) + '</h' + lvl + '>');
        i++;
        continue;
      }

      // 分割线
      if (/^\s*([-*_])\s*(\1\s*){2,}$/.test(line)) {
        flushPara();
        html.push('<hr>');
        i++;
        continue;
      }

      // 引用
      if (/^\s*>/.test(line)) {
        flushPara();
        var q = [];
        while (i < lines.length && /^\s*>/.test(lines[i])) {
          q.push(lines[i].replace(/^\s*>\s?/, ''));
          i++;
        }
        html.push('<blockquote>' + inline(q.join('\n')) + '</blockquote>');
        continue;
      }

      // 无序列表 - * +
      if (/^\s*[-*+]\s+/.test(line)) {
        flushPara();
        var ul = [];
        while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
          ul.push('<li>' + inline(lines[i].replace(/^\s*[-*+]\s+/, '')) + '</li>');
          i++;
        }
        html.push('<ul>' + ul.join('') + '</ul>');
        continue;
      }

      // 有序列表 1. 2.
      if (/^\s*\d+\.\s+/.test(line)) {
        flushPara();
        var ol = [];
        while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
          ol.push('<li>' + inline(lines[i].replace(/^\s*\d+\.\s+/, '')) + '</li>');
          i++;
        }
        html.push('<ol>' + ol.join('') + '</ol>');
        continue;
      }

      // 普通段落累加
      para.push(line);
      i++;
    }
    flushPara();
    return html.join('\n');
  }

  global.MD = { render: render, escapeHtml: escapeHtml };
})(window);
