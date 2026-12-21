FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/olc-sync ./cmd/olc-vpn

FROM alpine:3
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/ /usr/local/bin/
ENV OLC_DATA_DIR=/data OLC_SYNC_DIR=/sync OLC_CONFIG_DIR=/config
USER 1000:1000
HEALTHCHECK --interval=5m --timeout=10s --start-period=10m CMD ["olc-sync", "status", "--check"]
ENTRYPOINT ["olc-sync"]
CMD ["run"]
