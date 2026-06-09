# nvpn-hotreload PoC 测试容器
# build context = nvpn 仓库的 dep/ 目录（sing-box 跟 wireguard-go 是同级子模块）
#
# 用法（在 dep/ 内）：
#   docker build -f sing-box/test/hotreload/Dockerfile -t sb-hotreload-test .
#   docker run --rm sb-hotreload-test
#
# 为啥 build context 在 dep/：sing-box/go.mod 有
#   replace github.com/sagernet/wireguard-go => ../wireguard-go
# COPY 指令拿不到 sing-box 目录外的内容，所以要把 context 提到 dep/ 把
# wireguard-go 也搬进 image.

# ── build stage: 编译 sing-box-nvpn ────────────────────────────────────────
FROM golang:1.25-alpine AS build
RUN apk add --no-cache git
WORKDIR /src

# wireguard-go 先 copy 进来 —— sing-box 的 go.mod 通过 ../wireguard-go 引用它
COPY wireguard-go /wireguard-go

# 缓存 go modules：先 copy sing-box 的 go.{mod,sum}
COPY sing-box/go.mod sing-box/go.sum ./
RUN go mod download

# 再 copy sing-box 全部源码
COPY sing-box/ ./

# 跟 PoC 时 darwin 编译用的 tags 一致
RUN go build \
    -tags "with_clash_api,with_wireguard,with_quic,with_utls,with_acme,with_gvisor" \
    -o /usr/local/bin/sing-box-nvpn \
    ./cmd/sing-box/

# wg-test-server 是 hot-reload 数据面测试用的内嵌 WG server（gVisor 用户态栈）
# 跟 sing-box 主模块分属不同 go.mod（test/ 是独立 module），所以 cd 进 test/ 编。
RUN cd test && go build \
    -tags "with_gvisor" \
    -o /usr/local/bin/wg-test-server \
    ./hotreload/cmd/wg-test-server

# ── test stage: 跑 caddy + sing-box + curl 自动测试 ────────────────────────
FROM alpine:3.19

RUN apk add --no-cache \
    bash \
    curl \
    caddy \
    coreutils

# sing-box binary
COPY --from=build /usr/local/bin/sing-box-nvpn /usr/local/bin/sing-box-nvpn
COPY --from=build /usr/local/bin/wg-test-server /usr/local/bin/wg-test-server

# 测试用 configs + caddy 配置 + 测试脚本
COPY sing-box/test/hotreload/configs/v1.json /etc/sb/v1.json
COPY sing-box/test/hotreload/configs/v2.json /etc/sb/v2.json
COPY sing-box/test/hotreload/configs/v3.json /etc/sb/v3.json
COPY sing-box/test/hotreload/configs/v4.json /etc/sb/v4.json
COPY sing-box/test/hotreload/configs/v5.json /etc/sb/v5.json
COPY sing-box/test/hotreload/configs/v6.json /etc/sb/v6.json
COPY sing-box/test/hotreload/configs/v7.json /etc/sb/v7.json
COPY sing-box/test/hotreload/configs/v8.json /etc/sb/v8.json
COPY sing-box/test/hotreload/configs/v9.json /etc/sb/v9.json
COPY sing-box/test/hotreload/configs/v10.json /etc/sb/v10.json
COPY sing-box/test/hotreload/configs/v11.json /etc/sb/v11.json
COPY sing-box/test/hotreload/configs/v12.json /etc/sb/v12.json
COPY sing-box/test/hotreload/configs/v13.json /etc/sb/v13.json
COPY sing-box/test/hotreload/configs/v14.json /etc/sb/v14.json
COPY sing-box/test/hotreload/configs/v15.json /etc/sb/v15.json
COPY sing-box/test/hotreload/configs/v16.json /etc/sb/v16.json
COPY sing-box/test/hotreload/configs/v17.json /etc/sb/v17.json
COPY sing-box/test/hotreload/configs/v18.json /etc/sb/v18.json
COPY sing-box/test/hotreload/configs/v19.json /etc/sb/v19.json
COPY sing-box/test/hotreload/configs/v20.json /etc/sb/v20.json
COPY sing-box/test/hotreload/configs/v21.json /etc/sb/v21.json
COPY sing-box/test/hotreload/Caddyfile /etc/Caddyfile
COPY sing-box/test/hotreload/run-test.sh /usr/local/bin/run-test.sh
RUN chmod +x /usr/local/bin/run-test.sh

# /srv 给 caddy file_server 用（bigfile 在 run-test.sh 内 dd 生成）
RUN mkdir -p /srv

CMD ["/usr/local/bin/run-test.sh"]
