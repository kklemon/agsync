# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG VERSION=0.1.0
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/agsync-server \
    ./cmd/agsync-server

FROM alpine:3.21

RUN apk add --no-cache ca-certificates wget \
    && addgroup -S agsync \
    && adduser -S -G agsync agsync \
    && mkdir -p /data \
    && chown agsync:agsync /data

COPY --from=builder /out/agsync-server /usr/local/bin/agsync-server

USER agsync
WORKDIR /data

ENV AGSYNC_ADDR=:8080 \
    AGSYNC_DATA_DIR=/data \
    AGSYNC_MAX_UPLOAD_MB=100

EXPOSE 8080
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["agsync-server"]
CMD ["serve"]
