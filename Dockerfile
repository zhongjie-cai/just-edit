FROM mcr.microsoft.com/vscode/devcontainers/go:1.27 AS builder

WORKDIR /workspace

COPY . /workspace

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -a -o ./just-edit

FROM alpine:3.25 AS runner

RUN apk fix && \
    apk --no-cache --update add git git-lfs frp && \
    git lfs install

COPY --from=builder /workspace/just-edit /opt/just-edit

RUN mkdir -p /opt/data

ENTRYPOINT [ "/opt/just-edit" ]
