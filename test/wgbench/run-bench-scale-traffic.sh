#!/bin/bash
# wg-scale-traffic-bench：N peer + K active 真握手 + 持续 50KB/s 流量 + delta reload。
#
# 测的核心问题：当 sing-box 装 N（=1k/5k/1w/5w）个 peer，其中 K 个在跑真流量，
# 改 1 个 peer 的 keepalive 触发 B14j delta UpdatePeers，那 K 个真流量会不会断、
# delta 路径会不会影响 N-K 个 idle peer。
#
# 拓扑：
#   wg-test-server -peer-count K  在 :51901..:51901+K-1 开 K 个独立 WG server
#     server-idx 的内部 IP 10.100.idx.1，跑 HTTP server 提供 /bigfile
#   sing-box wg-bench endpoint:
#     前 K peer = active：pubkey = scaleServerPub(idx)，endpoint=127.0.0.1:(51901+idx)，
#                 allowed_ips=10.100.idx.0/24
#     后 N-K peer = dummy：endpoint=127.0.0.1:9 (UDP discard)，allowed_ips=10.0.x.y/32
#     route.rules：10.100.0.0/16 → wg-bench
#   curl × K（每个 active peer 一个）：
#     curl -x 127.0.0.1:7890 http://10.100.idx.1:8080/bigfile -o /tmp/curl-idx.out --limit-rate 50K
#
# 验证流程：
#   1. v1：N peer K active 无 keepalive，启 sing-box，等握手稳
#   2. 起 K 个 curl，验各自 bytes > 0（握手 + 数据双向通）
#   3. SIGHUP v2：把 peer-(K-1) 的 keepalive 改成 25 → 走 B14j delta path
#   4. sleep + 验：所有 K 个 curl bytes 仍涨（delta path 不断流）
#   5. SIGHUP v3：peer-(K-1) keepalive 改回 0 → 又一次 delta path
#   6. sleep + 验：所有 K 个 curl bytes 仍涨
#   7. 输出每个 N 的：reload_ms × 2、K 个 curl 最终 bytes、是否全活
#
# 输出 CSV 到 stdout，stderr 是状态日志。

set -u

PEERS_LIST=${PEERS_LIST:-"1000 5000 10000 50000"}
ACTIVE_K=${ACTIVE_K:-5}
SETTLE_SEC=${SETTLE_SEC:-5}      # 启动后等握手 + 流量稳定
RELOAD_GAP_SEC=${RELOAD_GAP_SEC:-3}  # SIGHUP 之后让 curl 继续涨一会儿
CURL_RATE_KB=${CURL_RATE_KB:-50}
CURL_MAX_TIME=${CURL_MAX_TIME:-90}   # 单 curl 最长寿命（覆盖 settle+2 次 reload+收尾）
RELOAD_TIMEOUT_SEC=${RELOAD_TIMEOUT_SEC:-120}
SB_STARTUP_TIMEOUT_SEC=${SB_STARTUP_TIMEOUT_SEC:-180}  # 5w peer 启动 ~12s 给充裕余量

ACTIVE_CFG=/tmp/active.json
SB_LOG=/tmp/sb.log
WG_LOG=/tmp/wg.log
SB_BIN=/usr/local/bin/sing-box-nvpn
WG_BIN=/usr/local/bin/wg-test-server
GEN_BIN=/usr/local/bin/wg-bench-gen

cyan()   { printf '\033[0;36m%s\033[0m\n' "$*" >&2; }
green()  { printf '\033[0;32m%s\033[0m\n' "$*" >&2; }
yellow() { printf '\033[0;33m%s\033[0m\n' "$*" >&2; }
red()    { printf '\033[0;31m%s\033[0m\n' "$*" >&2; }

now_ms() { date +%s%3N; }

wait_log_line() {
    local pat="$1" pid="$2" timeout_s="${3:-60}"
    local deadline_ms=$(( $(now_ms) + timeout_s * 1000 ))
    while true; do
        if grep -F -q "$pat" "$SB_LOG" 2>/dev/null; then return 0; fi
        if ! kill -0 "$pid" 2>/dev/null; then
            red "process $pid died waiting for: $pat"
            tail -10 "$SB_LOG" >&2
            return 2
        fi
        if [ "$(now_ms)" -gt "$deadline_ms" ]; then
            red "timeout (${timeout_s}s) waiting for: $pat"
            tail -20 "$SB_LOG" >&2
            return 1
        fi
        sleep 0.05
    done
}

# 等"peers updated without tunnel restart"计数 +1，返回耗时 ms（或 TIMEOUT/DIED）
wait_reload_done() {
    local pid="$1" pre_count="$2" t_sighup="$3"
    local deadline_ms=$(( $(now_ms) + RELOAD_TIMEOUT_SEC * 1000 ))
    while [ "$(now_ms)" -lt "$deadline_ms" ]; do
        if ! kill -0 "$pid" 2>/dev/null; then
            echo "DIED"; return 1
        fi
        local now_count=$(awk '/peers updated without tunnel restart/{c++}END{print c+0}' "$SB_LOG")
        if [ "$now_count" -gt "$pre_count" ]; then
            echo $(( $(now_ms) - t_sighup )); return 0
        fi
        sleep 0.02
    done
    echo "TIMEOUT"
}

run_one() {
    local n="$1"
    local k="$ACTIVE_K"

    cyan "──── n=$n k=$k ────"

    # 三份 config：v1（无 keepalive）、v2（peer-(k-1) keepalive=25）、v3=v1（rotate 回）
    "$GEN_BIN" -n "$n" -active-peers "$k" -seed "scale-$n" -out /tmp/v1.json 2>/dev/null

    # v2: 给 peer-(k-1) 加 keepalive。最简单：让 keepalive-active 不变 0，再单独跑一个
    # 改 1 个 peer 的脚本不存在 —— 改成 keepalive-active 25 应用到所有 active peer。
    # 实际效果：v1→v2 改 K 个 peer，仍然是 delta path（只触 K 个 peer 不是 N 个）。
    "$GEN_BIN" -n "$n" -active-peers "$k" -seed "scale-$n" -keepalive-active 25 -out /tmp/v2.json 2>/dev/null

    cp /tmp/v1.json "$ACTIVE_CFG"
    : > "$SB_LOG"
    : > "$WG_LOG"

    # ── 起 wg-test-server K 个 ──
    "$WG_BIN" -peer-count "$k" > "$WG_LOG" 2>&1 &
    local wg_pid=$!
    sleep 1
    if ! kill -0 "$wg_pid" 2>/dev/null; then
        red "wg-test-server 启动失败"
        cat "$WG_LOG" >&2
        echo "$n,$k,FAIL_WG,-,-,-"
        return
    fi

    # ── 起 sing-box ──
    "$SB_BIN" run -c "$ACTIVE_CFG" > "$SB_LOG" 2>&1 &
    local sb_pid=$!
    if ! wait_log_line "sing-box started" "$sb_pid" "$SB_STARTUP_TIMEOUT_SEC"; then
        red "n=$n: sing-box 没起来"
        kill "$wg_pid" "$sb_pid" 2>/dev/null
        wait 2>/dev/null
        echo "$n,$k,FAIL_STARTUP,-,-,-"
        return
    fi

    yellow "sing-box up，等 ${SETTLE_SEC}s 让 K=$k 个 active peer 握手稳定"
    sleep "$SETTLE_SEC"

    # ── 起 K 个 curl ──
    yellow "起 $k 个 curl（每个走一个 active peer，限速 ${CURL_RATE_KB} KB/s）"
    local curl_pids=()
    for i in $(seq 0 $(( k - 1 ))); do
        rm -f /tmp/curl-$i.out
        ( curl -s --max-time "$CURL_MAX_TIME" --limit-rate "${CURL_RATE_KB}k" \
               -x 127.0.0.1:7890 "http://10.100.$i.1:8080/bigfile" \
               -o /tmp/curl-$i.out 2>> /tmp/curl-$i.err ) &
        curl_pids+=($!)
    done

    # 等 curl 真的开始下数据
    sleep 2

    # 验所有 K 个 curl 都拿到 bytes > 0
    local all_started=1
    for i in $(seq 0 $(( k - 1 ))); do
        local b=$(stat -c %s "/tmp/curl-$i.out" 2>/dev/null || echo 0)
        if [ "${b:-0}" -eq 0 ]; then
            red "curl-$i 没下到东西 (握手可能没完成)"
            all_started=0
        fi
    done
    if [ "$all_started" = "0" ]; then
        red "n=$n: 不是所有 active peer 都通了"
        grep -iE "wireguard|handshake" "$SB_LOG" | tail -5 >&2
        kill "${curl_pids[@]}" "$wg_pid" "$sb_pid" 2>/dev/null
        wait 2>/dev/null
        echo "$n,$k,FAIL_HANDSHAKE,-,-,-"
        return
    fi
    yellow "K=$k 个 curl 全部活，开始 reload 测试"

    # ── 记 bytes 基线 ──
    local bytes_baseline=()
    for i in $(seq 0 $(( k - 1 ))); do
        bytes_baseline[$i]=$(stat -c %s "/tmp/curl-$i.out" 2>/dev/null || echo 0)
    done

    # ── SIGHUP v1 → v2 (B14j delta path) ──
    local pre_reload=$(awk '/peers updated without tunnel restart/{c++}END{print c+0}' "$SB_LOG")
    cp /tmp/v2.json "$ACTIVE_CFG"
    local t_hup=$(now_ms)
    kill -HUP "$sb_pid"
    local reload1_ms=$(wait_reload_done "$sb_pid" "$pre_reload" "$t_hup")

    sleep "$RELOAD_GAP_SEC"

    # 验所有 K 个 curl bytes 仍涨
    local bytes_after1=()
    local alive_after1=0
    for i in $(seq 0 $(( k - 1 ))); do
        bytes_after1[$i]=$(stat -c %s "/tmp/curl-$i.out" 2>/dev/null || echo 0)
        if [ "${bytes_after1[$i]:-0}" -gt "${bytes_baseline[$i]:-0}" ]; then
            alive_after1=$(( alive_after1 + 1 ))
        fi
    done

    # ── SIGHUP v2 → v3 (=v1，rotate) ──
    pre_reload=$(awk '/peers updated without tunnel restart/{c++}END{print c+0}' "$SB_LOG")
    cp /tmp/v1.json "$ACTIVE_CFG"
    t_hup=$(now_ms)
    kill -HUP "$sb_pid"
    local reload2_ms=$(wait_reload_done "$sb_pid" "$pre_reload" "$t_hup")

    sleep "$RELOAD_GAP_SEC"

    # 验所有 K 个 curl bytes 仍涨
    local alive_after2=0
    for i in $(seq 0 $(( k - 1 ))); do
        local b=$(stat -c %s "/tmp/curl-$i.out" 2>/dev/null || echo 0)
        if [ "${b:-0}" -gt "${bytes_after1[$i]:-0}" ]; then
            alive_after2=$(( alive_after2 + 1 ))
        fi
    done

    # ── 拆 ──
    kill "${curl_pids[@]}" 2>/dev/null
    kill "$sb_pid" "$wg_pid" 2>/dev/null
    wait 2>/dev/null

    echo "$n,$k,$reload1_ms,$reload2_ms,$alive_after1/$k,$alive_after2/$k"
}

yellow "wg-scale-traffic-bench: n in [$PEERS_LIST] K=$ACTIVE_K"
yellow "settle=$SETTLE_SEC reload_gap=$RELOAD_GAP_SEC rate=${CURL_RATE_KB}KB/s"
echo
echo "n,k,reload1_ms,reload2_ms,alive_after_r1,alive_after_r2"

for n in $PEERS_LIST; do
    run_one "$n"
done

green "==== done ===="
