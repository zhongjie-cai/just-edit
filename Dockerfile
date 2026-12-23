FROM mcr.microsoft.com/vscode/devcontainers/go:1.27 AS builder

# 编译期注入版本号：docker build --build-arg VERSION=1.2.3 ...
# 不传 VERSION 时沿用 main.go 里 var version 的默认值，版本号只在一处维护。
ARG VERSION

WORKDIR /workspace

COPY . /workspace

# -X 只能改 string 类型的包级变量（const 不行），写法是 -X <包名>.<变量名>=<值>，主包就是 main.version
RUN if [ -n "$VERSION" ]; then LDFLAGS="-X main.version=$VERSION"; else LDFLAGS=""; fi && \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -a -ldflags "$LDFLAGS" -o ./just-edit

FROM alpine:3.25 AS runner

RUN apk fix && \
    apk --no-cache --update add git git-lfs frp && \
    git lfs install

COPY --from=builder /workspace/just-edit /opt/just-edit

RUN mkdir -p /opt/data

# 刻意设 WORKDIR：-root 的默认值是 "."，也就是「当前目录」。不设这一行的话容器里当前目录就是 /，
# 忘记带 -root 起服务时整个容器文件系统会变成稿件根（/api/file?path=etc/passwd 直接能读）。
# 现在两道都收：镜像默认落在 /opt/data，服务侧也会拒绝 -root 落在文件系统根上。
WORKDIR /opt/data

ENTRYPOINT [ "/opt/just-edit" ]
