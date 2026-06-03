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

### sing-box（wireguard-go 用户态，**B14j delta-only path 之后**）

```
n,startup_ms,rss_mb,idle_cpu_pct,reload_ms,keepalive_cpu_pct
100,54,33,0.0,6,0.0
500,127,48,0.0,32,0.0
1000,226,66,0.0,59,0.0
5000,1084,214,0.0,160,0.0
10000,2225,394,0.0,340,0.0
50000,12252,1700,0.0,1523,0.0
```

> **B14j 前 reload 列**（`replace_peers=true` 全量重建）：n=5w 24.6s → n=1k 444ms。delta-only 后 5w → 1.5s（**16x**）。
> 
> **`keepalive_cpu_pct` 列在 B14j 后变成 0** —— 不是 keepalive 真消失了，是之前测到的 384% 实际是 handshake retry storm（不通的 server 反复重试）。delta path 不重建 peer → 无 storm。要测真 keepalive CPU 需要 server 端真握手成功，本 bench 不覆盖。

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

### 对比（同 4c/8g，sing-box 走 B14j delta-only）

| n | metric | sing-box | kernel WG | 倍数差距 |
|---|---|---|---|---|
| 1k | 内存 | 66 MB | 1 MB | **~66x** |
| 1k | reload | 59 ms | 19 ms | ~3x |
| 1w | 内存 | 394 MB | 16 MB | **~25x** |
| 1w | reload | 340 ms | 168 ms | ~2x |
| 5w | 内存 | 1700 MB | 81 MB | **~21x** |
| 5w | 启动 / setup | 12.3 s | 2.4 s | ~5x |
| 5w | reload | **1.5 s** | 0.94 s | **~1.6x** |

> **B14j 之前** sing-box 5w reload 是 24.6 s（~26x slower than kernel）。delta-only path 把它压到 1.5 s —— 跟 kernel 已经是同一个量级。reload 不再是 wireguard-go 的明显瓶颈。

**读法**（B14j 之后）：
- **内存差距 20-70x 仍存在**：kernel WG 每 peer ~1.6 KB；wireguard-go 30-35 KB（gVisor netstack + Go runtime + per-peer goroutine state 都摊在里头）。这是 wireguard-go 架构成本，本次优化没动
- **reload 差距 ~1.6-3x**：B14j 让两边同一量级。剩下的差距来自 wireguard-go 的 IPC 字符串协议（kernel 用 netlink）
- **keepalive CPU 真值**本 bench 测不到（前提是真服务器握手成功才有真 keepalive；我们的 peer 全指 UDP discard）。原本测到的 384% CPU 是 handshake retry storm，delta path 不再触发
- **4c/8g 容量上限**：
  - sing-box wireguard-go：内存约束 5w peer（1.7 GB）；reload 不再是瓶颈
  - kernel WG：>5w peer 都有余地，内存基本不构成限制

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
| `Dockerfile.scale-traffic` | N peer + K active 真握手 + 持续流量 + delta reload 测试镜像 |
| `Dockerfile.endpoint-scale` | **N endpoint × 1 peer 规模测试镜像**（验证 multi-endpoint 内存成本） |
| `cmd/wg-bench-gen/main.go` | 参数化生成 sing-box JSON 或 wg-quick conf；`-active-peers K`（多 peer active）；`-endpoints N`（每 endpoint 1 peer，独立 gVisor stack） |
| `run-bench.sh` | sing-box bench 编排（单 endpoint N peer，idle） |
| `run-bench-kernel.sh` | kernel WG bench 编排 |
| `run-bench-scale-traffic.sh` | scale-traffic bench 编排（N peer + K 真流量 + delta reload） |
| `run-bench-endpoint-scale.sh` | **endpoint-scale bench 编排**（N endpoint × 1 peer，测内存上限） |
| `README.md` | 本文件 |

---

## endpoint-scale bench：N endpoint × 1 peer（multi-tag 分流场景）

回答 "5w 个 endpoint 每个 1 peer 行不行" 的问题。**结论：不行**，单 endpoint 多 peer 才是规模化的正确架构。

### 拓扑

```
sing-box config:
  endpoints:
    - wg-000000: 独立 private_key + 1 dummy peer (endpoint=127.0.0.1:9)
    - wg-000001: 独立 private_key + 1 dummy peer
    - ... × N
```

每个 endpoint 一个完整的 gVisor netstack + wireguard-go device + 一堆 goroutine。没有真流量，纯测**配置驻留**的固定成本。

### 跑

```bash
docker build -f test/wgbench/Dockerfile.endpoint-scale -t sb-wgbench-epscale .
docker run --rm --cpus 4 --memory 8g sb-wgbench-epscale
# 自定义 N 列表（避开 OOM）
docker run --rm --cpus 4 --memory 8g -e ENDPOINTS_LIST="100 500 1000" sb-wgbench-epscale
```

参数：`ENDPOINTS_LIST` / `SETTLE_SEC` / `CPU_SAMPLE_SEC` / `RELOAD_TIMEOUT_SEC` / `SB_STARTUP_TIMEOUT_SEC`。

### 4c/8g 实测（2026-06-03）

```
n_endpoints,startup_ms,rss_mb,idle_cpu_pct,reload_ms
100,1638,683,0.0,591
500,6989,3329,0.0,2934
1000,13272,6737,1.4,118796
2000,28926,13133,166.0,DIED        # OOM killed during reload (即使 --memory 16g)
```

reload 测的是 v1→v2 改 mtu（每个 endpoint 走 `Endpoint.Create` 全量重建），所以 reload 是 N × per-endpoint-recreate 成本，跟 B14j peer-level delta 无关。

#### system=true（no gVisor build）对比

试过去掉 gVisor stack、改用 OS TUN device（`Dockerfile.endpoint-scale-system`：sing-box 不带 `with_gvisor` 编译 + config `system=true`）。**memory 省一点，其它全砍下来**：

```
mode         | n=100         | n=500         | n=1000
-------------|---------------|---------------|------------------
gVisor RSS   | 683 MB        | 3329 MB       | 6737 MB
system RSS   | 442 MB (-35%) | 2588 MB (-22%)| OOM @ 7.8 GB
gVisor idle  | 0%            | 0%            | 1.4%
system idle  | 1.2%          | 38%           | (OOM)
gVisor reload| 591 ms        | 2.9 s         | 119 s
system reload| TIMEOUT       | DIED          | (OOM)
```

system=true 慢/挂的根因：
- 每个 endpoint 一个真 Linux TUN device，创建走 netlink 慢路径；100 ep 起就开始 "take too much time to finish" 警告
- mtu 改一次每 endpoint 都要 close + recreate TUN device，500 直接 DIED
- Linux kernel 持有 500+ TUN device + sing-tun 包装层调度算到 38% idle CPU
- 1k 起 OOM 反而比 gVisor 还早（sing-tun 包装 + kernel netdev state 加起来更重）

**memory 省的 30-40% 完全被 reload + idle CPU + 启动慢吞回去**。multi-endpoint 在两种 device 模式下都不行。

#### 知识点：为什么 gVisor 模式能多 endpoint 共用 inner IP

bench 里 gVisor 模式所有 endpoint 都配 `address: "10.255.255.254/8"`、没冲突；system 模式必须给每 endpoint 不同 /32。原因：

- **gVisor 模式**：每个 endpoint 一个**私有 gVisor netstack**，互相看不见。三个 endpoint 各自配 `10.255.255.254` 跟"三台 VM 各自 192.168.1.1"同理 —— 没冲突。**不是 sing-box 在共用 IP，是每个 endpoint 私有持有一份地址值碰巧相同的 IP**。这是 userspace netstack 架构通用属性（lwIP / 自己写的都行），不是 gVisor 独有。
- **system 模式**：所有 TUN device 都在 OS 同一个 network namespace 里，内核要求每 namespace 一个 IP 唯一 → 多 TUN 同 IP 直接 `EEXIST`。要绕过得用 `ip netns add` 独立 namespace 或 VRF，**不是 sing-box config 层能解的**。

跟 scale 结论无关 —— gVisor 的 bottleneck 是每 endpoint 6.6 MB 内存，system 的 bottleneck 是 TUN 创建 + 调度。两种都不解决问题。

### 关键观察

1. **每 endpoint ~6.6 MB**（线性扩张，4 个数据点都一致）。这是 gVisor netstack + WG device + 多个 goroutine（每 endpoint 至少 4-5 个 worker）+ Go GC overhead 摊出来的固定成本。

2. **对比单 endpoint 多 peer 内存效率**：

   | 模式 | 5w "槽位" 内存成本 |
   |---|---|
   | 1 endpoint × 5w peer | 1.7 GB（每 peer ~34 KB） |
   | 5w endpoint × 1 peer | **~325 GB**（每 endpoint ~6.6 MB） |

   差距 **~200x**。multi-endpoint 是规模化的反模式。

3. **reload 时长在 multi-endpoint 模式下灾难性**：1000 endpoint × mtu 改一次 = **2 分钟**主线程阻塞。每个 endpoint 都得 close 老 gVisor + 起新 gVisor。B14j delta path 只在单 endpoint 多 peer 模式下有效，跨 endpoint 没有等价的 fast path（每个都是独立 Endpoint.Create）。

4. **4c/8g 实际容量上限**：~**1000 endpoint**（6.7 GB RSS 已经擦内存边、reload 接近 2 分钟）。2000 endpoint 在 reload 时 OOM（即使 docker memory 给到 16g 也 killed，可能是 reload 期间临时 double allocate）。

### 决策影响

对应到之前讨论的 "客户端多 tag 分流" 场景（[§方案 B](../../../docs/sing-box-hot-reload.md#157-对比小结--部署选型决策)）：

| tag 数 | 推荐方案 |
|---|---|
| **< 50 tag** | 直接 multi-endpoint（每 tag 一个 endpoint）—— 内存 < 350 MB，可接受 |
| **50-500 tag** | multi-endpoint 仍可，但内存 > 3 GB、reload 时长 > 3 s。要权衡 |
| **500+ tag** | **必须换 single-endpoint-many-peers + 服务端 source-IP 分流** |
| **5000+ tag** | 同上，且服务端最好上 kernel WG（peer 数过万时） |

写得明确点：**multi-endpoint 分流是有上限的设计，500+ tag 必须重构成 single-endpoint 模式**。原方案 B（"每 tag 一个 endpoint"）只适合 tag 数有限的客户端场景。

---

## scale-traffic bench：N peer + K 真流量 + delta reload

测的核心问题：sing-box 装 N（=1k/5k/1w/5w）个 peer，其中 K=5 个真握手 + 持续真流量，
SIGHUP 改 K peer 的 keepalive 触发 B14j delta UpdatePeers —— **那 K 个真流量会不会断？
delta path 会不会影响其它 N-K 个 idle peer？**

### 拓扑

```
wg-test-server -peer-count K：K 个独立 WG server，每个一个 gVisor netstack + http
  server-idx: UDP :51901+idx, inner IP 10.100.idx.1/24
  http server 在 10.100.idx.1:8080 提供 /bigfile (10MB)
  allowed peer pubkey 都派生自 sha256("wg-scale-client-0")

sing-box wg-bench endpoint：
  K active peer: pubkey=scaleServerPub(idx), endpoint=127.0.0.1:51901+idx,
                 allowed_ips=10.100.idx.0/24, keepalive=0
  N-K dummy peer: pubkey=fake, endpoint=127.0.0.1:9, allowed_ips=10.0.x.y/32
  route.rules: 10.100.0.0/16 → wg-bench

curl × K（每个走一个 active peer）：
  curl -x 127.0.0.1:7890 http://10.100.idx.1:8080/bigfile --limit-rate 50K
```

dummy peer 没有 keepalive、对应的 allowed_ips 也不会被 route 命中 → 完全 idle、不发包。

### 跑

```bash
cd dep/sing-box
docker build -f test/wgbench/Dockerfile.scale-traffic -t sb-wgbench-scale .
docker run --rm --cpus 4 --memory 8g sb-wgbench-scale
docker run --rm -e PEERS_LIST="1000 50000" sb-wgbench-scale
docker run --rm -e ACTIVE_K=10 sb-wgbench-scale  # 默认 5
```

参数（环境变量）：

| 变量 | 默认 | 说明 |
|---|---|---|
| `PEERS_LIST` | `"1000 5000 10000 50000"` | N 列表 |
| `ACTIVE_K` | `5` | 真握手 + 真流量的 peer 数 |
| `SETTLE_SEC` | `5` | 启动后等握手稳定 |
| `RELOAD_GAP_SEC` | `3` | SIGHUP 后让 curl 继续涨一会儿再采 bytes |
| `CURL_RATE_KB` | `50` | 每条 curl 限速 |
| `SB_STARTUP_TIMEOUT_SEC` | `180` | 5w peer 启动 ~12s，给充裕余量 |

### 输出列

```
n,k,reload1_ms,reload2_ms,alive_after_r1,alive_after_r2
```

- `reload1_ms` / `reload2_ms`：两次 SIGHUP → "peers updated without tunnel restart" 的耗时（B14j delta path）
- `alive_after_r1` / `alive_after_r2`：reload 后 K 条 curl 中有多少条 bytes 仍涨（`X/K` 形式，X=K 表示全活）

### 4c/8g 实测（2026-06-03，M1 Mac Docker Desktop / LinuxKit kernel 5.15.0）

```
n,k,reload1_ms,reload2_ms,alive_after_r1,alive_after_r2
1000,5,31,32,5/5,5/5
5000,5,129,132,5/5,5/5
10000,5,232,233,5/5,5/5
50000,5,1290,1232,5/5,5/5
```

**结论**：
- **5w peer × 5 个真流量 × delta reload 期间全部存活**。B14j delta path 不影响活跃 session。
- reload 时间跟纯 idle bench 一致（5w 1.3 s）—— K=5 个 peer 在 IPC 里只是 5 行 update_only=true 块，开销跟 dummy IpcSet 量级一样
- N-K 个 idle peer 没受任何影响（这次没直接验，但 delta IPC 里根本不提它们，wireguard-go 不会触它们的状态）

---

## 部署选型决策（综合三档 bench 数据）

详细的决策矩阵 + 何时该切 kernel WG 的触发条件 + 迁移路径，看设计文档
**`docs/sing-box-hot-reload.md` §15.7 对比小结 + 部署选型决策**。

简短结论（2026-06，B14j delta path 之后）：

| 场景 | 推荐 |
|---|---|
| 客户端 / 中小 server（< 5K active peer，< 1 Gbps） | **sing-box wireguard-go**（B14j 之后 reload 跟 kernel 1.6x 量级，跨平台 + 无特权 + 内存够） |
| 大规模 server（> 5K active peer，或 > 1 Gbps，或严格内存预算） | **kernel WG**（内存 20-70x 优势 + 高并发握手 + 高吞吐） |
| 已存在 kernel WG 部署、需要 sing-box 做路由/观测 | **混合**：kernel WG 接 UDP + sing-box `tun` inbound 接管 wg0 接口 |

**nvpn 当下用 sing-box**：客户端为主，多 endpoint 分流也撑得住，远未触及 wireguard-go 的容量上限。
将来如果服务端规模做大、active peer 数 > 5K，按 §15.7 迁移路径切 kernel（不需要改 sing-box 主体代码）。
