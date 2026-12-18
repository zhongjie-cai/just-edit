'use strict';
// fixtures.cjs —— 端到端测试用的夹具稿件与临时目录工具。
// 只放纯文本，不含会被 Markdown 渲染器拆碎的 inline 语法，
// 这样「渲染后纯文本镜像」的字符偏移与段落文本节点一一对应，选区构造才稳定。

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

// ch01.md / concurrent.md / sub/another.md：标题 + 纯文本段落，刻意不含会被渲染器拆碎的
// inline 语法，这样「渲染后纯文本镜像」的字符偏移与段落文本节点一一对应，选区构造才稳定。
// 例外是 unsafe.md：它专门写危险 inline，用来钉渲染器的安全边界（见用例 15）。
const CH01 = [
  '# 第一章 从一份旧稿件说起',
  '',
  '本章先说明这套工具怎么把一份旧稿件读进浏览器，再让审阅人对着稿件正文逐句打标注。稿件从磁盘上读出来以后，稿件里的每一个字符都会被换算成纯文本镜像的偏移量，标注就挂在这份偏移量上，所以只要稿件正文不改，标注就能在下次打开时稳定还原到同一句子上。',
  '',
  '第二段讲编辑。编辑一份稿件时，正文里出现的所有稿件词汇都会参与查找替换；如果同一份稿件被两个人同时打开，后保存的那个人会看到冲突提示，稿件不会被静默覆盖。稿件的编辑状态也会反映在标题栏上，未保存的稿件会在标题后面多出一个星号，提醒还有改动没有落盘。',
  '',
  '第三段讲审阅。多位审阅人在同一份稿件上留下的标注会集中存放在稿件根目录下的隐藏目录里，每条标注都带类型、审阅人、批注内容与时间戳。标注被标记为已解决时不会从稿件里消失，只是换一种显示方式，方便复核的人确认这条意见已经被处理过。',
  '',
  '第四段讲导出。导出审阅结果时，标注会被整理成结构化的审阅文件或者带批注的文档，两种导出都带上稿件路径、审阅人、批注内容与原文引用。若这份稿件后来被改名，导出的文件名也会跟着改名，审阅记录就不会与稿件走散，事后追溯也能对得上号。',
  ''
].join('\n');

const CONCURRENT = [
  '# 并发用例专用稿件',
  '',
  '这份稿件专门用于并发冲突用例：服务端用标注文件的修改时间作为水位，前端每次整表覆盖保存时都会带上自己读到的水位。一旦别处先把这份稿件的标注改动写进磁盘，水位就被推进，本地这次保存就会被挡下来，界面上给出中文提示，要求先重新加载稿件。',
  '',
  '第二段的作用是让预览区有足够的文字可以选中。选区标注条会在选中文字下方八个像素处出现，点上面的类型按钮就会把标注加进本地列表并立刻尝试落盘；落盘被挡下时，本地列表不会回滚，这一点在用例里会被如实记录下来。',
  ''
].join('\n');

const ANOTHER = [
  '# 子目录里的另一份稿件',
  '',
  '这份稿件放在 sub 子目录下，用来确认文件列表会递归列出子目录里的稿件，并且下拉框里的路径是带斜杠的相对路径，加载时也能按这个路径读回原文。',
  ''
].join('\n');

// UNSAFE：正文里写满危险协议写法，专门给「渲染安全」用例（e2e 用例 14）用。
// 这些写法必须按字面文本显示，不能被渲染成可点的锚点或可加载的图片。
const UNSAFE = [
  '# 渲染安全用例',
  '',
  '危险写法一：[坏链](javascript:alert(1))。危险写法二：[数据链](data:text/html;base64,PHNjcmlwdD4=)。危险写法三：[脚本链](vbscript:msgbox(1))。危险写法四：![坏图](javascript:alert(2))。',
  '',
  '正常写法不该受影响：[外链](https://example.com/x) 与 [同目录稿件](ch01.md)。',
  ''
].join('\n');

// WEIRD / CN：这两份的**文件名本身**才是被测对象（正文只是够长够比对）。
//   we;ird.md      —— 文件名里有分号：HTTP quoted-string 里分号是分隔符，服务端要发
//                      filename="we_ird…"（ASCII 兜底，敏感字符换成下划线）+ filename*=UTF-8''we%3Bird…，
//                      前端要优先取后者并 decodeURIComponent；下载名不能退回 we_ird…，更不能被截成 "we"。
//   第一章 稿件.md —— 文件名里有中文和空格：ASCII 兜底会全变成下划线，真名只能从 filename*=UTF-8''… 带回来；
//                      浏览器落盘的文件名必须是原样的中文加空格，不能乱码、不能是 ______。
const WEIRD = [
  '# 文件名带分号的稿件',
  '',
  '这份稿件的用意在文件名而不是正文：服务端要把下载名按 RFC 5987 发出来，前端要从 RFC 5987 那一段取回带分号的真名，浏览器落盘时也不能把分号当分隔符丢掉。正文写这么长是为了导出文件里有内容可比对。',
  ''
].join('\n');

const CN = [
  '# 文件名带中文和空格的稿件',
  '',
  '这份稿件的文件名里既有中文也有空格，专门用来验导出下载名在浏览器里的最终形状：兜底的 ASCII 名会全变成下划线，所以只有 RFC 5987 那一条能把真名带回来；导出正文里也会带上这份稿件的标题，方便比对落盘内容。',
  ''
].join('\n');

const FIXTURES = {
  'ch01.md': CH01,
  'concurrent.md': CONCURRENT,
  'sub/another.md': ANOTHER,
  'unsafe.md': UNSAFE,
  'we;ird.md': WEIRD,
  '第一章 稿件.md': CN
};

// sortedPaths：夹具路径按服务端 /api/files 的排序口径排（Go 按路径字节序，JS 的 < 对 BMP 字符同序）。
// 凡是断 #fileSelect 名单的地方都用它，加夹具时不用到处改断言。
function sortedPaths() {
  return Object.keys(FIXTURES).slice().sort();
}

// 建一个临时稿件根目录并把夹具写进去。返回 { dir, files }。
function createDocsDir(prefix) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), (prefix || 'je-e2e-docs') + '-'));
  for (const rel of Object.keys(FIXTURES)) {
    const abs = path.join(dir, rel.split('/').join(path.sep));
    fs.mkdirSync(path.dirname(abs), { recursive: true });
    fs.writeFileSync(abs, FIXTURES[rel], 'utf8');
  }
  return { dir: dir, files: Object.keys(FIXTURES) };
}

// 临时目录（浏览器 profile、编译产物等）统一放一个父目录下，收尾一次删掉。
function createTempRoot(prefix) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), (prefix || 'je-e2e-run') + '-'));
  return dir;
}

// 删除临时目录：浏览器进程可能晚几十毫秒才放手，重试几轮。
async function removeTempRoot(dir, attempts) {
  if (!dir) return { ok: true, notes: [] };
  const max = attempts || 8;
  const notes = [];
  for (let i = 0; i < max; i++) {
    try {
      fs.rmSync(dir, { recursive: true, force: true, maxRetries: 3 });
      return { ok: true, notes: notes };
    } catch (e) {
      notes.push('第 ' + (i + 1) + ' 次删除失败: ' + e.message);
      await new Promise(function (r) { setTimeout(r, 300); });
    }
  }
  try {
    fs.rmSync(dir, { recursive: true, force: true, maxRetries: 5 });
    return { ok: !fs.existsSync(dir), notes: notes };
  } catch (e) {
    notes.push('最终删除失败: ' + e.message);
    return { ok: false, notes: notes };
  }
}

module.exports = {
  FIXTURES: FIXTURES,
  CH01: CH01,
  CONCURRENT: CONCURRENT,
  ANOTHER: ANOTHER,
  UNSAFE: UNSAFE,
  WEIRD: WEIRD,
  CN: CN,
  sortedPaths: sortedPaths,
  createDocsDir: createDocsDir,
  createTempRoot: createTempRoot,
  removeTempRoot: removeTempRoot
};
