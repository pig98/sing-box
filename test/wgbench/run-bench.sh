#!/bin/bash
# wg-bench: sing-box WireGuard endpoint 规模 benchmark
#
# 测什么：
#   - startup_ms      启动到 ready 的耗时（含 N 个 peer 的 IpcSet 解析）
#   - rss_mb          稳态 RSS（idle 状态，N peer 配置驻留的内存）
#   - idle_cpu_pct    稳态 CPU 占用（idle，应接近 0；非 0 说明有 retry/keepalive 噪声）
#   - reload_ms       hot-reload 一次的耗时（UpdatePeers fast path，N peer 全量 IpcSet）
#
# 不测什么：
#   - 不测吞吐：peer 都指 127.0.0.1:9 (UDP discard)，没人响应，没有真握手/数据流量
#   - 不测多 endpoint：5w endpoint 直接 OOM，这个测试只测单 endpoint 多 peer 场景
#
# 输出 CSV 到 stdout，方便 docker run | tee 收。

set -u

PEERS_LIST=${PEERS_LIST:-"100 500 1000 5000 10000 50000"}
SETTLE_SEC=${SETTLE_SEC:-3}     # 启动后等多久再采 RSS
CPU_SAMPLE_SEC=${CPU_SAMPLE_SEC:-5}  # CPU 采样窗口
RELOAD_TIMEOUT_SEC=${RELOAD_TIMEOUT_SEC:-300}  # 5w peer reload 实测要 30s，给充裕余量

ACTIVE_CFG=/tmp/active.json
SB_LOG=/tmp/sb.log
SB_BIN=/usr/local/bin/sing-box-nvpn
GEN_BIN=/usr/local/bin/wg-bench-gen

cyan()   { printf '\033[0;36m%s\033[0m\n' "$*" >&2; }
green()  { printf '\033[0;32m%s\033[0m\n' "$*" >&2; }
yellow() { printf '\033[0;33m%s\033[0m\n' "$*" >&2; }
red()    { printf '\033[0;31m%s\033[0m\n' "$*" >&2; }

# CLK_TCK 在容器里几乎都是 100
CLK_TCK=$(getconf CLK_TCK 2>/dev/null || echo 100)

now_ms() { date +%s%3N; }

# wait_log_line PATTERN PID TIMEOUT_S
# 等 SB_LOG 里出现 PATTERN（grep -F），或 PID 死掉，或超时
wait_log_line() {
    local pat="$1"
    local pid="$2"
    local timeout_ms=$(( ${3:-30} * 1000 ))
    local start=$(now_ms)
    while true; do
        if grep -F -q "$pat" "$SB_LOG" 2>/dev/null; then
            return 0
        fi
        if ! kill -0 "$pid" 2>/dev/null; then
            red "process $pid died waiting for: $pat"
            tail -10 "$SB_LOG" >&2
            return 2
        fi
        local elapsed=$(( $(now_ms) - start ))
        if [ "$elapsed" -gt "$timeout_ms" ]; then
            red "timeout (${timeout_ms}ms) waiting for: $pat"
            tail -20 "$SB_LOG" >&2
            return 1
        fi
        # 短轮询不影响测量精度（启动通常 >100ms）
        sleep 0.02
    done
}

rss_mb_of() {
    local pid="$1"
    local kb=$(awk '/^VmRSS/{print $2}' "/proc/$pid/status" 2>/dev/null)
    if [ -z "$kb" ]; then echo "-"; return; fi
    echo $(( kb / 1024 ))
}

# cpu_ticks PID  → 进程累计 user+sys ticks
cpu_ticks_of() {
    local pid="$1"
    awk '{print $14+$15}' "/proc/$pid/stat" 2>/dev/null || echo 0
}

run_one() {
    local n="$1"

    cyan "──── n=$n ────"

    # 生成 v1（无 keepalive）+ v2（所有 peer 加 keepalive=25 → UpdatePeers fast path）
    "$GEN_BIN" -n "$n" -seed "bench-$n" -out /tmp/v1.json 2>/dev/null
    "$GEN_BIN" -n "$n" -seed "bench-$n" -keepalive 25 -out /tmp/v2.json 2>/dev/null

    cp /tmp/v1.json "$ACTIVE_CFG"
    : > "$SB_LOG"

    # ── 启动 sing-box，测启动时间 ──────────────────────────────────────────
    local t_start=$(now_ms)
    "$SB_BIN" run -c "$ACTIVE_CFG" > "$SB_LOG" 2>&1 &
    local pid=$!

    # sing-box 启动完成的稳定 marker：clash-api 端点或 endpoint started 行
    # 我们的 config 关了 clash-api（不需要），所以等 endpoint 起好的 marker。
    # sing-box 在 endpoint 起完后会打 "sing-box started"（v1.10+）
    if ! wait_log_line "sing-box started" "$pid" 120; then
        red "n=$n: sing-box 没起来"
        kill "$pid" 2>/dev/null
        wait "$pid" 2>/dev/null
        echo "$n,FAIL_STARTUP,-,-,-"
        return
    fi
    local t_started=$(now_ms)
    local startup_ms=$(( t_started - t_start ))

    # ── 等稳态 ──────────────────────────────────────────────────────────
    sleep "$SETTLE_SEC"

    # 进程可能在 settle 期间挂掉（例如启动 OK 但 trap 段错误）
    if ! kill -0 "$pid" 2>/dev/null; then
        red "n=$n: sing-box settle 期间挂了"
        echo "$n,DIED_AFTER_START,-,-,-"
        return
    fi

    # ── 采 RSS ─────────────────────────────────────────────────────────
    local rss_mb=$(rss_mb_of "$pid")

    # ── 采 CPU（CPU_SAMPLE_SEC 窗口内的 user+sys ticks） ────────────────
    local c0=$(cpu_ticks_of "$pid")
    sleep "$CPU_SAMPLE_SEC"
    local c1=$(cpu_ticks_of "$pid")
    local cpu_ticks=$(( c1 - c0 ))
    # ticks per second per core = CLK_TCK；CPU_SAMPLE_SEC 秒一个核 = CLK_TCK*CPU_SAMPLE_SEC ticks
    # CPU% (单核刻度，可超 100% 表示多核) = ticks / (CLK_TCK * CPU_SAMPLE_SEC) * 100
    local cpu_pct=$(awk -v t="$cpu_ticks" -v hz="$CLK_TCK" -v s="$CPU_SAMPLE_SEC" \
        'BEGIN{printf "%.1f", t/(hz*s)*100}')

    # ── 测 hot-reload：cp v2 + SIGHUP + 等 "peers updated" 计数 ── ─────
    # 用 awk 计数（busybox grep -c 在某些场景多行输出，整数比较会炸）
    local pre_reload=$(awk '/peers updated without tunnel restart/{c++}END{print c+0}' "$SB_LOG" 2>/dev/null)
    [ -z "$pre_reload" ] && pre_reload=0
    cp /tmp/v2.json "$ACTIVE_CFG"
    local t_sighup=$(now_ms)
    kill -HUP "$pid"
    # 等 "peers updated" 行出现（UpdatePeers fast path 成功标记）
    # 大 N 时可能要十几秒，给充裕的 timeout
    local reload_ms="TIMEOUT"
    local deadline=$(( $(now_ms) + RELOAD_TIMEOUT_SEC * 1000 ))
    while [ "$(now_ms)" -lt "$deadline" ]; do
        if ! kill -0 "$pid" 2>/dev/null; then
            reload_ms="DIED"
            break
        fi
        local now_count=$(awk '/peers updated without tunnel restart/{c++}END{print c+0}' "$SB_LOG" 2>/dev/null)
        [ -z "$now_count" ] && now_count=0
        if [ "$now_count" -gt "$pre_reload" ]; then
            reload_ms=$(( $(now_ms) - t_sighup ))
            break
        fi
        sleep 0.02
    done

    # ── 清理 ──────────────────────────────────────────────────────────
    # 在杀掉之前再采一次 CPU——keepalive=25 已开启，这次反映"N peer 全开 keepalive
    # 的稳态 CPU"，跟 idle 列对比能看出 keepalive 真实开销
    local cpu_pct_ka="-"
    if [ "$reload_ms" != "TIMEOUT" ] && [ "$reload_ms" != "DIED" ]; then
        local ck0=$(cpu_ticks_of "$pid")
        sleep "$CPU_SAMPLE_SEC"
        local ck1=$(cpu_ticks_of "$pid")
        local cpu_ka_ticks=$(( ck1 - ck0 ))
        cpu_pct_ka=$(awk -v t="$cpu_ka_ticks" -v hz="$CLK_TCK" -v s="$CPU_SAMPLE_SEC" \
            'BEGIN{printf "%.1f", t/(hz*s)*100}')
    fi

    kill "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null

    echo "$n,$startup_ms,$rss_mb,$cpu_pct,$reload_ms,$cpu_pct_ka"
}

# ── main ──
yellow "wg-bench: n in [$PEERS_LIST]"
yellow "settle=$SETTLE_SEC cpu_window=$CPU_SAMPLE_SEC reload_timeout=$RELOAD_TIMEOUT_SEC CLK_TCK=$CLK_TCK"
echo
echo "n,startup_ms,rss_mb,idle_cpu_pct,reload_ms,keepalive_cpu_pct"

for n in $PEERS_LIST; do
    run_one "$n"
done

green "==== done ===="
