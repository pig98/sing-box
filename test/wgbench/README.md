# wg-bench：sing-box WireGuard endpoint 规模 benchmark

测 sing-box 在 wireguard-go 上跑 N 个 peer 的 idle/启动/reload/keepalive 开销，
**并跟内核态 WireGuard 同 N 同硬件做对比**，量化用户态实现的额外成本。

单 endpoint 多 peer 场景（典型："server 接 N 客户端"或"client 多 upstream 分流"）。

两个独立 bench：

| | sing-box（wireguard-go 用户态） | kernel WG（内核态） |
|---|---|---|
| 镜像 | `sb-wgbench` | `sb-wgbench-kernel` |
| Dockerfile | `Dockerfile` | `Dockerfile.kernel` |
| 跑法 | `docker run --rm sb-wgbench` | `docker run --rm --privileged sb-wgbench-kernel` |
| CPU 采样 | `/proc/<pid>/stat`（精确） | `/proc/stat` 全局减 baseline（含噪声） |
| 内存 | 进程 RSS | 内核 `/proc/meminfo:Slab` delta |
| reload | sing-box SIGHUP → UpdatePeers | `wg syncconf`（diff fast path） |

同样的 N 列表 / 同一份 deterministic peer 集合（`wg-bench-gen` 产生）。

## 一键跑

```bash
# 在 dep/sing-box/ 内

# sing-box bench
docker build -f test/wgbench/Dockerfile -t sb-wgbench .
docker run --rm --cpus 4 --memory 8g sb-wgbench

# kernel WG bench（要 --privileged，host kernel >= 5.6 自带 WG）
docker build -f test/wgbench/Dockerfile.kernel -t sb-wgbench-kernel .
docker run --rm --privileged --cpus 4 --memory 8g sb-wgbench-kernel

# 落盘对比
docker run --rm --cpus 4 --memory 8g sb-wgbench 2>/dev/null | tee /tmp/singbox.csv
docker run --rm --privileged --cpus 4 --memory 8g sb-wgbench-kernel 2>/dev/null | tee /tmp/kernel.csv
```

## 参数（环境变量，两个 bench 通用）

| 变量 | sing-box 默认 | kernel 默认 | 说明 |
|---|---|---|---|
| `PEERS_LIST` | `"100 500 1000 5000 10000 50000"` | 同左 | 空格分隔的 N 列表 |
| `SETTLE_SEC` | `3` | `3` | 启动/reload 后等几秒再采样 |
| `CPU_SAMPLE_SEC` | `5` | `10` | CPU 采样窗口；kernel 走 host /proc/stat 噪声大、窗口拉长降噪 |
| `RELOAD_TIMEOUT_SEC` | `300` | n/a | sing-box reload 大 N 时慢；kernel `wg syncconf` 都在秒级 |

## sing-box 输出列

```
n,startup_ms,rss_mb,idle_cpu_pct,reload_ms,keepalive_cpu_pct
```

| 列 | 含义 |
|---|---|
| `startup_ms` | sing-box 启动到 "started" 日志（含 N peer IpcSet 解析 + curve25519 派生 + trie 构建） |
| `rss_mb` | 进程稳态 RSS |
| `idle_cpu_pct` | 进程 CPU%（idle，无 keepalive 无流量） |
| `reload_ms` | hot-reload 一次的耗时（SIGHUP → "peers updated without tunnel restart"） |
| `keepalive_cpu_pct` | reload 后开 keepalive=25s 的进程 CPU% |

## kernel WG 输出列

```
n,setup_ms,slab_delta_mb,idle_cpu_pct,idle_delta,reload_ms,keepalive_cpu_pct,keepalive_delta
```

| 列 | 含义 |
|---|---|
| `setup_ms` | `wg setconf wg0bench /tmp/v1.conf` 耗时 |
| `slab_delta_mb` | 配 N peer 前后 `/proc/meminfo:Slab` delta（粗略 kernel WG 内存） |
| `idle_cpu_pct` | host 全局 CPU%（含 docker daemon / bench 脚本噪声） |
| `idle_delta` | `idle_cpu_pct - baseline_cpu_pct` —— **WG 真贡献** |
| `reload_ms` | `wg syncconf wg0bench /tmp/v2.conf` 耗时（diff fast path） |
| `keepalive_cpu_pct` | reload 后开 keepalive 的 host 全局 CPU% |
| `keepalive_delta` | `keepalive_cpu_pct - baseline_cpu_pct` —— WG keepalive 真贡献 |

**为什么 kernel 列要做 delta**：kernel WG 大部分工作（包括 keepalive 发包）跑在
softirq 上下文，**不算到容器 cgroup**，只能采 host 全局 /proc/stat。host 全局
含 docker daemon、bench 脚本自身等噪声，跑前先采一次 baseline，所有 sample 减
baseline 才能近似得到 WG 净贡献。

## 测的是什么 / 不测什么

✅ 测的：
- 配置驻留的内存开销
- 启动 / setup 时配 N peer 的 CPU 成本
- hot-reload 一次的端到端时间
- keepalive 流量（连不通的服务器、纯发包）的 CPU 成本

❌ 不测的：
- **真握手**：peer 全指 `127.0.0.1:9`（UDP discard），没人回应
- **数据吞吐**：没有真流量
- **多 endpoint**：单 endpoint 多 peer，5w endpoint × 1 个 gVisor stack 直接 OOM
- **真服务端接收**：sing-box 没有 WG inbound；模拟 server 角度看 wireguard-go 成本用单 endpoint 多 peer 的 client-side 数据近似（内部数据结构成本一致）

## 4c/8g 实测对比（参考）

`--cpus 4 --memory 8g`（M1 Mac Docker Desktop / LinuxKit kernel 5.15.0，2026-06）

### sing-box（wireguard-go 用户态）

```
n,startup_ms,rss_mb,idle_cpu_pct,reload_ms,keepalive_cpu_pct
100,52,34,0.0,58,0.0
500,126,51,0.0,236,1.2
1000,226,68,0.0,444,3.8
5000,1108,209,0.0,2260,28.2
10000,2380,393,0.0,4445,83.4
50000,12261,1693,0.0,24585,383.6
```

### kernel WG

```
n,setup_ms,slab_delta_mb,idle_cpu_pct,idle_delta,reload_ms,keepalive_cpu_pct,keepalive_delta
100,49,0,20.3,0.0,5,20.2,0.0
500,78,1,27.7,0.0,11,22.0,0.0
1000,102,1,18.6,0.0,19,24.7,0.0
5000,310,8,20.7,0.0,81,28.1,0.0
10000,524,16,23.5,0.0,168,59.6,5.6
50000,2351,81,17.6,0.0,937,206.8,152.8
```

### 对比（同 4c/8g）

| n | metric | sing-box | kernel WG | 倍数差距 |
|---|---|---|---|---|
| 1k | 内存 | 68 MB | 1 MB | **~70x** |
| 1k | reload | 444 ms | 19 ms | ~23x |
| 1k | keepalive CPU | 3.8% | ~0%（噪声内） | — |
| 1w | 内存 | 393 MB | 16 MB | **~25x** |
| 1w | reload | 4.4 s | 168 ms | ~26x |
| 1w | keepalive CPU | 83.4% | 5.6% | **~15x** |
| 5w | 内存 | 1693 MB | 81 MB | **~21x** |
| 5w | 启动 / setup | 12.3 s | 2.4 s | ~5x |
| 5w | reload | 24.6 s | 0.94 s | **~26x** |
| 5w | keepalive CPU | 383.6% | 152.8% | ~2.5x |

**读法**：
- **内存差距 20-70x**：kernel WG 每 peer 大约 1.6 KB；wireguard-go 30-35 KB（gVisor netstack
  + Go runtime + per-peer goroutine state 开销）
- **reload 差距 ~25x**：kernel `wg syncconf` 是 in-kernel diff；sing-box `UpdatePeers`
  要 JSON parse + IpcSet 文本协议 + 重建 prefix trie
- **keepalive CPU 差距**：小 N 时 kernel 几乎免费；5w peer 也只占 1.5 核；
  sing-box 同 5w 几乎打爆 4 核。差距随 N 缩小，因为 kernel WG 走优化的 SIMD
  ChaCha20-Poly1305，而 wireguard-go 是纯 Go 实现，但绝对量在 50K@25s ≈ 2000pps
  时仍不算大（kernel 1.5 核 vs sing-box 4 核）
- **4c/8g 容量上限**：
  - sing-box wireguard-go：~1w peer 开 keepalive 已占 1 核；2w 起 CPU 见底
  - kernel WG：5w peer 开 keepalive 占 1.5 核，10w peer 应该仍可承受

## 自己重跑指南

1. 改了 sing-box 代码想重测：`docker build -f test/wgbench/Dockerfile -t sb-wgbench . && docker run --rm sb-wgbench`
2. 想跑别的 N 范围：`-e PEERS_LIST="500 2000 8000"`
3. 想模拟具体硬件：`--cpus N --memory Mg`
4. 想 CSV 落盘对比：`2>/dev/null | tee results-$(date +%Y%m%d)-singbox.csv`
5. 想加新列：改 `run-bench.sh` 或 `run-bench-kernel.sh` 的 `run_one`

## 文件清单

| 文件 | 内容 |
|---|---|
| `Dockerfile` | sing-box bench 镜像（multi-stage：sing-box-nvpn + wg-bench-gen） |
| `Dockerfile.kernel` | kernel WG bench 镜像（wireguard-tools + iproute2 + wg-bench-gen） |
| `cmd/wg-bench-gen/main.go` | 参数化生成 sing-box JSON 或 wg-quick conf（同一份 deterministic keypair） |
| `run-bench.sh` | sing-box bench 编排 |
| `run-bench-kernel.sh` | kernel WG bench 编排 |
| `README.md` | 本文件 |
