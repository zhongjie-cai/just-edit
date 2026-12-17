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

ENTRYPOINT [ "/opt/just-edit" ]
