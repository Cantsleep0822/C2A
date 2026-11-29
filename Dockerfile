# Pin the connector; update deliberately after checking Cloudflare release notes.
ARG CLOUDFLARED_VERSION=2026.11.2
FROM cloudflare/cloudflared:${CLOUDFLARED_VERSION} AS cloudflared

FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY VERSION CHANGELOG.md version.go ./
COPY cmd ./cmd
COPY internal ./internal
COPY web ./web
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/claude2api ./cmd/server

FROM alpine:3.24
WORKDIR /app
RUN apk add --no-cache ca-certificates && addgroup -S app && adduser -S -G app app && mkdir -p /app/data && chown -R app:app /app
COPY --from=builder /out/claude2api .
COPY --from=cloudflared /usr/local/bin/cloudflared /usr/local/bin/cloudflared
# Verify the copied static executable runs on Alpine during the image build.
RUN cloudflared --version
COPY LICENSE THIRD_PARTY_NOTICES.md ./
COPY licenses ./licenses
COPY --chown=app:app config.example.yaml ./
ENV PORT=10000 DATA_DIR=/tmp/claude-pool GOMEMLIMIT=400MiB GOGC=60
USER app
EXPOSE 10000
CMD ["./claude2api"]
