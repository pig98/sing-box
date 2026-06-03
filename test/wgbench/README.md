# wg-bench：sing-box WireGuard endpoint 规模 benchmark

测 sing-box 在 wireguard-go 上跑 N 个 peer 的 idle/启动/reload/keepalive 开销。
单 endpoint 多 peer 场景（典型："server 接 N 客户端"或"client 多 upstream 分流"）。

## 一键跑

```bash
# 在 dep/sing-box/ 内
docker build -f test/wgbench/Dockerfile -t sb-wgbench .

# 默认跑 100/500/1k/5k/1w/5w
docker run --rm sb-wgbench

# 模拟 4c/8g 机器
docker run --rm --cpus 4 --memory 8g sb-wgbench

# 只跑特定 N
docker run --rm -e PEERS_LIST="1000 50000" sb-wgbench

# 调采样窗口
docker run --rm -e CPU_SAMPLE_SEC=10 -e SETTLE_SEC=5 sb-wgbench

# 5w peer 在弱机器上 reload 可能 >60s，调超时
docker run --rm -e PEERS_LIST="50000" -e RELOAD_TIMEOUT_SEC=600 sb-wgbench
```

输出 CSV 到 stdout，方便落盘：
```bash
docker run --rm --cpus 4 --memory 8g sb-wgbench 2>/dev/null | tee /tmp/bench.csv
```

## 参数（环境变量）

| 变量 | 默认 | 说明 |
|---|---|---|
| `PEERS_LIST` | `"100 500 1000 5000 10000 50000"` | 空格分隔的 N 列表 |
| `SETTLE_SEC` | `3` | sing-box 启动后等几秒再采 RSS |
| `CPU_SAMPLE_SEC` | `5` | CPU 占用采样窗口（秒） |
| `RELOAD_TIMEOUT_SEC` | `300` | 等 hot-reload 完成的超时（5w 实测 ~25s） |

## 输出列

```
n,startup_ms,rss_mb,idle_cpu_pct,reload_ms,keepalive_cpu_pct
```

| 列 | 含义 |
|---|---|
| `n` | peer 数量 |
| `startup_ms` | 从 sing-box 启动到 "started" log 的耗时（含 N peer 的 IpcSet + 解析） |
| `rss_mb` | 稳态 RSS（idle 状态，N peer 配置驻留的内存） |
| `idle_cpu_pct` | 稳态 CPU 占用（idle，单核刻度 0-100，多核可超 100）。**没开 keepalive、没数据流量**——纯配置驻留成本 |
| `reload_ms` | 一次 hot-reload 的耗时（v1→v2 加全部 peer 的 `persistent_keepalive_interval=25`，走 UpdatePeers fast path），从 SIGHUP 到 "peers updated without tunnel restart" 日志出现 |
| `keepalive_cpu_pct` | reload 后稳态 CPU（**所有 peer 都开了 keepalive=25**）。跟 idle 列对比能看出 keepalive 的实际开销 |

## 测的是什么 / 不测什么

✅ **测的**：
- 配置驻留的内存开销（每 peer ~30-35 KB）
- 启动时 IpcSet + curve25519 派生 + trie 构建的 CPU
- hot-reload 走 UpdatePeers fast path 一次的端到端时间
- keepalive 流量（连不通的服务器、纯发包）的 CPU 成本

❌ **不测的**：
- **真握手**：peer 全指 `127.0.0.1:9`（UDP discard），没人回应。沒有完整的 Noise handshake。
- **数据吞吐**：没有真流量。
- **多 endpoint**：单 endpoint 多 peer。5w endpoint 一个 endpoint 一个 gVisor stack，直接 OOM，没意义测。
- **server 接收侧**：sing-box 没有 WG inbound，本测试模拟的是 "sing-box 作为 client 配 N upstream peer" 的场景。但 wireguard-go 在 client/server 侧的数据结构成本基本一致，可以作为 server 侧的成本估算上限。

## 4c/8g 实测数据（参考）

跑：`docker run --rm --cpus 4 --memory 8g sb-wgbench`（M1 Mac docker desktop，2026-06）

```
n,startup_ms,rss_mb,idle_cpu_pct,reload_ms,keepalive_cpu_pct
100,52,34,0.0,58,0.0
500,126,51,0.0,236,1.2
1000,226,68,0.0,444,3.8
5000,1108,209,0.0,2260,28.2
10000,2380,393,0.0,4445,83.4
50000,12261,1693,0.0,24585,383.6
```

读法：

- **内存**：~30-35 KB/peer。5w peer ≈ 1.7 GB，8g 装得下
- **启动**：线性，~240 µs/peer。5w peer 启动要 **12 秒**
- **idle CPU**：~0% across the board。peer 数量本身基本零开销，前提是没有 traffic / keepalive
- **reload**：线性偏陡，**5w peer 一次 reload 25 秒**（主线程阻塞）。SIGHUP 频率不能太高
- **keepalive CPU**：**这是真瓶颈**。线性扩张，1w peer ≈ 1 核满载，5w peer ≈ **383% ≈ 4 核打爆**（每 25s 给 5w 个 peer 各发一个 keepalive = 2000 pps，每个 packet 走 ChaCha20-Poly1305 + UDP send，userspace 实现 CPU 大头）

**结论**：
- **不开 keepalive**：5w peer 在 4c/8g 上 idle 没问题，内存够，CPU 安静
- **开 keepalive**：基本不可行。要么砍 peer 数到 ~1w，要么换 kernel WG
- **reload 阻塞 25s**：5w 规模下 hot-reload 必须谨慎，不能高频

## 自己重跑指南

1. 改了 sing-box 代码想重测：`docker build -f test/wgbench/Dockerfile -t sb-wgbench .` + `docker run --rm sb-wgbench`
2. 想跑别的 N 范围：`-e PEERS_LIST="500 2000 8000"`
3. 想模拟具体硬件：`--cpus N --memory Mg`
4. 想 CSV 落盘对比：`2>/dev/null | tee results-$(date +%Y%m%d).csv`
5. 想加新列（如 GC stats / file descriptor 数等）：改 `run-bench.sh` 的 `run_one` 函数

## 文件清单

| 文件 | 内容 |
|---|---|
| `Dockerfile` | multi-stage：编 sing-box-nvpn + wg-bench-gen，alpine runtime |
| `cmd/wg-bench-gen/main.go` | 参数化生成 N peer 的 sing-box config（deterministic keypair，固定 seed） |
| `run-bench.sh` | 编排：循环 N，启 sing-box，采指标，SIGHUP reload，输出 CSV |
| `README.md` | 本文件 |
