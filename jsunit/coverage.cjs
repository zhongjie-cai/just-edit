// jsunit/coverage.cjs —— 把 NODE_V8_COVERAGE 落盘的原始 V8 覆盖率，汇总成 static/js 每个文件的行 / 函数覆盖率。
//
// 为什么要自己算：`node --test --experimental-test-coverage` 的人读表格不能拿去卡门槛，
// 而 CI 里我们想要一个能失败的东西。这里读的是同一份底层数据（V8 精确覆盖率），
// 只是自己按「行」重新聚合，所以数字与 Node 的报表同量级、口径写死在下面。
//
// 用法：
//   NODE_V8_COVERAGE=coverage-js-raw node --test jsunit/markdown.test.cjs jsunit/annotations.test.cjs
//   node jsunit/coverage.cjs coverage-js-raw [--write]     # --write 额外落一份 coverage-js.json
//
// 口径：
//   行覆盖 = 该行里至少有一个字符落在「count>0 的最内层执行区间」内 / **有内容的行数**
//            （空行不进分母：V8 的执行区间止于行尾换行之前，空行没有可判定的字符；
//             注释行落在所属区间里，所以只有从没执行过的函数体会被算成未覆盖）。
//   函数覆盖 = 根区间 count>0 的函数数 / 函数总数。

'use strict';

const fs = require('node:fs');
const path = require('node:path');

// 各文件的下限。刻意留了余量：这些数不是「理想值」，而是「比这低就是有人删了用例或改坏了实现」。
// 本机实测：markdown.js 行 100.00% / 函数 100%；annotations.js 行 33.94% / 函数 60%。
// markdown.js 是纯函数渲染器，jsunit 层把它打满；annotations.js 剩下的都是 DOM 路径
// （选区、TreeWalker、Range.surroundContents），那部分由 e2e 浏览器层测（那边 93.58%），
// 两层合并后 annotations.js 与 markdown.js 都是 100%。
const FLOORS = {
  'markdown.js': { lines: 95, funcs: 100 },
  'annotations.js': { lines: 30, funcs: 50 }
};

function normKey(url) {
  let u = String(url || '');
  if (u.startsWith('file://')) u = u.slice(7);
  try { u = decodeURIComponent(u); } catch (e) { /* 已经是可读路径 */ }
  u = u.replace(/\//g, path.sep);
  const i = u.lastIndexOf(path.sep + 'js' + path.sep);
  if (u.indexOf(path.sep + 'static' + path.sep) < 0 || i < 0) return null;
  return path.basename(u);
}

// paintFile 把一个文件的所有执行区间投影到「每字符命中次数」上：
// 外层区间先涂、内层后涂（排序保证内层覆盖外层），于是每个字符拿到的是最内层那个 count。
function paintFile(entries, srcLen) {
  const hits = new Int32Array(srcLen).fill(-1); // -1 = 没被任何区间覆盖
  const all = [];
  for (const fn of entries) for (const r of fn.ranges) all.push(r);
  all.sort(function (a, b) { return a.startOffset - b.startOffset || b.endOffset - a.endOffset; });
  for (const r of all) {
    const s = Math.max(0, Math.min(srcLen, r.startOffset));
    const e = Math.max(0, Math.min(srcLen, r.endOffset));
    for (let i = s; i < e; i++) hits[i] = r.count;
  }
  return hits;
}

function mergeInto(store, file, entries) {
  const srcPath = path.join(__dirname, '..', 'static', 'js', file);
  const src = fs.readFileSync(srcPath, 'utf8');
  const prev = store[file];
  if (!prev) {
    store[file] = { src, hits: paintFile(entries, src.length), funcs: {} };
  } else {
    const next = paintFile(entries, prev.src.length);
    for (let i = 0; i < next.length; i++) {
      if (next[i] > 0 || prev.hits[i] <= 0) prev.hits[i] = Math.max(prev.hits[i], next[i]);
    }
  }
  // 函数级：根区间（range[0]）count>0 就算这个函数被调用过；多个进程取并集。
  for (const fn of entries) {
    const key = fn.functionName + '@' + (fn.ranges[0] ? fn.ranges[0].startOffset : 0);
    const ran = (fn.ranges[0] && fn.ranges[0].count > 0) || store[file].funcs[key] === true;
    store[file].funcs[key] = ran;
  }
}

function main() {
  const dir = process.argv[2];
  const wantWrite = process.argv.indexOf('--write') >= 0;
  if (!dir || !fs.existsSync(dir)) {
    console.error('用法: node jsunit/coverage.cjs <NODE_V8_COVERAGE 目录> [--write]');
    process.exit(2);
  }
  const store = {};
  for (const f of fs.readdirSync(dir)) {
    if (!f.endsWith('.json')) continue;
    const j = JSON.parse(fs.readFileSync(path.join(dir, f), 'utf8'));
    for (const s of (j.result || [])) {
      const key = normKey(s.url);
      if (!key) continue;
      mergeInto(store, key, s.functions || []);
    }
  }
  const files = Object.keys(store).sort();
  if (!files.length) {
    console.error('目录里没找到 static/js 的覆盖率条目，检查 NODE_V8_COVERAGE 是否真的生效：' + dir);
    process.exit(2);
  }

  const report = {};
  const bad = [];
  console.log('JS 覆盖率（来源：jsunit 的 node --test，V8 精确覆盖率聚合）');
  console.log('文件                行 %     函数 %   未覆盖行');
  for (const file of files) {
    const rec = store[file];
    const srcLines = rec.src.split('\n');
    // 每行的字符区间：用 src 直接切，行覆盖率按「该行是否存在 count>0 的字符」判定
    let off = 0;
    const uncoveredLines = [];
    let coveredLines = 0;
    let countedLines = 0;
    for (let ln = 0; ln < srcLines.length; ln++) {
      const start = off;
      const end = off + srcLines[ln].length;
      off = end + 1; // 跳过换行符
      // 空行不进分母：V8 的执行区间止于行尾换行之前，空行没有任何字符可判定。
      if (srcLines[ln].trim() === '') continue;
      countedLines++;
      let hit = false;
      for (let i = start; i < end; i++) {
        if (rec.hits[i] > 0) { hit = true; break; }
      }
      if (hit) coveredLines++;
      else uncoveredLines.push(ln + 1);
    }
    const linePct = (coveredLines * 100 / countedLines);
    const funcKeys = Object.keys(rec.funcs);
    const funcHit = funcKeys.filter(function (k) { return rec.funcs[k]; }).length;
    const funcPct = funcKeys.length ? (funcHit * 100 / funcKeys.length) : 100;
    report[file] = {
      lines: Number(linePct.toFixed(2)), coveredLines: coveredLines, countedLines: countedLines,
      totalLines: srcLines.length,
      funcs: Number(funcPct.toFixed(2)), coveredFuncs: funcHit, totalFuncs: funcKeys.length,
      uncoveredLines: uncoveredLines
    };
    console.log(
      file.padEnd(20) + ' ' +
      linePct.toFixed(2).padStart(6) + '  ' +
      funcPct.toFixed(2).padStart(7) + '   ' +
      (uncoveredLines.length ? compactRanges(uncoveredLines) : '—')
    );
    const floor = FLOORS[file];
    if (floor) {
      if (linePct < floor.lines) bad.push(file + ' 行覆盖 ' + linePct.toFixed(2) + '% < 下限 ' + floor.lines + '%');
      if (funcPct < floor.funcs) bad.push(file + ' 函数覆盖 ' + funcPct.toFixed(2) + '% < 下限 ' + floor.funcs + '%');
    }
  }
  if (wantWrite) {
    const out = path.join(__dirname, '..', 'coverage-js.json');
    fs.writeFileSync(out, JSON.stringify({ generatedBy: 'jsunit/coverage.cjs', files: report }, null, 2));
    console.log('已写出：' + out);
  }
  if (bad.length) {
    console.error('覆盖率低于下限：\n  ' + bad.join('\n  '));
    process.exit(1);
  }
  console.log('覆盖率下限检查通过。');
}

// compactRanges 把行号压成 "10-21 25-33" 这种好读的写法。
function compactRanges(list) {
  const out = [];
  let a = list[0], b = list[0];
  for (let i = 1; i <= list.length; i++) {
    if (i < list.length && list[i] === b + 1) { b = list[i]; continue; }
    out.push(a === b ? String(a) : a + '-' + b);
    if (i < list.length) { a = list[i]; b = list[i]; }
  }
  return out.join(' ');
}

main();
