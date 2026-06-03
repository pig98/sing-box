#!/bin/bash
# wg-kernel-bench: 内核态 WireGuard 相同 N 规模 benchmark，给 sing-box wireguard-go
# 做对比基线。
#
# 跟 sing-box bench 同样的 metrics、同样的 N 列表、同一份 deterministic peer keypair
# 集合（seed 一致），结果列名对齐方便横向比。
#
# 跟 sing-box bench 不同：
#   - kernel WG 没有 "user-space process RSS"，内存在内核 slab 里。我们采
#     /proc/meminfo:Slab 的 delta 作为粗略 kernel mem 估算。
#   - CPU 走 softirq/sys，不在某个 pid 名下。采系统整体 /proc/stat 的 used%。
#     基线 idle vs keepalive 两次差值 = WG keepalive 的净开销。
#   - reload = wg syncconf（fast diff path）。
#
# 必须 --privileged 跑（要 NET_ADMIN + 内核 WG 模块）。

set -u

PEERS_LIST=${PEERS_LIST:-"100 500 1000 5000 10000 50000"}
SETTLE_SEC=${SETTLE_SEC:-3}
CPU_SAMPLE_SEC=${CPU_SAMPLE_SEC:-10}  # kernel WG 走 softirq、不算 cgroup；用 /proc/stat 全局采，窗口拉长降噪

IFACE=wg0bench
GEN_BIN=/usr/local/bin/wg-bench-gen

cyan()   { printf '\033[0;36m%s\033[0m\n' "$*" >&2; }
green()  { printf '\033[0;32m%s\033[0m\n' "$*" >&2; }
yellow() { printf '\033[0;33m%s\033[0m\n' "$*" >&2; }
red()    { printf '\033[0;31m%s\033[0m\n' "$*" >&2; }

now_ms() { date +%s%3N; }

# slab_kb：读 /proc/meminfo Slab 行的 KB 数
slab_kb() {
    awk '/^Slab:/{print $2}' /proc/meminfo
}

# cpu_pct_sample SECS：用 /proc/stat 全局采样 used CPU%（单核刻度，多核可超 100）。
# kernel WG keepalive 跑在 softirq 上下文，不算到容器 cgroup —— 所以这里读 host
# 全局而不是 cgroup。代价是包含 host 的 docker daemon 等噪声。
# 解决：跑前先采一次 baseline，所有数据列再额外打 _delta = sample - baseline 让用户看
# WG 真贡献的部分。
cpu_pct_sample() {
    local secs="$1"
    # cpu user nice system idle iowait irq softirq steal guest guest_nice
    read _ u1 n1 s1 i1 io1 ir1 sq1 st1 _ _ < /proc/stat
    sleep "$secs"
    read _ u2 n2 s2 i2 io2 ir2 sq2 st2 _ _ < /proc/stat
    local total=$(( (u2+n2+s2+i2+io2+ir2+sq2+st2) - (u1+n1+s1+i1+io1+ir1+sq1+st1) ))
    local idle=$(( (i2+io2) - (i1+io1) ))
    local used=$(( total - idle ))
    local clk=$(getconf CLK_TCK)
    awk -v u="$used" -v c="$clk" -v s="$secs" 'BEGIN{printf "%.1f", u/(c*s)*100}'
}

# 自检：能不能创建 WG 接口
if ! ip link add wg-probe type wireguard 2>/dev/null; then
    red "kernel WireGuard 不可用 —— 需要 --privileged + 内核启用 WG"
    red "（Docker Desktop 5.15+ 内核默认带；Linux 主机 kernel >= 5.6 也带）"
    exit 1
fi
ip link del wg-probe 2>/dev/null

run_one() {
    local n="$1"
    cyan "──── n=$n ────"

    # 生成两份 config（v1 无 keepalive、v2 全开 keepalive=25）
    "$GEN_BIN" -format wgquick -n "$n" -seed "kernel-$n" -out /tmp/v1.conf 2>/dev/null
    "$GEN_BIN" -format wgquick -n "$n" -seed "kernel-$n" -keepalive 25 -out /tmp/v2.conf 2>/dev/null

    # 起 wg 接口
    ip link add "$IFACE" type wireguard 2>&1
    ip address add 10.255.255.254/8 dev "$IFACE"
    ip link set "$IFACE" up

    local slab_pre=$(slab_kb)

    # ── setup：wg setconf 配 N peer 一把上 ──
    local t0=$(now_ms)
    if ! wg setconf "$IFACE" /tmp/v1.conf 2>/tmp/wg.err; then
        red "wg setconf 失败: $(cat /tmp/wg.err)"
        ip link del "$IFACE" 2>/dev/null
        echo "$n,FAIL_SETUP,-,-,-,-,-"
        return
    fi
    local setup_ms=$(( $(now_ms) - t0 ))

    sleep "$SETTLE_SEC"

    local slab_post=$(slab_kb)
    local slab_delta_mb=$(( (slab_post - slab_pre) / 1024 ))

    # ── idle CPU 采样（无 keepalive，纯 peer 状态驻留） ──
    local idle_cpu=$(cpu_pct_sample "$CPU_SAMPLE_SEC")

    # ── reload：wg syncconf 是 diff 模式，只 patch 变化的 peer ──
    local t0=$(now_ms)
    if ! wg syncconf "$IFACE" /tmp/v2.conf 2>/tmp/wg.err; then
        red "wg syncconf 失败: $(cat /tmp/wg.err)"
        ip link del "$IFACE" 2>/dev/null
        echo "$n,$setup_ms,$slab_delta_mb,$idle_cpu,FAIL_RELOAD,-"
        return
    fi
    local reload_ms=$(( $(now_ms) - t0 ))

    # 等 keepalive 周期实际运行起来
    sleep "$SETTLE_SEC"

    # ── keepalive CPU 采样（v2 配置后，N peer 都按 25s 发 keepalive） ──
    local keepalive_cpu=$(cpu_pct_sample "$CPU_SAMPLE_SEC")

    # ── 拆 ──
    ip link del "$IFACE" 2>/dev/null

    # 算两个 delta（减掉 baseline 噪声，clip 到 0 避免负数）
    local idle_delta=$(awk -v a="$idle_cpu" -v b="$BASELINE_CPU" 'BEGIN{d=a-b; if(d<0)d=0; printf "%.1f", d}')
    local ka_delta=$(awk -v a="$keepalive_cpu" -v b="$BASELINE_CPU" 'BEGIN{d=a-b; if(d<0)d=0; printf "%.1f", d}')

    echo "$n,$setup_ms,$slab_delta_mb,$idle_cpu,$idle_delta,$reload_ms,$keepalive_cpu,$ka_delta"
}

yellow "wg-kernel-bench: n in [$PEERS_LIST]"
yellow "settle=$SETTLE_SEC cpu_window=$CPU_SAMPLE_SEC kernel=$(uname -r)"

# 跑前先采 host 全局 baseline CPU%（什么 WG 都没开），用来减掉 docker daemon 等噪声
yellow "采 baseline CPU（无 WG，${CPU_SAMPLE_SEC}s）..."
BASELINE_CPU=$(cpu_pct_sample "$CPU_SAMPLE_SEC")
yellow "baseline_cpu_pct=$BASELINE_CPU （后面所有 cpu_pct 都减掉这个 → WG 净贡献）"
echo
echo "n,setup_ms,slab_delta_mb,idle_cpu_pct,idle_delta,reload_ms,keepalive_cpu_pct,keepalive_delta"

for n in $PEERS_LIST; do
    run_one "$n"
done

green "==== done ===="
