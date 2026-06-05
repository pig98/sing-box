# sing-box reserved-routing E2E 测试
# 注意：build context = dep/（sing-box 跟 wireguard-go 的父目录）
# 因为 sing-box go.mod 用 replace 指 ../wireguard-go，docker build 需要把 fork 也拷进去
#
# 用法（在 nvpn 主仓库根目录，或 dep/ 内）：
#   cd dep
#   docker build -f sing-box/test/reserved/Dockerfile -t sb-reserved-test .
#   docker run --rm --privileged sb-reserved-test
#
# --privileged 是为了让容器能 ip addr add 127.0.0.{2,3}/8 给 lo（多 destination 隔离）

FROM golang:1.25-alpine AS build
RUN apk add --no-cache git
WORKDIR /src/sing-box
# 把 wireguard-go fork 也拷进来，sing-box go.mod 的 replace 指向 ../wireguard-go
COPY wireguard-go /src/wireguard-go
COPY sing-box/go.mod sing-box/go.sum ./
RUN go mod download
COPY sing-box .
RUN go build \
    -tags "with_clash_api,with_wireguard,with_quic,with_utls,with_acme,with_gvisor" \
    -o /usr/local/bin/sing-box-nvpn \
    ./cmd/sing-box/

FROM alpine:3.19
RUN apk add --no-cache bash bc curl caddy coreutils iproute2 iputils nftables jq
COPY --from=build /usr/local/bin/sing-box-nvpn /usr/local/bin/sing-box-nvpn
COPY sing-box/test/reserved/server.json /etc/sb/server.json
COPY sing-box/test/reserved/server-phase2.json /etc/sb/server-phase2.json
COPY sing-box/test/reserved/server-phase3.json /etc/sb/server-phase3.json
COPY sing-box/test/reserved/server-phase3-cache.json /etc/sb/server-phase3-cache.json
COPY sing-box/test/reserved/client.json /etc/sb/client.json
COPY sing-box/test/reserved/client-swapped.json /etc/sb/client-swapped.json
COPY sing-box/test/reserved/client-phase2.json /etc/sb/client-phase2.json
COPY sing-box/test/reserved/client-phase3-icmp.json /etc/sb/client-phase3-icmp.json
COPY sing-box/test/reserved/Caddyfile /etc/Caddyfile
COPY sing-box/test/reserved/run-test.sh /usr/local/bin/run-test.sh
RUN chmod +x /usr/local/bin/run-test.sh
CMD ["/usr/local/bin/run-test.sh"]
