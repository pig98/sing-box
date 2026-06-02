#!/bin/bash
# nvpn-hotreload stress test
# 同时跑：
#   - N 个 curl worker（每个无限循环，HTTP CONNECT 走 7890）
#   - 1 个 SIGHUP rotator（在 v6/v7/v8/v9 间随机轮转）
# 持续 DURATION 秒，结束后检查：
#   - sing-box 进程 PID 始终不变（全程没走 stop-restart 路径）
#   - 没有任何 panic / race 错误
#   - reload 次数 ≥ 期望值
#
# 用法（race 模式）：
#   docker build -f test/hotreload/Dockerfile.race -t sb-hotreload-stress .
#   docker run --rm -e MODE=stress sb-hotreload-stress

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

# 参数：默认中等强度，可通过环境变量覆盖
WORKERS=${STRESS_WORKERS:-8}
DURATION=${STRESS_DURATION:-25}
SIGHUP_INTERVAL_MS=${STRESS_SIGHUP_INTERVAL_MS:-80}

info "stress params: WORKERS=$WORKERS, DURATION=${DURATION}s, SIGHUP_INTERVAL=${SIGHUP_INTERVAL_MS}ms"

# ── setup ──────────────────────────────────────────────────────────────────

info "准备 caddy + 配置"
dd if=/dev/zero of=/srv/bigfile bs=1M count=1 status=none

caddy run --config /etc/Caddyfile --adapter caddyfile > /tmp/caddy.log 2>&1 &
CADDY_PID=$!
sleep 0.5

echo "127.0.0.1 upstream.local" >> /etc/hosts

# 起点用 v6（已带 dns 段），后续轮转都是 rules-only 变化，全程不会 stop-restart
cp /etc/sb/v6.json $ACTIVE_CFG
sing-box-nvpn run -c $ACTIVE_CFG > $SB_LOG 2>&1 &
SB_PID=$!
sleep 1.5

if ! kill -0 $SB_PID 2>/dev/null; then
    fail "sing-box 启动失败"
    cat $SB_LOG
    exit 1
fi
info "sing-box PID=$SB_PID started; caddy PID=$CADDY_PID"

# ── 启动 curl workers ──────────────────────────────────────────────────────

WORKER_PIDS=()
WORKER_OUT=/tmp/workers.log
> $WORKER_OUT

worker_loop() {
    local id=$1
    local end=$2
    local ok=0
    local bad=0
    while [ "$(date +%s)" -lt "$end" ]; do
        # --max-time 短一点，避免被一次 reload 卡住
        code=$(curl -s --max-time 2 -o /dev/null -w "%{http_code}" \
            -x 127.0.0.1:7890 http://upstream.local:8080/hello 2>/dev/null || echo 000)
        # 200 或 502 都算正常路径（block 返回 502/000 也是合法语义）；
        # 唯一不能接受的是 sing-box 死掉（curl 立刻 connection refused）→ 实际表现为持续 000。
        # 简单计数即可，重点看后面 PID。
        if [ "$code" = "200" ] || [ "$code" = "502" ]; then
            ok=$((ok+1))
        else
            bad=$((bad+1))
        fi
    done
    echo "worker $id: ok=$ok bad=$bad" >> $WORKER_OUT
}

END_TS=$(( $(date +%s) + DURATION ))
info "启动 $WORKERS 个 curl worker，运行 ${DURATION}s"
for i in $(seq 1 $WORKERS); do
    worker_loop $i $END_TS &
    WORKER_PIDS+=($!)
done

# ── 启动 SIGHUP rotator ────────────────────────────────────────────────────

CONFIGS=(/etc/sb/v6.json /etc/sb/v7.json /etc/sb/v8.json /etc/sb/v9.json /etc/sb/v10.json /etc/sb/v11.json /etc/sb/v12.json)
ROTATOR_END=$END_TS

rotator_loop() {
    local i=0
    while [ "$(date +%s)" -lt "$ROTATOR_END" ]; do
        local cfg=${CONFIGS[$((i % ${#CONFIGS[@]}))]}
        cp "$cfg" $ACTIVE_CFG
        kill -HUP $SB_PID 2>/dev/null || break
        # sleep N ms
        sleep "$(awk "BEGIN{print $SIGHUP_INTERVAL_MS / 1000}")"
        i=$((i+1))
    done
    echo "rotator: total=$i sighups" >> $WORKER_OUT
}

info "启动 SIGHUP rotator（每 ${SIGHUP_INTERVAL_MS}ms 轮转一次配置）"
rotator_loop &
ROTATOR_PID=$!

# ── 等所有 worker + rotator 结束 ──────────────────────────────────────────

for pid in "${WORKER_PIDS[@]}"; do
    wait "$pid" 2>/dev/null
done
wait $ROTATOR_PID 2>/dev/null

info "stress run finished"
cat $WORKER_OUT | sed 's/^/      /'

# ── 检查 1：sing-box PID 不变 ──────────────────────────────────────────────

CURRENT_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$SB_PID" = "$CURRENT_PID" ] && kill -0 $SB_PID 2>/dev/null; then
    pass "STRESS-1 sing-box PID=$SB_PID 全程不变 — 没走 stop-restart"
else
    fail "STRESS-1 sing-box PID 变化或退出（START=$SB_PID, NOW=$CURRENT_PID）"
fi

# ── 检查 2：日志无 panic / race ───────────────────────────────────────────

if grep -q "panic:" $SB_LOG; then
    fail "STRESS-2 sing-box 日志含 panic"
    grep -A 10 "panic:" $SB_LOG | head -30
else
    pass "STRESS-2 sing-box 日志无 panic"
fi
# race detector 文件在 GORACE log_path 配置位置（/tmp/race.PID）
RACE_FILES=$(ls /tmp/race.* 2>/dev/null | head -5)
if [ -n "$RACE_FILES" ]; then
    fail "STRESS-3 race detector 报告了数据竞争："
    for f in $RACE_FILES; do
        echo "  -- $f --"
        head -50 "$f"
    done
else
    pass "STRESS-3 race detector 无报告 — 无数据竞争"
fi
if grep -qE "DATA RACE|WARNING: DATA RACE" $SB_LOG; then
    fail "STRESS-4 sing-box 日志含 DATA RACE 警告"
    grep -B 2 -A 20 "DATA RACE" $SB_LOG | head -60
else
    pass "STRESS-4 sing-box 日志无 DATA RACE 警告"
fi

# ── 检查 3：reload 次数 ≥ 期望（rotator 实际跑了多少次 SIGHUP） ───────────

EXPECTED_RELOADS=$(grep -E "rules reloaded without restart|config unchanged, no-op" $SB_LOG | wc -l)
ACTUAL_ROTATIONS=$(grep -oE "rotator: total=[0-9]+" $WORKER_OUT | head -1 | grep -oE "[0-9]+" || echo 0)
info "expected reload events from rotator=$ACTUAL_ROTATIONS, sing-box recorded reload-or-noop=$EXPECTED_RELOADS"
# 容忍：reload 数应在 rotator 触发次数附近（误差 ±20%）
if [ "$EXPECTED_RELOADS" -ge "$((ACTUAL_ROTATIONS * 8 / 10))" ]; then
    pass "STRESS-5 reload 事件计数符合预期"
else
    fail "STRESS-5 reload 事件计数偏低（rotator=$ACTUAL_ROTATIONS, recorded=$EXPECTED_RELOADS）"
fi

# ── 检查 4：stop-restart 路径未被触发 ──────────────────────────────────────

if grep -q "non-reloadable fields changed" $SB_LOG; then
    fail "STRESS-6 出现了非预期的 stop-restart（不应该发生：所有 config 都是 rules-only 差异）"
    grep "non-reloadable" $SB_LOG | head -5
else
    pass "STRESS-6 全程未触发 stop-restart 路径"
fi

# ── cleanup ────────────────────────────────────────────────────────────────

info "清理..."
kill $SB_PID 2>/dev/null
kill $CADDY_PID 2>/dev/null
wait 2>/dev/null

echo ""
if [ "$FAILED" = "0" ]; then
    echo -e "${GREEN}========================================${NC}"
    echo -e "${GREEN}  stress test 全部通过${NC}"
    echo -e "${GREEN}========================================${NC}"
    exit 0
else
    echo -e "${RED}========================================${NC}"
    echo -e "${RED}  stress test 有失败用例${NC}"
    echo -e "${RED}========================================${NC}"
    echo ""
    echo "=== sing-box 日志末 50 行 ==="
    tail -50 $SB_LOG
    exit 1
fi
