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

# ── T6: 连续多次 SIGHUP（v2 → v1 → v2）都热加载，PID 不变 ───────────────────

info "[T6] 连续 SIGHUP：v2 → v1 → v2，PID 应始终是 $SB_PID"
cp /etc/sb/v1.json $ACTIVE_CFG; kill -HUP $SB_PID; sleep 0.4
cp /etc/sb/v2.json $ACTIVE_CFG; kill -HUP $SB_PID; sleep 0.4
RELOAD_COUNT=$(grep -c "rules reloaded without restart" $SB_LOG || echo 0)
if kill -0 $SB_PID 2>/dev/null && [ "$RELOAD_COUNT" -ge 3 ]; then
    pass "T6 连续 SIGHUP：PID=$SB_PID 仍存活；热加载触发 $RELOAD_COUNT 次（≥ 3 = T4 那次 + 这里 2 次）"
else
    fail "T6 连续 SIGHUP 异常：alive=$(kill -0 $SB_PID 2>/dev/null && echo yes || echo no), reload_count=$RELOAD_COUNT"
fi

# ── T7: SIGHUP 但 config 无变化 → no-op ────────────────────────────────────

info "[T7] config 无变化的 SIGHUP 应输出 no-op"
kill -HUP $SB_PID; sleep 0.4
if grep -q "config unchanged, no-op" $SB_LOG; then
    pass "T7 unchanged SIGHUP no-op 生效"
else
    fail "T7 unchanged SIGHUP 没有 no-op 日志"
fi

# ── T8: 改 outbound（v3）触发 DiffOptions 走 stop-restart（PID 应变化） ────

info "[T8] 切到 v3 (新增 direct-alt outbound)：DiffOptions 应识别为 non-route 变化，走 stop-restart"
OLD_PID=$SB_PID
cp /etc/sb/v3.json $ACTIVE_CFG
kill -HUP $SB_PID
# stop-restart 需要时间：cancel + Close + 重建 instance + Start
sleep 3
# sing-box 重启后是个新进程，PID 变化（但同一个 systemd / shell parent 视角下，
# 旧 PID 短暂存在，然后 exec 新进程；实际上 cmd_run.go 内部循环里没 exec，
# 是同一 process 创建新 box.New。所以 PID 不变？让我们检查日志判断）。
# 关键看日志含 "non-route fields changed" 标记。
if grep -q "non-route fields changed, doing stop-restart" $SB_LOG; then
    pass "T8 outbound 变化触发 stop-restart 路径（DiffOptions 工作）"
else
    fail "T8 outbound 变化没走 stop-restart 路径"
fi

# 再次验证 sing-box 还能服务（restart 后应当能正常 proxy）
RESULT8=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT8" = "200" ]; then
    pass "T8b stop-restart 后 sing-box 仍可服务（200 OK）"
else
    fail "T8b stop-restart 后 sing-box 服务异常（HTTP $RESULT8）"
fi

# 找出当前 sing-box 进程（可能 PID 变了）
NEW_SB_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
info "OLD PID=$OLD_PID, NEW PID=$NEW_SB_PID"

# ── cleanup ────────────────────────────────────────────────────────────────

info "清理..."
kill $LONG_PID 2>/dev/null
kill $NEW_SB_PID 2>/dev/null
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
