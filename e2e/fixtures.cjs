'use strict';
// fixtures.cjs —— 端到端测试用的夹具稿件与临时目录工具。
// 只放纯文本，不含会被 Markdown 渲染器拆碎的 inline 语法，
// 这样「渲染后纯文本镜像」的字符偏移与段落文本节点一一对应，选区构造才稳定。

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const cp = require('node:child_process');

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
      // 第一轮先直接删；删不动就把权限放开再来（Git 夹具留下的只读对象 / 0555 目录是最常见的来源）。
      if (i > 0) makeTreeWritable(dir);
      fs.rmSync(dir, { recursive: true, force: true, maxRetries: 3 });
      return { ok: true, notes: notes };
    } catch (e) {
      notes.push('第 ' + (i + 1) + ' 次删除失败: ' + e.message);
      await new Promise(function (r) { setTimeout(r, 300); });
    }
  }
  try {
    makeTreeWritable(dir);
    fs.rmSync(dir, { recursive: true, force: true, maxRetries: 5 });
    return { ok: !fs.existsSync(dir), notes: notes };
  } catch (e) {
    notes.push('最终删除失败: ' + e.message);
    return { ok: false, notes: notes };
  }
}

// ---------------- Git 夹具（用例 23：单文件 diff 面板） ----------------
// 稿件根目录里临时 `git init` + 一次提交，用完必须 removeGitDir 把 .git 删掉。
// 走的是本机 PATH 里的真 git（用例 17 本来就已经在调它：git init / remote add / fetch），
// 所以这里不装任何依赖、也不伪造 git 输出。
// gitRun 跑一条命令；非 0 退出就把 stderr 原样带进异常，失败信息才有用。
function gitRun(dir, args) {
  const r = cp.spawnSync('git', ['-C', dir].concat(args), { encoding: 'utf8' });
  if (r.error) throw new Error('跑不了本机 git（' + args.join(' ') + '）：' + r.error.message);
  if (r.status !== 0) {
    throw new Error('git ' + args.join(' ') + ' 退出码 ' + r.status + '：' +
      String(r.stderr || r.stdout || '').trim().slice(0, 400));
  }
  return String(r.stdout || '').trim();
}

// gitInitRepo：init + 一次「把目录里现有内容全提交」的基线提交。
// 提交身份写在这份临时仓库自己的配置里（删 .git 就一起没了），绝不碰用户的全局 gitconfig；
// commit.gpgsign=false 是给「本机配了 GPG 签名」的开发者兜底，不然 commit 会卡在签名上。
// 基线里连 .just-edit（标注目录）一起提交，好让 git status 一开始是干净的 ——
// 之后表里出现的每一行都是用例自己造的。
function gitInitRepo(dir) {
  const out = gitRun(dir, ['init', '-q']);
  gitRun(dir, ['config', 'user.name', 'just-edit e2e']);
  gitRun(dir, ['config', 'user.email', 'e2e@example.invalid']);
  gitRun(dir, ['add', '-A']);
  gitRun(dir, ['-c', 'commit.gpgsign=false', 'commit', '-q', '-m', 'e2e 基线提交']);
  return { branch: gitRun(dir, ['rev-parse', '--abbrev-ref', 'HEAD']), init: String(out || '').trim() };
}

// makeTreeWritable：把一棵树的权限放开，好让后面的 rmSync 删得动。
// 两条坑要分开处理：
//   - Windows：只读位会让 rmSync 撞 EPERM，所以要把文件的可写位加上；
//   - Linux / macOS：**目录必须保留可执行位**才能进去 unlink。把目录也压成 0666 在 Windows 上看不出问题
//     （NTFS 上没有 Unix 执行位），在 Linux 上却会让删 .git 与删临时目录都变成 EACCES。
// 所以：目录给 0777、文件给 0666；目录先 chmod 再往里走（否则进去不了）；符号链接只看自己、不动目标。
function makeTreeWritable(dir) {
  try { fs.chmodSync(dir, 0o777); } catch (e) { /* 动不了就等下一轮删除再说 */ }
  let entries = [];
  try { entries = fs.readdirSync(dir, { withFileTypes: true }); } catch (e) { return; }
  for (const e of entries) {
    const p = path.join(dir, e.name);
    if (e.isSymbolicLink()) {
      try { fs.lchmodSync && fs.lchmodSync(p, 0o777); } catch (err) { /* 多数平台不支持，忽略 */ }
      continue;
    }
    if (e.isDirectory()) { makeTreeWritable(p); continue; }
    try { fs.chmodSync(p, 0o666); } catch (err) { /* 同上 */ }
  }
}

// removeGitDir：删掉 .git。git 的松散对象是只读位（0444），对象目录也可能是 0555，
// 所以先把整棵树的权限按上面那条规则放开再删，删不动就重试几轮。
async function removeGitDir(dir, attempts) {
  const g = path.join(dir, '.git');
  const max = attempts || 6;
  const notes = [];
  for (let i = 0; i < max; i++) {
    if (!fs.existsSync(g)) return { ok: true, notes: notes };
    makeTreeWritable(g);
    try {
      fs.rmSync(g, { recursive: true, force: true, maxRetries: 3 });
    } catch (e) {
      notes.push('第 ' + (i + 1) + ' 次删 .git 失败: ' + e.message);
    }
    if (!fs.existsSync(g)) return { ok: true, notes: notes };
    await new Promise(function (r) { setTimeout(r, 300); });
  }
  return { ok: !fs.existsSync(g), notes: notes };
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
  removeTempRoot: removeTempRoot,
  gitRun: gitRun,
  gitInitRepo: gitInitRepo,
  removeGitDir: removeGitDir
};
