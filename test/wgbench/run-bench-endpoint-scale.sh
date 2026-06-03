#!/bin/bash
# wg-endpoint-scale-bench：N 个独立 wg endpoint 各 1 peer。
#
# 跟 run-bench.sh（单 endpoint N peer）对比看：
#   - 单 endpoint N peer：1 个 gVisor netstack 装 N 个 peer
#   - N endpoint × 1 peer：N 个 gVisor netstack 各装 1 peer
#
# 测的是 endpoint 维度的 fixed cost（gVisor stack + WG device + goroutines）。
# 跟 §15.5 单 endpoint bench 互补，验证 "多 endpoint 分流" 用例的可行规模。
#
# 输出 CSV：n, startup_ms, rss_mb, idle_cpu_pct, reload_ms
# 失败（OOM / startup 超时）会如实记录到 CSV 里，不 abort —— 一次跑完所有 N 才知道实际边界。

set -u

ENDPOINTS_LIST=${ENDPOINTS_LIST:-"100 500 1000 2000 5000 10000 50000"}
SETTLE_SEC=${SETTLE_SEC:-3}
CPU_SAMPLE_SEC=${CPU_SAMPLE_SEC:-5}
RELOAD_TIMEOUT_SEC=${RELOAD_TIMEOUT_SEC:-300}
SB_STARTUP_TIMEOUT_SEC=${SB_STARTUP_TIMEOUT_SEC:-600}
# ENDPOINT_SYSTEM=true → 每个 endpoint 用 OS TUN device（system=true），
# 跳 gVisor。要求 docker --privileged + sing-box 编译时去掉 with_gvisor tag。
ENDPOINT_SYSTEM=${ENDPOINT_SYSTEM:-false}

GEN_EXTRA_FLAGS=""
if [ "$ENDPOINT_SYSTEM" = "true" ]; then
    GEN_EXTRA_FLAGS="-endpoint-system"
fi

ACTIVE_CFG=/tmp/active.json
SB_LOG=/tmp/sb.log
SB_BIN=/usr/local/bin/sing-box-nvpn
GEN_BIN=/usr/local/bin/wg-bench-gen

cyan()   { printf '\033[0;36m%s\033[0m\n' "$*" >&2; }
green()  { printf '\033[0;32m%s\033[0m\n' "$*" >&2; }
yellow() { printf '\033[0;33m%s\033[0m\n' "$*" >&2; }
red()    { printf '\033[0;31m%s\033[0m\n' "$*" >&2; }

CLK_TCK=$(getconf CLK_TCK 2>/dev/null || echo 100)

now_ms() { date +%s%3N; }

wait_log_line() {
    local pat="$1" pid="$2" timeout_s="${3:-60}"
    local deadline=$(( $(now_ms) + timeout_s * 1000 ))
    while true; do
        if grep -F -q "$pat" "$SB_LOG" 2>/dev/null; then return 0; fi
        if ! kill -0 "$pid" 2>/dev/null; then
            red "process $pid died waiting for: $pat"
            tail -15 "$SB_LOG" >&2
            return 2
        fi
        if [ "$(now_ms)" -gt "$deadline" ]; then
            red "timeout (${timeout_s}s) waiting for: $pat"
            tail -20 "$SB_LOG" >&2
            return 1
        fi
        sleep 0.05
    done
}

rss_mb_of() {
    local kb=$(awk '/^VmRSS/{print $2}' "/proc/$1/status" 2>/dev/null)
    if [ -z "$kb" ]; then echo "-"; return; fi
    echo $(( kb / 1024 ))
}

cpu_ticks_of() {
    awk '{print $14+$15}' "/proc/$1/stat" 2>/dev/null || echo 0
}

run_one() {
    local n="$1"
    cyan "──── endpoints=$n ────"

    # v1: N endpoint，无 keepalive，无 mtu（默认 1408）
    # v2: 跟 v1 一样但 mtu=1380，触发每个 endpoint 走 Endpoint.Create 全量重建
    "$GEN_BIN" -endpoints "$n" -seed "epscale-$n" $GEN_EXTRA_FLAGS -out /tmp/v1.json 2>/dev/null
    "$GEN_BIN" -endpoints "$n" -seed "epscale-$n" $GEN_EXTRA_FLAGS -endpoint-mtu 1380 -out /tmp/v2.json 2>/dev/null

    cp /tmp/v1.json "$ACTIVE_CFG"
    : > "$SB_LOG"

    local t_start=$(now_ms)
    "$SB_BIN" run -c "$ACTIVE_CFG" > "$SB_LOG" 2>&1 &
    local pid=$!

    if ! wait_log_line "sing-box started" "$pid" "$SB_STARTUP_TIMEOUT_SEC"; then
        red "n=$n: sing-box 没起来"
        kill "$pid" 2>/dev/null
        wait "$pid" 2>/dev/null
        # 截 OOM 痕迹（若有）
        dmesg 2>/dev/null | grep -i "out of memory" | tail -3 >&2 || true
        echo "$n,FAIL_STARTUP,-,-,-"
        return
    fi
    local startup_ms=$(( $(now_ms) - t_start ))

    sleep "$SETTLE_SEC"

    if ! kill -0 "$pid" 2>/dev/null; then
        red "n=$n: sing-box 起来后又挂了"
        echo "$n,DIED_AFTER_START,-,-,-"
        return
    fi

    local rss_mb=$(rss_mb_of "$pid")

    local c0=$(cpu_ticks_of "$pid")
    sleep "$CPU_SAMPLE_SEC"
    local c1=$(cpu_ticks_of "$pid")
    local cpu_pct=$(awk -v t="$(( c1 - c0 ))" -v hz="$CLK_TCK" -v s="$CPU_SAMPLE_SEC" \
        'BEGIN{printf "%.1f", t/(hz*s)*100}')

    # reload：v1→v2 改所有 endpoint 的 mtu = 走 Endpoint.Create 全部 modify 路径
    # 这是 endpoint-modify 维度的成本（每个 endpoint recreate 一个 gVisor stack）
    local pre_log_size=$(wc -c < "$SB_LOG")
    cp /tmp/v2.json "$ACTIVE_CFG"
    local t_hup=$(now_ms)
    kill -HUP "$pid"
    local reload_ms="TIMEOUT"
    local deadline=$(( $(now_ms) + RELOAD_TIMEOUT_SEC * 1000 ))
    # endpoint modify 没有"peers updated"日志；用"SIGHUP: rules reloaded"或者
    # 简单办法：等 N 行 "endpoint started" 之类标记不靠谱。改成"sleep 一段时间然后看
    # PID 是否变 / log 有没有 fatal error"。
    # 实际上，hot-reload 完成后会 print "SIGHUP: rules reloaded without restart" 或类似。
    while [ "$(now_ms)" -lt "$deadline" ]; do
        if ! kill -0 "$pid" 2>/dev/null; then
            reload_ms="DIED"
            break
        fi
        # 用 log 增量探测 reload 完成
        if grep -q "SIGHUP: rules reloaded" "$SB_LOG" 2>/dev/null && \
           [ "$(wc -c < $SB_LOG)" -gt "$pre_log_size" ]; then
            # 拿到信号了，但不知道是不是刚 done；再 sleep 0.1 等其它 step 结束
            reload_ms=$(( $(now_ms) - t_hup ))
            break
        fi
        sleep 0.05
    done

    kill "$pid" 2>/dev/null
    wait "$pid" 2>/dev/null

    echo "$n,$startup_ms,$rss_mb,$cpu_pct,$reload_ms"
}

yellow "wg-endpoint-scale-bench: endpoints in [$ENDPOINTS_LIST]"
yellow "settle=$SETTLE_SEC cpu_window=$CPU_SAMPLE_SEC startup_timeout=$SB_STARTUP_TIMEOUT_SEC reload_timeout=$RELOAD_TIMEOUT_SEC"
if [ "$ENDPOINT_SYSTEM" = "true" ]; then
    yellow "mode=system (TUN per endpoint，no gVisor build expected)"
else
    yellow "mode=gvisor (system=false，gVisor netstack per endpoint)"
fi
echo
echo "n_endpoints,startup_ms,rss_mb,idle_cpu_pct,reload_ms"

for n in $ENDPOINTS_LIST; do
    run_one "$n"
done

green "==== done ===="
