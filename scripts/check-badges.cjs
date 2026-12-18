#!/usr/bin/env node
'use strict';
// scripts/check-badges.cjs —— 核对 README 顶部的覆盖率徽章与实测覆盖率是否一致。
//
// 徽章里的数字是手写进 shields.io 静态 URL 的（不接 Codecov / Coveralls 这类外部服务，
// 免得为了一个图标引入账号、token 与上传步骤）。手写就会过期，所以 CI 里跑这个脚本：
// 数字与实测不一致就直接判红，并打印可以照抄的新徽章行。
//
// 用法（在仓库根目录）：
//   node scripts/check-badges.cjs --go coverage.out                       # Go 整包语句覆盖率
//   node scripts/check-badges.cjs --js coverage-js-browser.json           # JS 合计行覆盖率
//   node scripts/check-badges.cjs --go coverage.out --js coverage-js-browser.json
//
// 口径：
//   Go：`go tool cover -func` 的 total 行（语句覆盖率）。
//   JS：coverage-js-browser.json 里三个文件按行加权后的「合计」列
//       （jsunit 层与浏览器层取并集：某行任一层执行到过即算覆盖）。

const fs = require('node:fs');
const path = require('node:path');

const argv = process.argv.slice(2);

function arg(name) {
  const i = argv.indexOf('--' + name);
  return i >= 0 ? argv[i + 1] : null;
}

const readmePath = arg('readme') || path.resolve(__dirname, '..', 'README.md');
const goProfile = arg('go');
const jsReport = arg('js');

if (!goProfile && !jsReport) {
  console.error('用法: node scripts/check-badges.cjs [--go coverage.out] [--js coverage-js-browser.json]');
  process.exit(2);
}

// colorFor 给徽章挑个与数字相称的颜色，省得每次手改。
function colorFor(pct) {
  if (pct >= 95) return 'brightgreen';
  if (pct >= 85) return 'green';
  if (pct >= 70) return 'yellowgreen';
  if (pct >= 50) return 'yellow';
  return 'orange';
}

function badge(label, pct) {
  const v = pct.toFixed(1);
  return `![${label} 覆盖率](https://img.shields.io/badge/${label}%20coverage-${v}%25-${colorFor(pct)})`;
}

// goTotal 从 Go 覆盖率 profile（`go test -coverprofile` 的产物）自己算出整包语句覆盖率。
// 每行形如：  github.com/…/git.go:126.42,129.16 3 1   →  块范围 语句数 命中次数。
// 口径与 `go tool cover -func` 的 total 一致：命中过的块的语句数之和 / 全部语句数。
// （注意 profile 里没有 total 行，total 是 go tool cover 算出来的，所以这里自己算。）
function goTotal(file) {
  const lines = fs.readFileSync(file, 'utf8').split('\n');
  let mode = 'set';
  let covered = 0;
  let total = 0;
  for (const line of lines) {
    const s = line.trim();
    if (!s) continue;
    if (s.indexOf('mode:') === 0) { mode = s.slice(5).trim(); continue; }
    const parts = s.split(/\s+/);
    if (parts.length < 3) continue;
    const stmts = Number(parts[parts.length - 2]);
    const cnt = Number(parts[parts.length - 1]);
    if (!isFinite(stmts) || !isFinite(cnt)) continue;
    total += stmts;
    if (mode === 'count' || mode === 'atomic') covered += Math.min(stmts, cnt > 0 ? stmts : 0);
    else if (cnt > 0) covered += stmts;
  }
  if (!total) throw new Error(file + ' 里没有可读的块');
  return covered * 100 / total;
}

// jsCombined 把浏览器层报告里的「合计」列按行加权合并成一个数。
function jsCombined(file) {
  const j = JSON.parse(fs.readFileSync(file, 'utf8'));
  let covered = 0;
  let total = 0;
  for (const f of (j.files || [])) {
    const unc = (f.uncoveredByBoth || f.uncoveredLines || []).length;
    covered += f.countedLines - unc;
    total += f.countedLines;
  }
  if (!total) throw new Error(file + ' 里没有可用的行数');
  return covered * 100 / total;
}

function badgeValue(label) {
  // 徽章 URL 里的 label 用 ASCII（README 的链接文字可以是中文），数字后跟 %25。
  const re = new RegExp('img\\.shields\\.io/badge/' + label + '%20coverage-([0-9]+(?:\\.[0-9]+)?)%25-([a-z]+)');
  const m = fs.readFileSync(readmePath, 'utf8').match(re);
  if (!m) return null;
  return { pct: Number(m[1]), color: m[2] };
}

const readme = fs.readFileSync(readmePath, 'utf8');
const problems = [];
const ok = [];

// tol：允许的偏差（百分点）。Go 的 profile 是确定性的，卡到 0.05 等于「逐位一致」；
// JS 的数字来自浏览器 V8，CI 上 Chrome/Chromium 版本与操作系统都跟本机不同，采集到的行集会抖零点几个点，
// 卡太死就是让 CI 因为浏览器版本变红。JS 用 ±1.0：够抓到「徽章写错」和「覆盖率真跌了」，又不会被坑。
function check(label, measured, tol) {
  const shown = badgeValue(label);
  const want = Number(measured.toFixed(1));
  const limit = tol === undefined ? 0.05 : tol;
  if (!shown) {
    problems.push('README 里没找到 ' + label + ' coverage 徽章。应当有一行：\n  ' + badge(label, measured));
    return;
  }
  if (Math.abs(shown.pct - want) > limit) {
    problems.push(
      label + ' 徽章写的是 ' + shown.pct.toFixed(1) + '%，实测 ' + want.toFixed(1) + '%。换成：\n  ' +
      badge(label, measured)
    );
    return;
  }
  // 颜色只在「跟实测档位不符、而且也不是徽章自己那个数该有的颜色」时才报，
  // 免得 JS 那点跨档位的抖动变成假警报（比如实测 84.9 / 徽章 85.1）。
  if (shown.color !== colorFor(want) && shown.color !== colorFor(shown.pct)) {
    problems.push(
      label + ' 徽章颜色 ' + shown.color + ' 与实测 ' + want.toFixed(1) + '% 不配。用：\n  ' +
      badge(label, measured)
    );
    return;
  }
  ok.push(label + ' 徽章 ' + want.toFixed(1) + '% 与实测一致（容差 ' + limit + '）');
}

if (goProfile) check('Go', goTotal(goProfile));
if (jsReport) check('JS', jsCombined(jsReport), 1.0);

if (ok.length) console.log(ok.join('\n'));
if (problems.length) {
  console.error('徽章与实测不一致：\n  ' + problems.join('\n  '));
  console.error('（README 路径：' + readmePath + '）');
  process.exit(1);
}
