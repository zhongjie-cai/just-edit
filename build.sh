#!/usr/bin/env bash
# build.sh —— just-edit 的标准构建脚本（Linux / macOS）。Windows 侧等价脚本是 build.ps1，行为一致。
#
#   ./build.sh                      # 默认全跑：check + test + local + linux + docker + save
#   ./build.sh check linux          # 只做代码检查 + 交叉编译 Linux 二进制
#   ./build.sh test                 # 只跑单元测试（带 -gcflags=all=-l）与覆盖率
#   ./build.sh jstest               # 只跑前端 JS 自测（Node 内置 test runner）
#   ./build.sh e2e                  # 只跑浏览器端到端（本机 Chrome/Chromium，无头）
#   ./build.sh docker save -V 1.2.0 # 指定版本号构建镜像并导出 tar
#   ./build.sh -n docker save       # 干跑：只打印将要执行的命令
#
# 版本号只有一个真值：main.go 里的 var version。脚本把它读出来，同一份值同时喂给
# go build -ldflags "-X main.version=…"、docker build --build-arg VERSION、镜像 tag 和归档文件名，
# 所以不会出现「镜像 tag 写 1.4.0、二进制里印的还是 1.3.0」。
# -V 可临时覆盖（比如试构建），此时会提示与源码里的版本不一致。
set -eu

usage() {
  cat <<'EOF'
用法: ./build.sh [目标...] [-V 版本] [-i 镜像名] [-o 输出目录] [-n] [-h]

  目标    check   gofmt 检查 + go vet
          test    单元测试 + 语句覆盖率（go test -gcflags=all=-l，覆盖率写 coverage.out）
          jstest  前端 JS 自测（node --test jsunit/*.test.cjs，只用 Node 内置 test runner）
          e2e     浏览器端到端（node e2e/run.cjs，需要 Node ≥ 21 + 本机 Chrome/Chromium/Edge）
          local   当前平台二进制 -> dist/just-edit-v<版本>-<goos>-<goarch>
          linux   linux/amd64 二进制（CGO_ENABLED=0）-> dist/just-edit-v<版本>-linux-amd64
          docker  构建镜像 <镜像名>:<版本>（--build-arg VERSION 注入版本号）
          save    docker save -> dist/<镜像名基名>.v<版本>.tar（镜像不存在时先构建）
          all     check test jstest local linux docker save（不给目标时就是它；不含 e2e，它要本机有浏览器）
  -V      覆盖版本号，默认取 main.go 里的 version
  -i      镜像名，默认 just-edit；可带 registry 前缀
  -o      输出目录，默认 dist
  -n      干跑，只打印命令不执行
  -h      本帮助
EOF
}

TARGETS='' VERSION='' IMAGE='just-edit' OUT='dist' DRY=0
while [ $# -gt 0 ]; do
  case "$1" in
    check|test|jstest|e2e|local|linux|docker|save|all) TARGETS="$TARGETS $1" ;;
    -V|--version) VERSION=${2:-}; shift ;;
    -i|--image)   IMAGE=${2:-};   shift ;;
    -o|--out)     OUT=${2:-};     shift ;;
    -n|--dry-run) DRY=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数: $1" >&2; usage; exit 2 ;;
  esac
  shift
done
case " $TARGETS " in *' all '*) TARGETS=' check test jstest local linux docker save' ;; esac
[ -n "$TARGETS" ] || TARGETS=' check test jstest local linux docker save'

want() { case " $TARGETS " in *" $1 "*) return 0 ;; *) return 1 ;; esac; }
step() {
  if [ "$DRY" = 1 ]; then printf '\n[dry-run] %s\n' "$*"; return 0; fi
  printf '\n$ %s\n' "$*"
  "$@"
}

# 从 main.go 里取版本号（只认包级 var，形如：\tversion = "1.1.0"）
SRC_VERSION=$(sed -n 's/^[[:space:]]*version[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' main.go | sed -n 1p)
if [ -z "$SRC_VERSION" ]; then
  echo '没能从 main.go 读到版本号（需要形如 version = "x.y.z" 的包级变量）' >&2
  exit 1
fi
[ -n "$VERSION" ] || VERSION=$SRC_VERSION
if [ "$VERSION" != "$SRC_VERSION" ]; then
  printf '!! -V %s 与 main.go 里的 %s 不一致：本次产物按 %s 打 tag，main.go 未改动\n' \
    "$VERSION" "$SRC_VERSION" "$VERSION"
fi

TAG="$IMAGE:$VERSION"
LDFLAGS="-X main.version=$VERSION"
GO_CUR=$(go env GOOS)
ARCH_CUR=$(go env GOARCH)
BIN_LOCAL="$OUT/just-edit-v$VERSION-$GO_CUR-$ARCH_CUR"
BIN_LINUX="$OUT/just-edit-v$VERSION-linux-amd64"
TAR="$OUT/${IMAGE##*/}.v$VERSION.tar"

printf '版本 %s -> 镜像 %s，产物目录 %s\n目标:%s\n' "$VERSION" "$TAG" "$OUT" "$TARGETS"
mkdir -p "$OUT"

if want check; then
  FMT=$(gofmt -l .)
  if [ -n "$FMT" ]; then echo 'gofmt 未通过，下面这些文件需要 gofmt -w：'; echo "$FMT"; exit 1; fi
  step go vet ./...
fi

if want test; then
  # 单元测试必须带 -gcflags=all=-l：gomocker 底下是 gomonkey，改的是函数入口的机器码，
  # 被内联掉的调用打不到桩，覆盖率与断言都会失真。
  step go test -count=1 -gcflags=all=-l -coverprofile=coverage.out ./...
  if [ "$DRY" = 0 ] && [ -f coverage.out ]; then
    printf '整包语句覆盖率: %s\n' "$(go tool cover -func=coverage.out | tail -1)"
  fi
fi

if want jstest; then
  # 前端 JS 自测：只用 Node 内置的 test runner（node:test），零 npm 依赖。
  # NODE_V8_COVERAGE 让每个测试进程把 V8 精确覆盖率落盘，coverage.cjs 再按行聚合并卡下限。
  command -v node >/dev/null 2>&1 || { echo '没找到 node 命令（jstest 需要 Node ≥ 20）' >&2; exit 1; }
  export NODE_V8_COVERAGE=coverage-js-raw
  step node --test --experimental-test-coverage jsunit/markdown.test.cjs jsunit/annotations.test.cjs jsunit/app-gitops.test.cjs
  if [ "$DRY" = 0 ]; then step node jsunit/coverage.cjs coverage-js-raw --write; fi
  unset NODE_V8_COVERAGE
fi

if want e2e; then
  # 浏览器端到端：脚本自己起 just-edit（临时稿件目录）+ 无头 Chrome/Chromium/Edge，
  # 走 Chrome DevTools Protocol 点真实界面。只用 Node 内置模块，没有 npm 依赖。
  command -v node >/dev/null 2>&1 || { echo '没找到 node 命令（e2e 需要 Node ≥ 21）' >&2; exit 1; }
  step node e2e/run.cjs
fi

if want local; then
  # 在 linux/amd64 上本机产物与 linux 产物同名，只编一次就够
  if want linux && [ "$BIN_LOCAL" = "$BIN_LINUX" ]; then
    printf '\n本机就是 linux/amd64，local 与 linux 产物同名，跳过重复编译\n'
  else
    step go build -ldflags "$LDFLAGS" -o "$BIN_LOCAL" .
  fi
fi
if want linux; then
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 step go build -ldflags "$LDFLAGS" -o "$BIN_LINUX" .
fi

if want docker || want save; then
  if [ "$DRY" = 0 ]; then
    command -v docker >/dev/null 2>&1 || { echo '没找到 docker 命令；只想编译用 ./build.sh check local linux' >&2; exit 1; }
  fi
fi
if want docker; then
  step docker build --build-arg VERSION="$VERSION" -t "$TAG" .
fi
if want save; then
  if [ "$DRY" = 0 ] && ! docker image inspect "$TAG" >/dev/null 2>&1; then
    echo "本地没有镜像 $TAG，先构建"
    step docker build --build-arg VERSION="$VERSION" -t "$TAG" .
  fi
  step docker save -o "$TAR" "$TAG"
fi

printf '\n产物：\n'
for f in "$BIN_LOCAL" "$BIN_LINUX" "$TAR"; do
  if [ -f "$f" ]; then ls -lh "$f" | awk '{printf "  %s  %s\n", $5, $9}'; fi
done
printf '\n换机器离线部署：\n  docker load -i %s\n  docker run -d --name just-edit -p 8080:8080 \\\n    -v /srv/books:/opt/data %s -root /opt/data -addr 0.0.0.0:8080\n' "$TAR" "$TAG"
