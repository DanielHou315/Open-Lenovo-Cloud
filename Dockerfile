# Multi-stage Alpine Linux image for Open Lenovo Cloud VPN (rootless forward or TUN mode)
FROM golang:alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/olc-vpn ./cmd/olc-vpn

FROM alpine:latest
# iproute2 is only needed if running in -mode tun (with --cap-add=NET_ADMIN --device=/dev/net/tun).
# In default -mode forward, the container runs completely rootless.
RUN apk add --no-cache ca-certificates iproute2
COPY --from=builder /out/olc-vpn /usr/local/bin/olc-vpn
EXPOSE 445 8080
ENTRYPOINT ["/usr/local/bin/olc-vpn"]
CMD ["-mode", "forward", "-smb", "0.0.0.0:445", "-http", "0.0.0.0:8080"]
