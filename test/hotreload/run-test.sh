#!/bin/bash
# nvpn-hotreload PoC 端到端测试
# 运行环境：容器内（同时含 sing-box-nvpn / caddy / curl）
# 验证：SIGHUP 切换 v1.json → v2.json 时
#   - sing-box 进程不重启（PID 不变）
#   - 已建立的长连接不断
#   - 新规则下次匹配立即生效

set -u

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[0;33m'
NC='\033[0m'

pass() { echo -e "${GREEN}✓${NC} $*"; }
fail() { echo -e "${RED}✗${NC} $*"; FAILED=1; }
info() { echo -e "${YELLOW}→${NC} $*"; }

FAILED=0
SB_LOG=/tmp/sb.log
ACTIVE_CFG=/tmp/active.json
LONGCONN_OUT=/tmp/longconn.out

# ── setup ──────────────────────────────────────────────────────────────────

info "准备 bigfile (10MB) 给长连接 curl 用"
dd if=/dev/zero of=/srv/bigfile bs=1M count=10 status=none

info "启动 caddy（upstream，:8080）"
caddy run --config /etc/Caddyfile --adapter caddyfile > /tmp/caddy.log 2>&1 &
CADDY_PID=$!
sleep 0.5

# /etc/hosts 加 upstream.local → 127.0.0.1，让 sing-box 按 domain 规则匹配
echo "127.0.0.1 upstream.local" >> /etc/hosts

info "启动 sing-box-nvpn with v1 (无 block 规则)"
cp /etc/sb/v1.json $ACTIVE_CFG
sing-box-nvpn run -c $ACTIVE_CFG > $SB_LOG 2>&1 &
SB_PID=$!
sleep 1.5

if ! kill -0 $SB_PID 2>/dev/null; then
    fail "sing-box 启动失败"
    cat $SB_LOG
    exit 1
fi
info "sing-box PID=$SB_PID, caddy PID=$CADDY_PID"

# ── T1: v1 状态下 upstream.local → direct → 200 ────────────────────────────

info "[T1] v1 状态：curl upstream.local:8080/hello 应返回 200"
RESULT1=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT1" = "200" ]; then
    pass "T1 v1: upstream.local → direct → 200"
else
    fail "T1 v1: expected 200, got $RESULT1"
fi

# ── 启动长连接 curl ─────────────────────────────────────────────────────────

info "启动长连接 curl（10MB 文件，限速 50KB/s ≈ 200s 总耗时）"
rm -f $LONGCONN_OUT
( curl -s --max-time 60 --limit-rate 50K \
       -x 127.0.0.1:7890 http://upstream.local:8080/bigfile \
       -o $LONGCONN_OUT 2> /tmp/curl-longconn.err ) &
LONG_PID=$!

# 等 1.5s 确保长连接确实在下载
sleep 1.5
BYTES_BEFORE=$(stat -c %s $LONGCONN_OUT 2>/dev/null || echo 0)
info "长连接已下载 $BYTES_BEFORE bytes (应该 > 0)"
if [ "$BYTES_BEFORE" = "0" ]; then
    fail "长连接没启动 / 立即失败，无法测保活"
    cat /tmp/curl-longconn.err
fi

# ── 切换 v1 → v2 + SIGHUP ──────────────────────────────────────────────────

info "[switch] cp v2.json → active.json + kill -HUP $SB_PID"
cp /etc/sb/v2.json $ACTIVE_CFG
kill -HUP $SB_PID
sleep 0.8

# ── T2: sing-box 进程未重启 ────────────────────────────────────────────────

if kill -0 $SB_PID 2>/dev/null; then
    pass "T2 sing-box PID=$SB_PID 仍存活（未被 stop-restart）"
else
    fail "T2 sing-box PID=$SB_PID 已退出（说明走了旧的 stop-restart 路径）"
fi

# ── T3: 日志确认 hotreload ─────────────────────────────────────────────────

if grep -q "hotreload" $SB_LOG; then
    pass "T3 日志含 [hotreload] 标记"
    grep "hotreload" $SB_LOG | sed 's/^/      /'
else
    fail "T3 日志无 hotreload 标记 — SIGHUP 可能没触发新代码"
    tail -20 $SB_LOG
fi

# ── T4: v2 新规则立即生效 — upstream.local → block ─────────────────────────

info "[T4] v2 状态：curl upstream.local:8080/hello 应被 block 拦截"
# block outbound 通常表现为 502 或超时；只要不是 200 就算 block 生效
RESULT4=$(curl -s --max-time 4 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT4" != "200" ]; then
    pass "T4 v2 拦截规则生效：HTTP $RESULT4 (非 200)"
else
    fail "T4 v2 规则未生效：仍是 200，规则没切过去"
fi

# ── T5: 长连接保活 ─────────────────────────────────────────────────────────

sleep 1
BYTES_AFTER=$(stat -c %s $LONGCONN_OUT 2>/dev/null || echo 0)
info "长连接最新累计 $BYTES_AFTER bytes (vs 切换前 $BYTES_BEFORE)"
if [ "$BYTES_AFTER" -gt "$BYTES_BEFORE" ]; then
    pass "T5 长连接保活：reload 后仍在接收数据（$BYTES_BEFORE → $BYTES_AFTER bytes）"
else
    fail "T5 长连接断开：reload 后未再接收数据（卡在 $BYTES_BEFORE bytes）"
fi

# ── cleanup ────────────────────────────────────────────────────────────────

info "清理..."
kill $LONG_PID 2>/dev/null
kill $SB_PID 2>/dev/null
kill $CADDY_PID 2>/dev/null
wait 2>/dev/null

echo ""
if [ "$FAILED" = "0" ]; then
    echo -e "${GREEN}========================================${NC}"
    echo -e "${GREEN}  所有测试通过 — hot-reload PoC 验证完成${NC}"
    echo -e "${GREEN}========================================${NC}"
    exit 0
else
    echo -e "${RED}========================================${NC}"
    echo -e "${RED}  有失败用例 — 看上面 ✗ 行${NC}"
    echo -e "${RED}========================================${NC}"
    echo ""
    echo "=== sing-box 日志（末 30 行）==="
    tail -30 $SB_LOG
    exit 1
fi
