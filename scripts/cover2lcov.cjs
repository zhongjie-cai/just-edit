#!/usr/bin/env node
'use strict';
// scripts/cover2lcov.cjs —— 把本项目自己的覆盖率产物转成 LCOV，给 Coveralls 之类的外部服务用。
//
// 为什么要自己转：Go 只出 -coverprofile（`go tool cover` 只认它），Node 侧我们出的是 V8 精确覆盖率
// 聚合后的 JSON；现成的 gocov2lcov 之类别的工具要在 CI 里 go install，多一个外部依赖就多一次网络抖动。
// 这里只用 Node 内置模块，输出是标准 LCOV tracefile。
//
// 用法（仓库根目录）：
//   node scripts/cover2lcov.cjs --go coverage.out --out coverage-go.lcov
//   node scripts/cover2lcov.cjs --js coverage-js-browser.json --out coverage-js.lcov
//
// 口径：
//   Go：按块落行（块内每一行的命中次数取该块的 count，多个块重叠取较大值）。
//       这与 `go tool cover -html` 给块上色的口径一致；块外的行（包名、import、空行）不出 DA 记录，
//       所以 LF 只统计「被插桩的行」，与 go 的语句覆盖率同一立场。
//   JS：读 e2e 收尾写出的 coverage-js-browser.json，里面已经有「两层都没执行到」的行号集合
//       （uncoveredByBoth），没在集合里的行按命中 1 记。也就是说这是 **jsunit 层 ∪ 浏览器层** 的合并结果。

const fs = require('node:fs');
const path = require('node:path');

const argv = process.argv.slice(2);

function arg(name) {
  const i = argv.indexOf('--' + name);
  return i >= 0 ? argv[i + 1] : null;
}

const goProfile = arg('go');
const jsReport = arg('js');
const out = arg('out');
if ((!goProfile && !jsReport) || !out) {
  console.error('用法: node scripts/cover2lcov.cjs [--go coverage.out] [--js coverage-js-browser.json] --out coverage.lcov');
  process.exit(2);
}

const records = [];

// goBlocksToLines：coverage.out 每行形如
//   github.com/zhongjie-cai/just-edit/git.go:126.42,129.16 3 1
// 冒号后是 startLine.startCol,endLine.endCol，再往后是语句数与命中次数。
function convertGo(file) {
  const modPrefix = /^github\.com\/[^:\s]+\//;   // 去掉模块路径前缀，留仓库相对路径
  const byFile = new Map();                     // 相对路径 -> Map(行号 -> 命中次数)
  const text = fs.readFileSync(file, 'utf8');
  for (const raw of text.split('\n')) {
    const line = raw.trim();
    if (!line || line.indexOf('mode:') === 0) continue;
    const colon = line.indexOf(':');
    if (colon < 0) continue;
    const parts = line.slice(colon + 1).trim().split(/\s+/);
    if (parts.length < 3) continue;
    const count = Number(parts[parts.length - 1]);
    if (!isFinite(count)) continue;
    const range = parts[0].split(',');
    const from = Number(range[0].split('.')[0]);
    const to = Number(range[1].split('.')[0]);
    if (!isFinite(from) || !isFinite(to)) continue;
    const rel = line.slice(0, colon).replace(modPrefix, '').split('/').join(path.sep);
    if (!byFile.has(rel)) byFile.set(rel, new Map());
    const lines = byFile.get(rel);
    for (let ln = from; ln <= to; ln++) {
      lines.set(ln, Math.max(lines.get(ln) || 0, count));
    }
  }
  for (const rel of Array.from(byFile.keys()).sort()) {
    const lines = byFile.get(rel);
    let lh = 0;
    const da = [];
    for (const ln of Array.from(lines.keys()).sort(function (a, b) { return a - b; })) {
      const hits = lines.get(ln);
      if (hits > 0) lh++;
      da.push('DA:' + ln + ',' + hits);
    }
    records.push({ sf: rel.split(path.sep).join('/'), da: da, lf: lines.size, lh: lh });
  }
}

// convertJs：coverage-js-browser.json 里每个文件有 countedLines / uncoveredLines / uncoveredByBoth。
// uncoveredByBoth 是「jsunit 与浏览器两层都没碰到」的行；其余有内容的行按命中 1 记。
function convertJs(file) {
  const j = JSON.parse(fs.readFileSync(file, 'utf8'));
  for (const f of (j.files || [])) {
    const srcPath = path.join('static', 'js', f.file);
    if (!fs.existsSync(srcPath)) {
      console.error('跳过 ' + f.file + '：找不到 ' + srcPath);
      continue;
    }
    const src = fs.readFileSync(srcPath, 'utf8').split('\n');
    const skip = new Set(f.uncoveredByBoth || f.uncoveredLines || []);
    const da = [];
    let lf = 0;
    let lh = 0;
    for (let ln = 1; ln <= src.length; ln++) {
      if (String(src[ln - 1]).trim() === '') continue;   // 空行不插桩，与本地统计口径一致
      lf++;
      const hit = skip.has(ln) ? 0 : 1;
      if (hit > 0) lh++;
      da.push('DA:' + ln + ',' + hit);
    }
    records.push({ sf: 'static/js/' + f.file, da: da, lf: lf, lh: lh });
  }
}

if (goProfile) convertGo(goProfile);
if (jsReport) convertJs(jsReport);

const lines = [];
for (const r of records) {
  lines.push('TN:');
  lines.push('SF:' + r.sf);
  for (const d of r.da) lines.push(d);
  lines.push('LF:' + r.lf);
  lines.push('LH:' + r.lh);
  lines.push('end_of_record');
}
fs.writeFileSync(out, lines.join('\n') + '\n');

let lf = 0;
let lh = 0;
for (const r of records) { lf += r.lf; lh += r.lh; }
console.log('已写出 ' + out + '：' + records.length + ' 个源文件，可执行行 ' + lf + '，命中 ' + lh +
  '（' + (lf ? (lh * 100 / lf).toFixed(2) : '0.00') + '%）');
