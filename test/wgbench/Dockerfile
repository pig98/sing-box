# wg-bench：sing-box WG endpoint 规模 benchmark 镜像
# build context = sing-box 源码根目录
#
# 用法（在 dep/sing-box 内）：
#   docker build -f test/wgbench/Dockerfile -t sb-wgbench .
#   docker run --rm sb-wgbench                          # 默认 100/500/1k/5k/1w/5w
#   docker run --rm -e PEERS_LIST="1000 50000" sb-wgbench
#   docker run --rm --cpus 4 --memory 8g sb-wgbench    # 模拟 4c/8g

# ── build stage ────────────────────────────────────────────────────────────
FROM golang:1.25-alpine AS build
RUN apk add --no-cache git
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build \
    -tags "with_clash_api,with_wireguard,with_quic,with_utls,with_acme,with_gvisor" \
    -o /usr/local/bin/sing-box-nvpn \
    ./cmd/sing-box/
# wg-bench-gen 在 test/ 模块里（独立 go.mod）
RUN cd test && go build \
    -o /usr/local/bin/wg-bench-gen \
    ./wgbench/cmd/wg-bench-gen

# ── run stage ──────────────────────────────────────────────────────────────
FROM alpine:3.19
RUN apk add --no-cache bash coreutils procps gawk
COPY --from=build /usr/local/bin/sing-box-nvpn /usr/local/bin/sing-box-nvpn
COPY --from=build /usr/local/bin/wg-bench-gen /usr/local/bin/wg-bench-gen
COPY test/wgbench/run-bench.sh /usr/local/bin/run-bench.sh
RUN chmod +x /usr/local/bin/run-bench.sh
CMD ["/usr/local/bin/run-bench.sh"]
