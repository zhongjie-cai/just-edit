# build.ps1 —— just-edit 的标准构建脚本（Windows PowerShell / pwsh）。Linux / macOS 侧等价脚本是 build.sh。
#
#   .\build.ps1                          # 默认全跑：check + test + local + linux + docker + save
#   .\build.ps1 -Target check,linux      # 只做代码检查 + 交叉编译 Linux 二进制
#   .\build.ps1 -Target test             # 只跑单元测试（带 -gcflags=all=-l）与覆盖率
#   .\build.ps1 -Target jstest           # 只跑前端 JS 自测（Node 内置 test runner）
#   .\build.ps1 -Target e2e              # 只跑浏览器端到端（本机 Chrome/Edge，无头）
#   .\build.ps1 -Target docker,save -Version 1.2.0
#   .\build.ps1 -Target docker,save -DryRun   # 干跑：只打印将要执行的命令
#
# 版本号只有一个真值：main.go 里的 var version。脚本把它读出来，同一份值同时喂给
# go build -ldflags "-X main.version=…"、docker build --build-arg VERSION、镜像 tag 和归档文件名，
# 所以不会出现「镜像 tag 写 1.4.0、二进制里印的还是 1.3.0」。-Version 可临时覆盖。
[CmdletBinding()]
param(
  [Parameter(Position = 0)][string[]]$Target = @(),
  [string]$Version = '',
  [string]$Image = 'just-edit',
  [string]$OutDir = 'dist',
  [switch]$DryRun
)

$ErrorActionPreference = 'Stop'

function Usage {
  @'
用法: .\build.ps1 [-Target check,test,jstest,local,linux,docker,save] [-Version 版本] [-Image 镜像名] [-OutDir 目录] [-DryRun]

  -Target   check   gofmt 检查 + go vet
            test    单元测试 + 语句覆盖率（go test -gcflags=all=-l，覆盖率写 coverage.out）
            jstest  前端 JS 自测（node --test jsunit/*.test.cjs，只用 Node 内置 test runner）
            e2e     浏览器端到端（node e2e/run.cjs，需要 Node ≥ 21 + 本机 Chrome/Chromium/Edge）
            local   当前平台二进制 -> dist/just-edit-v<版本>-<goos>-<goarch>
            linux   linux/amd64 二进制（CGO_ENABLED=0）-> dist/just-edit-v<版本>-linux-amd64
            docker  构建镜像 <镜像名>:<版本>（--build-arg VERSION 注入版本号）
            save    docker save -> dist/<镜像名基名>.v<版本>.tar（镜像不存在时先构建）
            all     check/test/jstest/local/linux/docker/save（不含 e2e：它要本机有浏览器，打包流程里不跑）
  -Version  覆盖版本号，默认取 main.go 里的 version
  -Image    镜像名，默认 just-edit；可带 registry 前缀
  -OutDir   输出目录，默认 dist
  -DryRun   干跑，只打印命令不执行
'@ | Write-Host
}

$allowed = @('check', 'test', 'jstest', 'e2e', 'local', 'linux', 'docker', 'save', 'all')
foreach ($t in $Target) {
  if ($allowed -notcontains $t) { Write-Host "未知目标: $t" -ForegroundColor Red; Usage; exit 2 }
}
if ($Target -contains 'all') { $Target = @('check', 'test', 'jstest', 'local', 'linux', 'docker', 'save') }
if (-not $Target) { $Target = @('check', 'test', 'jstest', 'local', 'linux', 'docker', 'save') }
function Want([string]$t) { return $Target -contains $t }

function Step([string]$exe, [string[]]$argv) {
  $line = ($exe + ' ' + ($argv -join ' ')).Trim()
  if ($DryRun) { Write-Host "`n[dry-run] $line" -ForegroundColor DarkGray; return }
  Write-Host "`n$ $line" -ForegroundColor Cyan
  & $exe @argv
  if ($LASTEXITCODE -ne 0) { Write-Host "失败: $line (exit $LASTEXITCODE)" -ForegroundColor Red; exit $LASTEXITCODE }
}

# 从 main.go 里取版本号（只认包级 var，形如：    version = "1.1.0"）
$srcLine = Select-String -Path main.go -Pattern '^\s*version\s*=\s*"([^"]+)"' | Select-Object -First 1
if (-not $srcLine) { Write-Host '没能从 main.go 读到版本号（需要形如 version = "x.y.z" 的包级变量）' -ForegroundColor Red; exit 1 }
$srcVersion = $srcLine.Matches[0].Groups[1].Value
if (-not $Version) { $Version = $srcVersion }
if ($Version -ne $srcVersion) {
  Write-Host "!! -Version $Version 与 main.go 里的 $srcVersion 不一致：本次产物按 $Version 打 tag，main.go 未改动" -ForegroundColor Yellow
}

$Tag = "${Image}:$Version"
$Ldflags = "-X main.version=$Version"
$goos = (& go env GOOS).Trim()
$goarch = (& go env GOARCH).Trim()
$BinLocal = Join-Path $OutDir ("just-edit-v$Version-$goos-$goarch" + $(if ($goos -eq 'windows') { '.exe' } else { '' }))
$BinLinux = Join-Path $OutDir "just-edit-v$Version-linux-amd64"
$TarName = ($Image -split '/')[-1]
$Tar = Join-Path $OutDir "$TarName.v$Version.tar"

Write-Host "版本 $Version -> 镜像 $Tag，产物目录 $OutDir"
Write-Host ("目标:" + ($Target -join ' '))
if (-not (Test-Path $OutDir)) { New-Item -ItemType Directory -Force -Path $OutDir | Out-Null }

if (Want 'check') {
  $fmt = & gofmt -l .
  if ($fmt) { Write-Host "gofmt 未通过，下面这些文件需要 gofmt -w：" -ForegroundColor Red; $fmt | Write-Host; exit 1 }
  Step 'go' @('vet', './...')
}

if (Want 'test') {
  # 单元测试必须带 -gcflags=all=-l：gomocker 底下是 gomonkey，改的是函数入口的机器码，
  # 被内联掉的调用打不到桩，覆盖率与断言都会失真。
  Step 'go' @('test', '-count=1', '-gcflags=all=-l', '-coverprofile=coverage.out', './...')
  if (-not $DryRun -and (Test-Path coverage.out)) {
    $cov = (& go tool cover '-func=coverage.out' | Select-Object -Last 1).Trim()
    Write-Host "整包语句覆盖率: $cov" -ForegroundColor Green
  }
}

if (Want 'jstest') {
  # 前端 JS 自测：只用 Node 内置的 test runner（node:test），零 npm 依赖。
  # NODE_V8_COVERAGE 让每个测试进程把 V8 精确覆盖率落盘，coverage.cjs 再按行聚合并卡下限。
  if (-not $DryRun -and -not (Get-Command node -ErrorAction SilentlyContinue)) {
    Write-Host '没找到 node 命令（jstest 需要 Node ≥ 20）' -ForegroundColor Red; exit 1
  }
  $env:NODE_V8_COVERAGE = 'coverage-js-raw'
  try {
    Step 'node' @('--test', '--experimental-test-coverage', 'jsunit/markdown.test.cjs', 'jsunit/annotations.test.cjs', 'jsunit/app-gitops.test.cjs')
    if (-not $DryRun) { Step 'node' @('jsunit/coverage.cjs', 'coverage-js-raw', '--write') }
  } finally {
    Remove-Item Env:NODE_V8_COVERAGE -ErrorAction SilentlyContinue
  }
}

if (Want 'e2e') {
  # 浏览器端到端：脚本自己起 just-edit（临时稿件目录）+ 无头 Chrome/Chromium/Edge，
  # 走 Chrome DevTools Protocol 点真实界面。只用 Node 内置模块，没有 npm 依赖。
  if (-not $DryRun -and -not (Get-Command node -ErrorAction SilentlyContinue)) {
    Write-Host '没找到 node 命令（e2e 需要 Node ≥ 21）' -ForegroundColor Red; exit 1
  }
  Step 'node' @('e2e/run.cjs')
}

if (Want 'local') {
  # 在 linux/amd64 上本机产物与 linux 产物同名，只编一次就够
  if ((Want 'linux') -and ($BinLocal -eq $BinLinux)) {
    Write-Host "`n本机就是 linux/amd64，local 与 linux 产物同名，跳过重复编译"
  } else {
    Step 'go' @('build', '-ldflags', $Ldflags, '-o', $BinLocal, '.')
  }
}
if (Want 'linux') {
  $oldCgo = $env:CGO_ENABLED; $oldGoos = $env:GOOS; $oldArch = $env:GOARCH
  $env:CGO_ENABLED = '0'; $env:GOOS = 'linux'; $env:GOARCH = 'amd64'
  try { Step 'go' @('build', '-ldflags', $Ldflags, '-o', $BinLinux, '.') }
  finally {
    $env:CGO_ENABLED = $oldCgo; $env:GOOS = $oldGoos; $env:GOARCH = $oldArch
  }
}

if ((Want 'docker') -or (Want 'save')) {
  if (-not $DryRun -and -not (Get-Command docker -ErrorAction SilentlyContinue)) {
    Write-Host '没找到 docker 命令；只想编译用 -Target check,local,linux' -ForegroundColor Red; exit 1
  }
}
if (Want 'docker') {
  Step 'docker' @('build', '--build-arg', "VERSION=$Version", '-t', $Tag, '.')
}
if (Want 'save') {
  if (-not $DryRun) {
    docker image inspect $Tag *> $null
    if ($LASTEXITCODE -ne 0) {
      Write-Host "本地没有镜像 $Tag，先构建"
      Step 'docker' @('build', '--build-arg', "VERSION=$Version", '-t', $Tag, '.')
    }
  }
  Step 'docker' @('save', '-o', $Tar, $Tag)
}

Write-Host "`n产物："
foreach ($f in @($BinLocal, $BinLinux, $Tar)) {
  if (Test-Path $f) {
    $it = Get-Item $f
    Write-Host ("  {0}  {1:N1} MB" -f $it.FullName, ($it.Length / 1MB))
  }
}
Write-Host "`n换机器离线部署："
Write-Host "  docker load -i $Tar"
Write-Host "  docker run -d --name just-edit -p 8080:8080 -v /srv/books:/opt/data $Tag -root /opt/data -addr 0.0.0.0:8080"
