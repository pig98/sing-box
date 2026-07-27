# nvpn-hotreload 测试

验证 fork 加的 SIGHUP 热加载逻辑：sing-box 收到 SIGHUP 时不重启 instance，
按变化类型走 `route.rules` / `route.rule_set` / `dns.rules` 的 swap 或
`inbound` / `outbound` / `endpoint` 的 by-tag add/remove/modify，
已建立的 TCP/UDP 连接尽最大努力不断。

> 完整设计文档见 nvpn 主仓库 `docs/sing-box-hot-reload.md`

## 一键运行

### 功能测试（61 用例）

```bash
# 构建上下文是 dep/（不是 dep/sing-box）：go.mod 有
# `replace github.com/sagernet/wireguard-go => ../wireguard-go`，
# 上下文扎在 sing-box/ 里够不到那个目录。
cd dep
docker build -f sing-box/test/hotreload/Dockerfile -t sb-hotreload-test .
docker run --rm sb-hotreload-test
```

### 压力 + race 测试（发版前必跑）

```bash
cd dep   # 同上，上下文是 dep/
docker build -f sing-box/test/hotreload/Dockerfile.race -t sb-hotreload-race .

# 仅压测
docker run --rm -e MODE=stress sb-hotreload-race

# 功能测试 + 压测
docker run --rm -e MODE=both sb-hotreload-race
```

压测参数（环境变量覆盖默认）：
- `STRESS_DURATION=25` 持续秒数
- `STRESS_WORKERS=8` 并发 curl worker 数
- `STRESS_SIGHUP_INTERVAL_MS=80` rotator 间隔毫秒

## 测试矩阵

### 功能 (`run-test.sh`)

| 用例 | 验证 |
|---|---|
| T1 | v1 base line：upstream.local → direct → 200 |
| T2 | SIGHUP 后 sing-box PID 不变（没走 stop-restart） |
| T3 | 日志含 `[hotreload]` 标记 |
| T4 | v2 新增 block 规则立刻生效 |
| **T5** | **长连接保活**：50KB/s 限速下载在 reload 期间持续接收数据（核心目标） |
| T6 | 连续多次 SIGHUP，PID 始终不变，reload 计数 ≥ 3 |
| T7 | 无变化 SIGHUP 输出 no-op |
| T8/T8b | outbound hot-add（v3 加 direct-alt）→ PID 不变 + clash-api 见新 outbound |
| T9/T9b/T9c | process_name 规则 reload（按需起 processSearcher） |
| T10/T10b | inline rule_set 引用 reload 后真生效 |
| **T11/T11b** | dns.servers 变化也走 hot-reload（不再 stop-restart） |
| T12/T12b/T12c | dns.rules 变化走 hot-reload + 日志 + route 规则保留 |
| T13/T13b | dns.rules 清空也是 hot-reload |
| T14/T14b | logical OR + 跨 rule_set 嵌套引用 reload 后生效 |
| T15/T15b | rule_set 内容变化（同 tag、不同 rules）热透传 |
| **T16/T16b/T16c** | **outbound hot-add**（v9→v11 加 direct-extra）：PID 不变 + 长连接保活 + clash-api 见新 outbound |
| **T17/T17b/T17c** | **outbound hot-remove**（v11→v12 删 direct-alt）：PID 不变 + 长连接（走 direct）保活 + clash-api 不见 direct-alt |
| **T18/T18b/T18c** | **inbound hot-add**（v12→v13 加 mixed-in-secondary on :7891）：PID 不变 + 长连接（走 :7890）保活 + 新 :7891 可服务 |
| **T19/T19b/T19c** | **inbound hot-remove**（v13→v12 删 :7891）：PID 不变 + 长连接（走 :7890）保活 + :7891 已关闭 |
| **T22/T22b/T22d** | **WG endpoint hot-add**（v12→v15 加 wg-A）→ PID 不变 + clash-api 见 wg-A + **数据面真握手成功**（curl → wg-A → server-A 200） |
| **T23/T23b** | **WG peer 加 persistent_keepalive_interval**（v15→v16）→ UpdatePeers 快路径 |
| **T24/T24b** | **WG peer allowed_ips union 扩大**（v16→v17 加新网段）→ in-place UpdatePeers via Device.UpdateRouteAddress（不再 fallback recreate） |
| **T25/T25b** | **WG 多 peer 改 peer2 endpoint 地址**（v17→v18）→ UpdatePeers 快路径 |
| **T25c** | **快速 union 振荡**：v18→v16→v18 1 秒内连续两次 SIGHUP，模拟生产 disconnect-reconnect 场景（gen=N peers=1 → gen=N+1 peers=0 → gen=N+2 peers=1）→ PID 不变 + 0 fallback recreate + 2 次 UpdatePeers 快路径 |
| **T26/T26b/T26c/T26d/T26e** | **添加第二个 WG endpoint**（v18→v19 加 wg-B）→ endpoint hot-add，**wg-A 长连接不断 + 新 wg-B 真打通** |
| **T27/T27b/T27d** | **删除 wg-B**（v19→v18）→ endpoint hot-remove，**wg-A 长连接不断** |
| **T28/T28b/T28c** | **修改 WG 非 peers 字段（mtu）**（v18→v20）→ 直接 Endpoint.Create 全量替换 |

> **WG 数据面测试**靠 `cmd/wg-test-server/` 提供真正的 server 端（gVisor 用户态栈
> 终结 WG，netstack 上跑 HTTP server）。T22d/T26d/T26e/T27d 都走真握手 + 真流量，
> 不是 mock。

### 压力 (`run-stress.sh`)

| 检查 | 验证 |
|---|---|
| STRESS-1 | sing-box PID 全程不变 |
| STRESS-2 | 无 panic |
| STRESS-3 | race detector 输出（`/tmp/race.*`）不存在 |
| STRESS-4 | 日志无 `DATA RACE` 警告 |
| STRESS-5 | reload 计数 ≥ rotator 触发次数 × 80% |
| STRESS-6 | 全程未触发 stop-restart 路径（所有配置都是可热加载 diff） |

压测 rotator 在 v6/v7/v8/v9/v10/v11/v12 之间高频切换，**含 outbound add/remove 路径**。

## 测试架构

```
┌─ 容器 ─────────────────────────────────────────────────────────┐
│                                                                 │
│  Caddy (upstream HTTP，宿主机网卡)                              │
│    :8080 /hello   → "OK"                                       │
│    :8080 /bigfile → 10MB file_server (用于长连接测试)            │
│                                                                 │
│  wg-test-server (gVisor netstack-backed WireGuard server)      │
│    server-A: UDP :51821 ↔ http 10.10.0.1:8080 (in-tunnel)      │
│    server-B: UDP :51830 ↔ http 10.20.0.1:8080 (in-tunnel)      │
│    用于 T22d/T26d/T26e/T27d 数据面真握手 + 真流量验证            │
│                                                                 │
│  sing-box-nvpn (proxy)                                         │
│    :7890 mixed inbound (T18 期间还会临时加 :7891)               │
│    v15+ endpoints wg-A/wg-B 对接 wg-test-server                │
│    config swap v1..v20 触发各种路径                              │
│                                                                 │
│  curl (client)                                                  │
│    -x 127.0.0.1:7890 http://upstream.local:8080/...  (普通)    │
│    -x 127.0.0.1:7890 http://10.10.0.1:8080/...       (走 wg-A) │
│    -x 127.0.0.1:7890 http://10.20.0.1:8080/...       (走 wg-B) │
│                                                                 │
│  /etc/hosts: upstream.local → 127.0.0.1                        │
│                                                                 │
└─────────────────────────────────────────────────────────────────┘
```

## 文件清单

| 文件 | 内容 |
|---|---|
| `Dockerfile` | 功能测试镜像（multi-stage：golang:1.25-alpine → alpine:3.19；同时编译 sing-box-nvpn + wg-test-server） |
| `Dockerfile.race` | 压力测试镜像（`go build -race` + entrypoint dispatcher） |
| `entrypoint.sh` | MODE=test\|stress\|both 分发到对应脚本 |
| `Caddyfile` | upstream HTTP server，提供 /hello 和 /bigfile |
| `cmd/wg-test-server/main.go` | hot-reload 数据面测试用的内嵌 userspace WG server（gVisor netstack + http server） |
| `configs/v1.json` | 初始 config（无规则） |
| `configs/v2.json` | + domain block 规则 |
| `configs/v3.json` | + 新 outbound `direct-alt`（**v2 起走 hot-add**，不再 stop-restart） |
| `configs/v4.json` | + process_name 规则 |
| `configs/v5.json` | + inline rule_set 引用 |
| `configs/v6.json` | + dns section（servers + 空 rules） |
| `configs/v7.json` | v6 + dns.rules（reject 规则） |
| `configs/v8.json` | + logical OR 跨多个 rule_set |
| `configs/v9.json` | v8 + rs-blocked 内容换掉 |
| `configs/v10.json` | + process_name 规则（用于 stress 触发 lazy-init） |
| `configs/v11.json` | + direct-extra outbound（T16 outbound hot-add） |
| `configs/v12.json` | v11 - direct-alt outbound（T17 outbound hot-remove） |
| `configs/v13.json` | v12 + mixed-in-secondary inbound on :7891（T18 inbound hot-add） |
| `configs/v15.json` | v12 + wg-A endpoint（peer 指 wg-test-server :51821）+ route rule 10.10.0.0/24→wg-A（T22d 数据面） |
| `configs/v16.json` | v15 但 wg-A peer 加 `persistent_keepalive_interval=25`（T23 UpdatePeers 快路径，端口不变保数据面） |
| `configs/v17.json` | v16 加第二个 peer + allowed_ips union 扩大（T24 in-place UpdatePeers + Device.UpdateRouteAddress） |
| `configs/v18.json` | v17 但 peer2 端口换（T25 UpdatePeers） |
| `configs/v19.json` | v18 + wg-B endpoint（peer 指 wg-test-server :51830）+ route rule 10.20.0.0/24→wg-B（T26 endpoint hot-add） |
| `configs/v20.json` | v18 + wg-A mtu=1380（T28 非 peers 字段变 → 全量替换） |
| `run-test.sh` | 61 个功能 case（含 4 个 WG 数据面：T22d/T26d/T26e/T27d） |
| `run-stress.sh` | 高并发 + 高频 SIGHUP + outbound add/remove rotation，6 项检查 |

## 与上游 sing-box 测试的差异

上游 `test/` 用 dockertest 跑各种 outbound 联调（VLESS/Trojan/...）。
本目录专门验证 nvpn fork 加的 SIGHUP 热加载行为，不混在上游测试里。
