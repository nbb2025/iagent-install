# syntax=docker/dockerfile:1
FROM node:24-slim AS frontend
WORKDIR /build
COPY package.json package-lock.json ./
RUN npm ci
COPY ui/ ./ui/
RUN npm run build:web && npm prune --omit=dev

FROM golang:1.25-alpine AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY install/ ./install/
COPY --from=frontend /build/public ./public
RUN CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o /agent .

FROM node:24-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -o node -g node -m 0700 /home/node/.config
COPY --from=builder /agent /usr/local/bin/agent
COPY --from=frontend /build/node_modules /opt/iagent/node_modules
COPY runtime/ /opt/iagent/runtime/
COPY --chmod=755 <<'SCRIPT' /usr/local/bin/iagent-sandbox
#!/bin/sh
set -eu
site=https://ai.iagent.dev
if ! agent bound-port -web "$site" >/dev/null 2>&1; then
    if [ -t 0 ]; then
        printf '%s' '粘贴工作台安装命令中的设备绑定密钥，然后按回车：' >&2
        terminal=$(stty -g)
        trap 'stty "$terminal"' EXIT
        stty -echo
        IFS= read -r key
        stty "$terminal"
        trap - EXIT
        printf '\n' >&2
        printf '%s\n' "$key" | agent enroll -web "$site" >/dev/null
        unset key
    else
        agent enroll -web "$site" >/dev/null
    fi
fi
exec agent agent -web "$site" -workspace-root /workspace -runtime /opt/iagent/runtime/paseo.mjs "$@"
SCRIPT
ENV HOME=/home/node
USER node
WORKDIR /workspace
CMD ["/usr/local/bin/iagent-sandbox"]
