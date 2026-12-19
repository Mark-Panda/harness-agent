# syntax=docker/dockerfile:1

FROM node:24.12.0-alpine AS web-builder
WORKDIR /app/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:1.26.10-alpine AS server-builder
# 构建期模块代理可通过 --build-arg 覆盖，默认使用国内镜像避免 proxy.golang.org 不可达。
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web-builder /app/web/dist ./internal/server/static/dist
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/harness-agent ./cmd/server \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/harness-migrate ./cmd/migrate \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/harness-backup ./cmd/backup \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/harness-retention ./cmd/retention \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/harness-admin ./cmd/admin \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/harness-reencrypt ./cmd/reencrypt \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/harness-sandbox-runner ./cmd/sandbox-runner

FROM alpine:3.22
RUN apk --no-cache add ca-certificates tzdata \
    && addgroup -S -g 10001 harness \
    && adduser -S -D -H -u 10001 -G harness harness
WORKDIR /app
COPY --from=server-builder /out/harness-agent /app/harness-agent
COPY --from=server-builder /out/harness-migrate /app/harness-migrate
COPY --from=server-builder /out/harness-backup /app/harness-backup
COPY --from=server-builder /out/harness-retention /app/harness-retention
COPY --from=server-builder /out/harness-admin /app/harness-admin
COPY --from=server-builder /out/harness-reencrypt /app/harness-reencrypt
COPY --from=server-builder /out/harness-sandbox-runner /app/harness-sandbox-runner
COPY configs /app/configs
COPY migrations /app/migrations
RUN chown -R harness:harness /app
USER harness
ENV APP_ENV=production TZ=Asia/Shanghai
EXPOSE 8080 9090
# 健康检查直接访问 readiness 端点；启用 TLS 时切换为 HTTPS 探测，避免生产环境健康检查恒失败。
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 CMD sh -c 'if [ "${TLS_ENABLED:-false}" = "true" ] || [ "${TLS_ENABLED:-false}" = "1" ]; then wget --no-check-certificate -qO- https://127.0.0.1:8080/health/ready; else wget -qO- http://127.0.0.1:8080/health/ready; fi | grep -Eq '\''^[{].*"status":"(ready|degraded)"[}]$'\'''
ENTRYPOINT ["/app/harness-agent"]
