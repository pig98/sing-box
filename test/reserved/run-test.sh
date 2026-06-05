#!/bin/bash
# reserved-routing 端到端 docker test
#
# 拓扑（在单个 --privileged container 里靠 netns + veth 隔离）：
#   main netns:
#     - sing-box server (WG listen 0.0.0.0:51999, 3 peers)
#     - caddy listening 0.0.0.0:8080
#     - veth1-host=10.20.1.1/30, veth2-host=10.20.2.1/30, veth3-host=10.20.3.1/30
#     - 198.18.0.1/32 在 lo（供 server 端 direct outbound 拨）
#   c netns:
#     - sing-box client (3 个 wg endpoint，各自不同 reserved)
#     - veth1=10.20.1.2/30, veth2=10.20.2.2/30, veth3=10.20.3.2/30
#     - 3 个 wg endpoint peer.address=10.20.{1,2,3}.1:51999（彼此走不同 veth）
#
# 为啥要 netns + 3 个 veth：
#   - server bind 0.0.0.0:51999 时，OS reply 用 IP_PKTINFO ipi_spec_dst 把 src
#     设回原始 dst（10.20.1.1 / 10.20.2.1 / 10.20.3.1）。但当 3 个 dst 都在
#     同一 dummy/lo 接口上的 /24 时，kernel 会把 reply src 塌成接口的 primary IP
#     → client 端 WG peer SetEndpointFromPacket 从 10.20.2.1 漫游到 10.20.1.1，
#     reservedForEndpoint[10.20.2.1:p] 这一 key 就 miss 了。
#   - 3 个 veth /30，每条独立 link，reply src 由该 veth 自身 IP 决定，不会塌。
#
# 验证：
#   - server 日志含 "outbound/direct[to-exit1]: outbound connection to 198.18.0.1"（对应 reserved=1）
#   - 同理 reserved=2 走 to-exit2、reserved=3 走 to-exit3
#   - 默认 reserved=0 流量（不走 reserved 路由）应该走 to-default

set -u

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[0;33m'
NC='\033[0m'

pass() { echo -e "${GREEN}✓${NC} $*"; }
fail() { echo -e "${RED}✗${NC} $*"; FAILED=1; }
info() { echo -e "${YELLOW}→${NC} $*"; }

FAILED=0
SERVER_LOG=/tmp/server.log
CLIENT_LOG=/tmp/client.log

# ── 主 netns 网络配置 ────────────────────────────────────────────────────────
# /etc/hosts：a.test/b.test/c.test 解到 198.18.0.1（TEST-NET，非 loopback）
# 用非 loopback 是为了避开 gVisor netstack 在 server 端 WG endpoint 把 inner dst=127.x
# 当 martian packet 直接丢的坑
echo "198.18.0.1 a.test b.test c.test" >> /etc/hosts

# 把 198.18.0.1 挂到 lo 让 OS 能路由（server 端 direct outbound 拨这个 IP 走 lo
# 到 caddy 监听的 0.0.0.0:8080）
ip addr add 198.18.0.1/32 dev lo 2>/dev/null || true

# ── 建立 c netns + 3 个 veth pair ────────────────────────────────────────────
ip netns add c 2>/dev/null || true

# veth1: main 侧 10.20.1.1/30，c 侧 10.20.1.2/30
ip link add veth1-host type veth peer name veth1 netns c
ip addr add 10.20.1.1/30 dev veth1-host
ip link set veth1-host up
ip netns exec c ip addr add 10.20.1.2/30 dev veth1
ip netns exec c ip link set veth1 up

# veth2
ip link add veth2-host type veth peer name veth2 netns c
ip addr add 10.20.2.1/30 dev veth2-host
ip link set veth2-host up
ip netns exec c ip addr add 10.20.2.2/30 dev veth2
ip netns exec c ip link set veth2 up

# veth3
ip link add veth3-host type veth peer name veth3 netns c
ip addr add 10.20.3.1/30 dev veth3-host
ip link set veth3-host up
ip netns exec c ip addr add 10.20.3.2/30 dev veth3
ip netns exec c ip link set veth3 up

# c netns: lo up（mixed inbound listen 127.0.0.1:7890 需要）
ip netns exec c ip link set lo up

# 验证连通性
info "veth 连通性预检"
ip netns exec c ping -c 1 -W 1 10.20.1.1 > /dev/null && pass "c → 10.20.1.1 通" || fail "c → 10.20.1.1 不通"
ip netns exec c ping -c 1 -W 1 10.20.2.1 > /dev/null && pass "c → 10.20.2.1 通" || fail "c → 10.20.2.1 不通"
ip netns exec c ping -c 1 -W 1 10.20.3.1 > /dev/null && pass "c → 10.20.3.1 通" || fail "c → 10.20.3.1 不通"

# ── upstream HTTP server（caddy 在 :8080，返回简单回显） ───────────────────────
info "启动 caddy upstream :8080 (主 netns)"
caddy run --config /etc/Caddyfile --adapter caddyfile > /tmp/caddy.log 2>&1 &
CADDY_PID=$!
sleep 0.5

# ── 服务端 sing-box（主 netns） ──────────────────────────────────────────────
info "启动 sing-box server (主 netns, WG listen :51999)"
sing-box-nvpn run -c /etc/sb/server.json > $SERVER_LOG 2>&1 &
SERVER_PID=$!
sleep 1.5

if ! kill -0 $SERVER_PID 2>/dev/null; then
    fail "server sing-box 启动失败"
    cat $SERVER_LOG
    exit 1
fi
info "server PID=$SERVER_PID"

# ── 客户端 sing-box（c netns，3 个 wg endpoint） ─────────────────────────────
info "启动 sing-box client (c netns)"
ip netns exec c sing-box-nvpn run -c /etc/sb/client.json > $CLIENT_LOG 2>&1 &
CLIENT_PID=$!
sleep 2.0  # 等握手

if ! kill -0 $CLIENT_PID 2>/dev/null; then
    fail "client sing-box 启动失败"
    cat $CLIENT_LOG
    exit 1
fi
info "client PID=$CLIENT_PID"

# 所有 curl 都在 c netns 内执行（mixed proxy 127.0.0.1:7890 是 client 监听的）
CURL_PFX="ip netns exec c curl"

# ── T_RR_1: reserved=1 → to-exit1 ───────────────────────────────────────────
info "[T_RR_1] curl a.test → 应走 reserved=1 → server 端 outbound to-exit1"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://a.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_1a curl 通 (HTTP $RESULT)"
else
    fail "T_RR_1a curl 失败 (HTTP $RESULT)"
fi

sleep 0.5
if grep -q "outbound/direct\[to-exit1\]: outbound connection to 198.18.0.1" $SERVER_LOG; then
    pass "T_RR_1b server 日志验证：reserved=1 → to-exit1"
else
    fail "T_RR_1b server 日志未见 to-exit1 outbound"
    echo "=== server log（末 15 行） ==="
    tail -15 $SERVER_LOG
fi

# ── T_RR_2: reserved=2 → to-exit2 ───────────────────────────────────────────
info "[T_RR_2] curl b.test → 应走 reserved=2 → server 端 outbound to-exit2"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://b.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_2a curl 通"
else
    fail "T_RR_2a curl 失败 (HTTP $RESULT)"
fi

sleep 0.5
if grep -q "outbound/direct\[to-exit2\]: outbound connection to 198.18.0.1" $SERVER_LOG; then
    pass "T_RR_2b server 日志验证：reserved=2 → to-exit2"
else
    fail "T_RR_2b server 日志未见 to-exit2 outbound"
    tail -15 $SERVER_LOG
fi

# ── T_RR_3: reserved=3 → to-exit3 ───────────────────────────────────────────
info "[T_RR_3] curl c.test → 应走 reserved=3 → server 端 outbound to-exit3"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://c.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_3a curl 通"
else
    fail "T_RR_3a curl 失败 (HTTP $RESULT)"
fi

sleep 0.5
if grep -q "outbound/direct\[to-exit3\]: outbound connection to 198.18.0.1" $SERVER_LOG; then
    pass "T_RR_3b server 日志验证：reserved=3 → to-exit3"
else
    fail "T_RR_3b server 日志未见 to-exit3 outbound"
    tail -15 $SERVER_LOG
fi

# ── T_RR_4: 隔离性 —— 3 个 outbound 计数应该都各自命中一次 ──────────────────
EXIT1_HITS=$(grep -c "outbound/direct\[to-exit1\]" $SERVER_LOG)
EXIT2_HITS=$(grep -c "outbound/direct\[to-exit2\]" $SERVER_LOG)
EXIT3_HITS=$(grep -c "outbound/direct\[to-exit3\]" $SERVER_LOG)
DEFAULT_HITS=$(grep -c "outbound/direct\[to-default\]" $SERVER_LOG)
info "outbound 命中统计：to-exit1=$EXIT1_HITS  to-exit2=$EXIT2_HITS  to-exit3=$EXIT3_HITS  to-default=$DEFAULT_HITS"
if [ "$EXIT1_HITS" -ge 1 ] && [ "$EXIT2_HITS" -ge 1 ] && [ "$EXIT3_HITS" -ge 1 ]; then
    pass "T_RR_4 三个 reserved 各自命中对应 outbound"
else
    fail "T_RR_4 命中分布异常"
fi
if [ "$DEFAULT_HITS" = "0" ]; then
    pass "T_RR_4b 没有流量错走 to-default（route rule 隔离干净）"
else
    fail "T_RR_4b 有 $DEFAULT_HITS 条流量错落到 to-default（reserved 路由没命中）"
fi

# ── T_RR_5/6/7: hot-reload reserved 路径回归 ─────────────────────────────────
# 验证 client 端 SIGHUP 后 UpdatePeers 把新 reserved 写进了 bind.reservedForEndpoint，
# 接着 server 端按新值路由。覆盖的是 [nvpn-hotreload] B14j 的 reserved 分支 +
# wg-go fork 的 StdNetBind reservedForEndpoint 并发安全。
#
# 拓扑变化：把 client.json 换成 client-swapped.json —— peer1↔peer2 的 reserved 值互换
# （wg-exit1 现在带 reserved=2、wg-exit2 带 reserved=1，wg-exit3 不变）。
# 期望：
#   curl a.test（域名仍走 wg-exit1） → 包带 reserved=2 → server 路由到 to-exit2
#   curl b.test（域名仍走 wg-exit2） → 包带 reserved=1 → server 路由到 to-exit1
info ""
info "[T_RR_5] 准备 hot-reload：cp swapped 配置 + SIGHUP client (PID=$CLIENT_PID)"
# 先备份原始 client.json，给 T_RR_10 stress 阶段轮流 cp 用
cp /etc/sb/client.json /etc/sb/client-original.json
cp /etc/sb/client-swapped.json /etc/sb/client.json
kill -HUP $CLIENT_PID
sleep 1.5   # 等 hot-reload 完成 + 下一轮 keepalive 让 server 学到新 reserved

# client PID 必须不变 —— SIGHUP 是热加载，不能是 stop-restart
if kill -0 $CLIENT_PID 2>/dev/null; then
    pass "T_RR_5a client PID=$CLIENT_PID 健在（SIGHUP 没整 crash 或重启）"
else
    fail "T_RR_5a client 进程消失了 —— hot-reload 路径炸了"
    exit 1
fi

# 取一次"reload 后基线"快照，后面每一步都跟它 diff，避免计数被前一步污染。
snap_counts() {
    e1=$(grep -c "outbound/direct\[to-exit1\]" $SERVER_LOG)
    e2=$(grep -c "outbound/direct\[to-exit2\]" $SERVER_LOG)
    e3=$(grep -c "outbound/direct\[to-exit3\]" $SERVER_LOG)
}

# ── T_RR_6: swap 后 curl a.test 应走 reserved=2 → to-exit2 ─────────────────
snap_counts; BASE_E1=$e1; BASE_E2=$e2; BASE_E3=$e3
info "[T_RR_6] curl a.test → swap 后 reserved=2 → server 端 outbound to-exit2 (基线 e1=$BASE_E1 e2=$BASE_E2 e3=$BASE_E3)"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://a.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_6a curl a.test 通"
else
    fail "T_RR_6a curl a.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
snap_counts
DE1=$((e1 - BASE_E1)); DE2=$((e2 - BASE_E2)); DE3=$((e3 - BASE_E3))
if [ "$DE2" -ge 1 ] && [ "$DE1" = "0" ] && [ "$DE3" = "0" ]; then
    pass "T_RR_6b a.test → to-exit2（增量 Δe1=$DE1 Δe2=$DE2 Δe3=$DE3）"
else
    fail "T_RR_6b a.test 路由错（增量 Δe1=$DE1 Δe2=$DE2 Δe3=$DE3，期望 Δe2=1, Δe1=Δe3=0）"
    tail -10 $SERVER_LOG
fi

# ── T_RR_7: swap 后 curl b.test 应走 reserved=1 → to-exit1 ─────────────────
snap_counts; BASE_E1=$e1; BASE_E2=$e2; BASE_E3=$e3
info "[T_RR_7] curl b.test → swap 后 reserved=1 → server 端 outbound to-exit1 (基线 e1=$BASE_E1 e2=$BASE_E2 e3=$BASE_E3)"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://b.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_7a curl b.test 通"
else
    fail "T_RR_7a curl b.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
snap_counts
DE1=$((e1 - BASE_E1)); DE2=$((e2 - BASE_E2)); DE3=$((e3 - BASE_E3))
if [ "$DE1" -ge 1 ] && [ "$DE2" = "0" ] && [ "$DE3" = "0" ]; then
    pass "T_RR_7b b.test → to-exit1（增量 Δe1=$DE1 Δe2=$DE2 Δe3=$DE3）"
else
    fail "T_RR_7b b.test 路由错（增量 Δe1=$DE1 Δe2=$DE2 Δe3=$DE3，期望 Δe1=1, Δe2=Δe3=0）"
    tail -10 $SERVER_LOG
fi

# ── T_RR_8: c.test 没动 —— 应该仍走 reserved=3 → to-exit3 (no-touch 回归) ───
snap_counts; BASE_E1=$e1; BASE_E2=$e2; BASE_E3=$e3
info "[T_RR_8] curl c.test → swap 没改 wg-exit3 → 仍 reserved=3 → to-exit3 (基线 e1=$BASE_E1 e2=$BASE_E2 e3=$BASE_E3)"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://c.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_8a curl c.test 通"
else
    fail "T_RR_8a curl c.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
snap_counts
DE1=$((e1 - BASE_E1)); DE2=$((e2 - BASE_E2)); DE3=$((e3 - BASE_E3))
if [ "$DE3" -ge 1 ] && [ "$DE1" = "0" ] && [ "$DE2" = "0" ]; then
    pass "T_RR_8b c.test → to-exit3（增量 Δe1=$DE1 Δe2=$DE2 Δe3=$DE3，未改 peer 不被波及）"
else
    fail "T_RR_8b c.test 路由错（增量 Δe1=$DE1 Δe2=$DE2 Δe3=$DE3）"
    tail -10 $SERVER_LOG
fi

# ── T_RR_9: hot-reload 没把任何流量错落到 to-default ─────────────────────────
DEFAULT_HITS_AFTER=$(grep -c "outbound/direct\[to-default\]" $SERVER_LOG)
if [ "$DEFAULT_HITS_AFTER" = "0" ]; then
    pass "T_RR_9 reload 后 to-default 仍 0 —— reserved 在 reload 窗口期没漏过"
else
    fail "T_RR_9 reload 期间有 $DEFAULT_HITS_AFTER 条漏到 to-default"
fi

# ── T_RR_10: SIGHUP stress —— 持续 reload + 并发流量，验证不崩 + 路由稳定 ────
# 跑 STRESS_SECS 秒，rotator 每 100ms 在两份 config 之间 cp + SIGHUP，
# WORKERS 个 curl loop 不停打三个域名。期望：
#   - client PID 始终不变
#   - 所有 curl 都 200（允许 < 5% 抖动，握手期 / reload 窗口可能短暂失败）
#   - 跑完后 to-default 仍 = 0（reserved 路由没漏）
STRESS_SECS=8
STRESS_WORKERS=4
info ""
info "[T_RR_10] SIGHUP stress: ${STRESS_SECS}s × ${STRESS_WORKERS} curl workers + rotator(100ms)"

# 基线快照
DEFAULT_BEFORE_STRESS=$(grep -c "outbound/direct\[to-default\]" $SERVER_LOG)

# rotator：交替 cp original ↔ swapped + SIGHUP
(
    end=$(( $(date +%s) + STRESS_SECS ))
    parity=0
    while [ "$(date +%s)" -lt "$end" ]; do
        if [ "$parity" = "0" ]; then
            cp /etc/sb/client-original.json /etc/sb/client.json
        else
            cp /etc/sb/client-swapped.json /etc/sb/client.json
        fi
        kill -HUP $CLIENT_PID 2>/dev/null || true
        parity=$((1 - parity))
        sleep 0.1
    done
) &
ROTATOR_PID=$!

# curl workers：每个 worker 轮询打 a/b/c，记录成功/失败
ok_file=/tmp/_stress_ok
fail_file=/tmp/_stress_fail
: > $ok_file; : > $fail_file

WORKER_PIDS=""
for w in $(seq 1 $STRESS_WORKERS); do
    (
        end=$(( $(date +%s) + STRESS_SECS ))
        while [ "$(date +%s)" -lt "$end" ]; do
            for host in a.test b.test c.test; do
                code=$($CURL_PFX -s --max-time 3 -o /dev/null -w "%{http_code}" \
                    -x 127.0.0.1:7890 http://${host}:8080/hello 2>/dev/null || echo 000)
                if [ "$code" = "200" ]; then
                    echo 1 >> $ok_file
                else
                    echo 1 >> $fail_file
                fi
            done
        done
    ) &
    WORKER_PIDS="$WORKER_PIDS $!"
done

# 只等 rotator + stress workers，别等其他后台（server / client / caddy）
wait $ROTATOR_PID
for pid in $WORKER_PIDS; do wait $pid; done

OK_CNT=$(wc -l < $ok_file)
FAIL_CNT=$(wc -l < $fail_file)
TOTAL=$((OK_CNT + FAIL_CNT))
info "stress 结果：total=$TOTAL ok=$OK_CNT fail=$FAIL_CNT"

# T_RR_10a: client 仍活着
if kill -0 $CLIENT_PID 2>/dev/null; then
    pass "T_RR_10a client PID=$CLIENT_PID 跑完 ${STRESS_SECS}s reload 风暴还活着"
else
    fail "T_RR_10a client 在 stress 中挂了"
fi

# T_RR_10b: ≥90% 成功率（reload 窗口内可能 transient miss，留些容忍）
if [ "$TOTAL" -gt 0 ]; then
    SUCCESS_PCT=$(( OK_CNT * 100 / TOTAL ))
else
    SUCCESS_PCT=0
fi
if [ "$SUCCESS_PCT" -ge 90 ]; then
    pass "T_RR_10b stress 成功率 ${SUCCESS_PCT}% (${OK_CNT}/${TOTAL})"
else
    fail "T_RR_10b stress 成功率仅 ${SUCCESS_PCT}% (${OK_CNT}/${TOTAL})，期望 ≥90%"
fi

# T_RR_10c: stress 期间不能有流量漏到 to-default
DEFAULT_AFTER_STRESS=$(grep -c "outbound/direct\[to-default\]" $SERVER_LOG)
DEFAULT_DELTA=$((DEFAULT_AFTER_STRESS - DEFAULT_BEFORE_STRESS))
if [ "$DEFAULT_DELTA" = "0" ]; then
    pass "T_RR_10c stress 期间 to-default Δ=0，reserved 在 reload race 窗口里没漏"
else
    fail "T_RR_10c stress 期间漏 $DEFAULT_DELTA 条到 to-default（reload race）"
fi

# ── 清理 ──────────────────────────────────────────────────────────────────────
info "清理 phase1..."
kill $CLIENT_PID $SERVER_PID 2>/dev/null
wait $CLIENT_PID $SERVER_PID 2>/dev/null

# ── Phase 2: per-flow reserved 单 tunnel ────────────────────────────────────
# 验证：1 client × 1 wg tunnel × 1 peer，client 端 route 规则按域名打不同
# wg_reserved_mark_out → 服务端 1 endpoint × 1 peer 按 wg_reserved_mark 路由
# 到不同 outbound。每个 inner flow 自己的 reserved 被 wg-go fork 的 per-flow
# 接口（ReservedAwareBind.SendWithReserved + MetaAwareDevice.ReadMeta/WriteMeta）
# + sing-box per-flow cache 端到端传送。
#
# Phase 2 跟 Phase 1 (per-peer) 关键区别：
#   - 客户端只有 1 个 wg endpoint（不是 3 个），所有出向流量 share 1 个 tunnel
#   - 客户端 route rule 用新字段 wg_reserved_mark_out 决定 per-flow reserved
#   - 服务端只有 1 个 wg endpoint × 1 个 peer
info ""
info "[Phase 2] 启动 per-flow 单 tunnel 拓扑"
cp /etc/sb/server-phase2.json /etc/sb/server.json
cp /etc/sb/client-phase2.json /etc/sb/client.json
SERVER_LOG=/tmp/server-phase2.log
CLIENT_LOG=/tmp/client-phase2.log

info "启动 sing-box server (主 netns, phase2, 1 peer)"
sing-box-nvpn run -c /etc/sb/server.json > $SERVER_LOG 2>&1 &
SERVER_PID=$!
sleep 1.5
if ! kill -0 $SERVER_PID 2>/dev/null; then
    fail "phase2 server 启动失败"
    cat $SERVER_LOG
    exit 1
fi

info "启动 sing-box client (c netns, phase2, 1 wg endpoint × wg_reserved_mark_out 3 个 rule)"
ip netns exec c sing-box-nvpn run -c /etc/sb/client.json > $CLIENT_LOG 2>&1 &
CLIENT_PID=$!
sleep 2.0
if ! kill -0 $CLIENT_PID 2>/dev/null; then
    fail "phase2 client 启动失败"
    cat $CLIENT_LOG
    exit 1
fi
info "phase2 server PID=$SERVER_PID, client PID=$CLIENT_PID"

snap_p2() {
    pe1=$(grep -c "outbound/direct\[to-exit1\]" $SERVER_LOG)
    pe2=$(grep -c "outbound/direct\[to-exit2\]" $SERVER_LOG)
    pe3=$(grep -c "outbound/direct\[to-exit3\]" $SERVER_LOG)
    pdefault=$(grep -c "outbound/direct\[to-default\]" $SERVER_LOG)
}

# ── T_RR_11: per-flow a.test → reserved=1 → to-exit1 ────────────────────────
snap_p2; BASE_P2E1=$pe1; BASE_P2E2=$pe2; BASE_P2E3=$pe3
info "[T_RR_11] curl a.test → wg_reserved_mark_out=1 → server 端 outbound to-exit1"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://a.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_11a curl a.test 通"
else
    fail "T_RR_11a curl a.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
snap_p2
D1=$((pe1 - BASE_P2E1)); D2=$((pe2 - BASE_P2E2)); D3=$((pe3 - BASE_P2E3))
if [ "$D1" -ge 1 ] && [ "$D2" = "0" ] && [ "$D3" = "0" ]; then
    pass "T_RR_11b a.test → to-exit1（增量 Δe1=$D1 Δe2=$D2 Δe3=$D3）"
else
    fail "T_RR_11b a.test 路由错（增量 Δe1=$D1 Δe2=$D2 Δe3=$D3，期望 Δe1≥1, 其他 0）"
    tail -20 $SERVER_LOG
fi

# ── T_RR_12: per-flow b.test → reserved=2 → to-exit2 ────────────────────────
snap_p2; BASE_P2E1=$pe1; BASE_P2E2=$pe2; BASE_P2E3=$pe3
info "[T_RR_12] curl b.test → wg_reserved_mark_out=2 → to-exit2"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://b.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_12a curl b.test 通"
else
    fail "T_RR_12a curl b.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
snap_p2
D1=$((pe1 - BASE_P2E1)); D2=$((pe2 - BASE_P2E2)); D3=$((pe3 - BASE_P2E3))
if [ "$D2" -ge 1 ] && [ "$D1" = "0" ] && [ "$D3" = "0" ]; then
    pass "T_RR_12b b.test → to-exit2 (单 tunnel 不同 flow，per-flow reserved 切换成功)"
else
    fail "T_RR_12b b.test 路由错（增量 Δe1=$D1 Δe2=$D2 Δe3=$D3）"
    tail -20 $SERVER_LOG
fi

# ── T_RR_13: per-flow c.test → reserved=3 → to-exit3 ────────────────────────
snap_p2; BASE_P2E1=$pe1; BASE_P2E2=$pe2; BASE_P2E3=$pe3
info "[T_RR_13] curl c.test → wg_reserved_mark_out=3 → to-exit3"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://c.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_13a curl c.test 通"
else
    fail "T_RR_13a curl c.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
snap_p2
D1=$((pe1 - BASE_P2E1)); D2=$((pe2 - BASE_P2E2)); D3=$((pe3 - BASE_P2E3))
if [ "$D3" -ge 1 ] && [ "$D1" = "0" ] && [ "$D2" = "0" ]; then
    pass "T_RR_13b c.test → to-exit3 (per-flow 三方向都对)"
else
    fail "T_RR_13b c.test 路由错（增量 Δe1=$D1 Δe2=$D2 Δe3=$D3）"
    tail -20 $SERVER_LOG
fi

# ── T_RR_14: 流量隔离 —— phase2 跑完没有 1 个错落 to-default ────────────────
snap_p2
if [ "$pdefault" = "0" ]; then
    pass "T_RR_14 phase 2 to-default Δ=0 (per-flow reserved 端到端都对得上)"
else
    fail "T_RR_14 phase 2 有 $pdefault 条漏到 to-default（per-flow 链路某处掉了 reserved）"
    tail -25 $SERVER_LOG
fi

info "清理 phase2..."
kill $CLIENT_PID $SERVER_PID 2>/dev/null
wait $CLIENT_PID $SERVER_PID 2>/dev/null

# ── Phase 3: 1 outbound 0 rule，SO_MARK 自动从 WG reserved 派生 ───────────────
# server.json 退化成 "endpoints + 1 default outbound + final"，没有任何 route
# 规则跟 routing_mark 静态配置。验证：client 端用 phase 2 的 wg_reserved_mark_out
# 1/2/3 分别打 mark，server 端 dialer 看到 metadata.RoutingMarkOverride 非 0
# 就 setsockopt(SO_MARK)。用 nft mangle output 计数器验证 mark 真打上了。
info ""
info "[Phase 3] 启动 1-outbound 简化拓扑（验证 SO_MARK 自动从 reserved 派生）"
cp /etc/sb/server-phase3.json /etc/sb/server.json
SERVER_LOG=/tmp/server-phase3.log

# 装一组 nft 计数器（mangle output 不改包，仅统计 SO_MARK 命中）
nft -f - <<'EOF'
table inet mark_test {
    chain output {
        type filter hook output priority 0; policy accept;
        meta mark 0x1 counter comment "mark-1"
        meta mark 0x2 counter comment "mark-2"
        meta mark 0x3 counter comment "mark-3"
        meta mark 0x4 counter comment "mark-4"
    }
}
EOF

info "启动 sing-box server (phase 3 简化 config)"
sing-box-nvpn run -c /etc/sb/server.json > $SERVER_LOG 2>&1 &
SERVER_PID=$!
sleep 1.5
if ! kill -0 $SERVER_PID 2>/dev/null; then
    fail "phase3 server 启动失败"
    cat $SERVER_LOG
    exit 1
fi

# client 沿用 phase 2 swap 后的版本（已经被 phase 2 的 reload 改到 swap 了）
# 或者直接用 client-phase2.json（per-flow 单 tunnel）
cp /etc/sb/client-phase2.json /etc/sb/client.json
info "启动 sing-box client (c netns, 用 phase2 per-flow 单 tunnel)"
ip netns exec c sing-box-nvpn run -c /etc/sb/client.json > $CLIENT_LOG 2>&1 &
CLIENT_PID=$!
sleep 2.0
if ! kill -0 $CLIENT_PID 2>/dev/null; then
    fail "phase3 client 启动失败"
    cat $CLIENT_LOG
    exit 1
fi
info "phase3 server PID=$SERVER_PID, client PID=$CLIENT_PID"

nft_count() {
    # nft -j outputs "packets": N (with optional space). Match both forms.
    nft -j list table inet mark_test 2>/dev/null \
        | grep -oE '"packets":[[:space:]]*[0-9]+' \
        | grep -oE '[0-9]+'
}

# 三发 curl，每发 1 个 mark
mark_counts=($(nft_count))
BASE_M1=${mark_counts[0]:-0}; BASE_M2=${mark_counts[1]:-0}; BASE_M3=${mark_counts[2]:-0}
info "[T_RR_15] curl a.test → reserved=1 → SO_MARK=0x1 (nft mark counter 应增加)"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://a.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_15a curl a.test 通"
else
    fail "T_RR_15a curl a.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
mark_counts=($(nft_count))
DM1=$((${mark_counts[0]:-0} - BASE_M1))
DM2=$((${mark_counts[1]:-0} - BASE_M2))
DM3=$((${mark_counts[2]:-0} - BASE_M3))
if [ "$DM1" -ge 1 ] && [ "$DM2" = "0" ] && [ "$DM3" = "0" ]; then
    pass "T_RR_15b nft mark 计数 ΔM1=$DM1 ΔM2=$DM2 ΔM3=$DM3（reserved→SO_MARK 自动生效）"
else
    fail "T_RR_15b nft mark 计数错（ΔM1=$DM1 ΔM2=$DM2 ΔM3=$DM3，期望 ΔM1≥1 其他 0）"
fi

# T_RR_16: b.test
BASE_M1=${mark_counts[0]:-0}; BASE_M2=${mark_counts[1]:-0}; BASE_M3=${mark_counts[2]:-0}
info "[T_RR_16] curl b.test → reserved=2 → SO_MARK=0x2"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://b.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_16a curl b.test 通"
else
    fail "T_RR_16a curl b.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
mark_counts=($(nft_count))
DM1=$((${mark_counts[0]:-0} - BASE_M1))
DM2=$((${mark_counts[1]:-0} - BASE_M2))
DM3=$((${mark_counts[2]:-0} - BASE_M3))
if [ "$DM2" -ge 1 ] && [ "$DM1" = "0" ] && [ "$DM3" = "0" ]; then
    pass "T_RR_16b nft ΔM2=$DM2（b.test 走 mark=2）"
else
    fail "T_RR_16b nft 计数错（ΔM1=$DM1 ΔM2=$DM2 ΔM3=$DM3）"
fi

# T_RR_17: c.test
BASE_M1=${mark_counts[0]:-0}; BASE_M2=${mark_counts[1]:-0}; BASE_M3=${mark_counts[2]:-0}
info "[T_RR_17] curl c.test → reserved=3 → SO_MARK=0x3"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://c.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_17a curl c.test 通"
else
    fail "T_RR_17a curl c.test 失败 (HTTP $RESULT)"
fi
sleep 0.5
mark_counts=($(nft_count))
DM1=$((${mark_counts[0]:-0} - BASE_M1))
DM2=$((${mark_counts[1]:-0} - BASE_M2))
DM3=$((${mark_counts[2]:-0} - BASE_M3))
if [ "$DM3" -ge 1 ] && [ "$DM1" = "0" ] && [ "$DM2" = "0" ]; then
    pass "T_RR_17b nft ΔM3=$DM3（c.test 走 mark=3）"
else
    fail "T_RR_17b nft 计数错（ΔM1=$DM1 ΔM2=$DM2 ΔM3=$DM3）"
fi

# T_RR_18: server log 验证 —— phase 3 只有一个 outbound "out"，所有命中都该
# 落在它身上（没有任何 to-exit-* 或 to-default 出现），证明配置简化生效
OUT_HITS=$(grep -c "outbound/direct\[out\]" $SERVER_LOG)
NOT_OUT=$(grep -cE "outbound/direct\[(to-exit-?[0-9]+|to-default)\]" $SERVER_LOG)
if [ "$OUT_HITS" -ge 3 ] && [ "$NOT_OUT" = "0" ]; then
    pass "T_RR_18 server outbound 落点：[out]=$OUT_HITS [其他]=$NOT_OUT（单 outbound 跑通）"
else
    fail "T_RR_18 server outbound 落点错（[out]=$OUT_HITS [其他]=$NOT_OUT，期望 ≥3 / 0）"
fi

info "清理 phase3 client（保留 server 给 ICMP 测试用）..."
kill $CLIENT_PID 2>/dev/null
wait $CLIENT_PID 2>/dev/null

# ── Phase 3 ICMP: ping → per-flow reserved → server SO_MARK → nft mark=4 ────
# Regression for two coupled bugs that broke ICMP-through-form-B SNAT:
#   1. protocol/wireguard/endpoint.go::NewDirectRouteConnection 不读
#      metadata.WireGuardReservedOutbound → per-flow cache 永远 miss → 包带
#      reserved=0 离开 client。registerFlowReserved 之前在 ICMP 上也错走
#      proto=6 (TCP) → 即使被调到也存进错误 key。
#   2. common/dialer/default.go::wrapDialerControl 把 d.Control 设为 nil →
#      direct outbound NewDirectRouteConnection 拿 .Control 给 ping 原生 raw
#      socket 用，得到 nil → 服务端 ICMP 永远没 SO_MARK → nft mark=4 不命中。
#
# 用户在生产 form B 下 ping 1.2.3.4 SNAT 失败就是这俩。下面 T_RR_19 全链路
# 验证：client 端给 ICMP 打 reserved=4，服务端期望 nft mark=4 计数器递增。
info ""
info "[Phase 3 ICMP] 启动 client (c netns) with TUN inbound for 192.0.2.5/32"
cp /etc/sb/client-phase3-icmp.json /etc/sb/client.json
CLIENT_LOG=/tmp/client-phase3-icmp.log
ip netns exec c sing-box-nvpn run -c /etc/sb/client.json > $CLIENT_LOG 2>&1 &
CLIENT_PID=$!
sleep 2.5
if ! kill -0 $CLIENT_PID 2>/dev/null; then
    fail "phase3 icmp client 启动失败"
    cat $CLIENT_LOG
    # 服务端还在跑，可以继续清理
fi

# auto_route=false → 我们手动给 192.0.2.5 装一条到 tun-c 的 host route。
# 这样从 c netns 发出的 ping 才会被路由进 sing-box TUN inbound。
ip netns exec c ip route add 192.0.2.5/32 dev tun-c 2>/dev/null || \
    info "WARN: ip route add 失败（tun-c 没起来？继续，T_RR_19 会失败暴露原因）"

# 基线快照
mark_counts=($(nft_count))
BASE_M1=${mark_counts[0]:-0}; BASE_M2=${mark_counts[1]:-0}
BASE_M3=${mark_counts[2]:-0}; BASE_M4=${mark_counts[3]:-0}

info "[T_RR_19] ping 192.0.2.5 → reserved=4 → SO_MARK=0x4 (nft mark=4 应增加)"
# ping 192.0.2.5 是 TEST-NET-1，永远没人回应；只验证服务端 raw socket 出包带 mark
# -c 3 -W 1 跑 3 包 1s timeout；忽略 exit code（target 无人 reply 必然非零）
ip netns exec c ping -c 3 -W 1 192.0.2.5 > /dev/null 2>&1 || true
sleep 1.0

mark_counts=($(nft_count))
DM1=$((${mark_counts[0]:-0} - BASE_M1))
DM2=$((${mark_counts[1]:-0} - BASE_M2))
DM3=$((${mark_counts[2]:-0} - BASE_M3))
DM4=$((${mark_counts[3]:-0} - BASE_M4))
if [ "$DM4" -ge 1 ] && [ "$DM1" = "0" ] && [ "$DM2" = "0" ] && [ "$DM3" = "0" ]; then
    pass "T_RR_19a nft ΔM4=$DM4 (ICMP per-flow reserved → server SO_MARK 端到端)"
else
    fail "T_RR_19a nft 计数错 (ΔM1=$DM1 ΔM2=$DM2 ΔM3=$DM3 ΔM4=$DM4，期望 ΔM4≥1 其他 0)"
    info "client log (tail 30):"
    tail -30 $CLIENT_LOG
    info "server log (tail 30):"
    tail -30 $SERVER_LOG
fi

# 二次确认：服务端日志该有 ICMP outbound 落点跟 metadata.WireGuardReservedOutbound 处理
# 服务端 form B 配置只有 1 个 outbound "out"。ICMP 走 NewDirectRouteConnection
# 直连，sing-box 会 log "linked icmp connection from ... to 192.0.2.5"
if grep -qE 'linked icmp|outbound.*direct.*\[out\].*192\.0\.2\.5' $SERVER_LOG; then
    pass "T_RR_19b server 日志确认 ICMP 走 direct outbound[out]"
else
    fail "T_RR_19b server 日志未见 ICMP outbound 命中"
    info "server log grep icmp/out/192.0.2.5:"
    grep -E 'icmp|outbound|192\.0\.2\.5' $SERVER_LOG | tail -20
fi

info "清理 phase3 icmp..."
kill $CLIENT_PID 2>/dev/null
wait $CLIENT_PID 2>/dev/null
kill $SERVER_PID 2>/dev/null
wait $SERVER_PID 2>/dev/null
nft delete table inet mark_test 2>/dev/null || true

# ── T_RR_20: endpoint cache + force handshake 恢复 ───────────────────────────
# 验证服务端重启后能立即恢复所有隧道（而不是等 client persistent_keepalive，
# 默认 25s）。流程：
#   1. server 启动开 endpoint cache（dump 间隔 1s 方便测试）
#   2. client phase2 单 tunnel 起来，跑一发 curl 让 server 学到 endpoint
#   3. 等 ~2s 让 dump 写盘
#   4. kill -9 server（模拟硬重启，不让优雅 shutdown 跑 final dump）
#   5. 立即重启 server，同一份 config 同一份 cache 文件
#   6. 重启后 2s 内 client 再跑一发 curl —— 必须通（说明 force handshake 起作用）
#   7. 对照：用 client persistent_keepalive 重新算时间，老 client 上 keepalive
#      间隔是 25s（在 client-phase2.json 里），如果没有 cache 就得等这么久
info ""
info "[T_RR_20] 服务端重启 endpoint cache 恢复测试"
# 用 phase3-cache server，新的 cache 文件路径
cp /etc/sb/server-phase3-cache.json /etc/sb/server.json
SERVER_LOG=/tmp/server-phase3-cache.log
CACHE_FILE=/tmp/wg-endpoint-cache.json
rm -f $CACHE_FILE
info "启动 sing-box server (cache_file=$CACHE_FILE, dump=1s)"
sing-box-nvpn run -c /etc/sb/server.json > $SERVER_LOG 2>&1 &
SERVER_PID=$!
sleep 1.5
if ! kill -0 $SERVER_PID 2>/dev/null; then
    fail "T_RR_20 server 启动失败"
    cat $SERVER_LOG
fi

# Client 用 phase2 单 tunnel，已经放在 /etc/sb/client-phase2.json
cp /etc/sb/client-phase2.json /etc/sb/client.json
CLIENT_LOG=/tmp/client-phase3-cache.log
info "启动 sing-box client (c netns)"
ip netns exec c sing-box-nvpn run -c /etc/sb/client.json > $CLIENT_LOG 2>&1 &
CLIENT_PID=$!
sleep 2.0
if ! kill -0 $CLIENT_PID 2>/dev/null; then
    fail "T_RR_20 client 启动失败"
    cat $CLIENT_LOG
fi

# 一发 curl 触发握手，server 学到 client endpoint
info "[T_RR_20a] 初始 curl 让 server 学到 endpoint"
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://a.test:8080/hello)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_20a 初始 curl 通 (HTTP $RESULT)"
else
    fail "T_RR_20a 初始 curl 失败 (HTTP $RESULT)，wg tunnel 没起"
fi

# 等 cache dump 写盘（1s 间隔，等 2.5s 保险）
sleep 2.5

if [ -f "$CACHE_FILE" ]; then
    PEERS_IN_CACHE=$(jq '.peers | length' < $CACHE_FILE 2>/dev/null || echo 0)
    if [ "$PEERS_IN_CACHE" -ge 1 ]; then
        pass "T_RR_20b cache 文件已写 $CACHE_FILE，含 $PEERS_IN_CACHE peer"
    else
        fail "T_RR_20b cache 文件存在但没 peer ($PEERS_IN_CACHE)"
        cat $CACHE_FILE
    fi
else
    fail "T_RR_20b cache 文件 $CACHE_FILE 不存在"
    ls -la /tmp/wg-* 2>/dev/null || true
fi

# 硬杀 server（kill -9 跳过任何 graceful dump 路径，模拟真实 crash）
info "[T_RR_20c] kill -9 server 模拟硬重启"
kill -9 $SERVER_PID 2>/dev/null
wait $SERVER_PID 2>/dev/null

# 立即重启 server
info "[T_RR_20d] 立即重启 server"
T_RESTART_START=$(date +%s.%N)
sing-box-nvpn run -c /etc/sb/server.json > $SERVER_LOG.restart 2>&1 &
SERVER_PID=$!
sleep 0.5  # 给 sing-box 起 listener 的时间

# server 起来 + restore 已经跑 + force handshake 已发，等 1s 让 client 收到 + 响应
sleep 1.0

# 现在跑 curl，必须迅速通
info "[T_RR_20e] 重启 ~1.5s 后 curl 必须立刻通（不该等 25s keepalive）"
T_CURL_START=$(date +%s.%N)
RESULT=$($CURL_PFX -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://a.test:8080/hello)
T_CURL_END=$(date +%s.%N)
CURL_ELAPSED=$(echo "$T_CURL_END - $T_CURL_START" | bc -l 2>/dev/null)
RESTART_TO_OK=$(echo "$T_CURL_END - $T_RESTART_START" | bc -l 2>/dev/null)
if [ "$RESULT" = "200" ]; then
    pass "T_RR_20e curl 通 (HTTP $RESULT), curl 用时 ${CURL_ELAPSED}s，重启到通信恢复 ${RESTART_TO_OK}s"
else
    fail "T_RR_20e curl 失败 (HTTP $RESULT), 用时 ${CURL_ELAPSED}s — endpoint cache restore 没生效"
    info "server log tail:"
    tail -30 $SERVER_LOG.restart
    info "client log tail:"
    tail -20 $CLIENT_LOG
fi

# 二次确认：server 日志该有 "endpoint cache restore: N peer(s) restored" 行
if grep -qE 'endpoint cache restore.*peer\(s\) restored' $SERVER_LOG.restart; then
    pass "T_RR_20f server 日志确认 cache restore 跑过"
else
    fail "T_RR_20f server 日志未见 cache restore"
    grep -iE 'cache|restore|handshake' $SERVER_LOG.restart | tail -10
fi

info "清理 T_RR_20..."
kill $CLIENT_PID $SERVER_PID 2>/dev/null
wait $CLIENT_PID $SERVER_PID 2>/dev/null
rm -f $CACHE_FILE

kill $CADDY_PID 2>/dev/null
ip netns del c 2>/dev/null || true

echo ""
if [ "$FAILED" = "0" ]; then
    echo -e "${GREEN}========================================${NC}"
    echo -e "${GREEN}  reserved-routing 所有测试通过${NC}"
    echo -e "${GREEN}========================================${NC}"
    exit 0
else
    echo -e "${RED}========================================${NC}"
    echo -e "${RED}  有失败用例 — 看上面 ✗ 行${NC}"
    echo -e "${RED}========================================${NC}"
    exit 1
fi
