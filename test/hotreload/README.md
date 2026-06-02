# nvpn-hotreload 测试

验证 fork 加的 SIGHUP 热加载逻辑：sing-box 收到 SIGHUP 时不重启 instance，
只 swap `route.rules` / `route.rule_set` / `dns.rules`，已建立的 TCP/UDP 连接不断。

> 完整设计文档见 nvpn 主仓库 `docs/sing-box-hot-reload.md`

## 一键运行

### 功能测试（25 用例）

```bash
# 在 dep/sing-box 目录下
docker build -f test/hotreload/Dockerfile -t sb-hotreload-test .
docker run --rm sb-hotreload-test
```

### 压力 + race 测试（推荐发版前跑）

```bash
docker build -f test/hotreload/Dockerfile.race -t sb-hotreload-race .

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
| T8/T8b | outbound 变化触发 stop-restart 路径 + 重启后仍可服务 |
| T9/T9b/T9c | process_name 规则 reload（按需起 processSearcher） |
| T10/T10b | inline rule_set 引用 reload 后真生效 |
| T11/T11b | dns.servers 变化触发 stop-restart（CanHotReload=false） |
| T12/T12b/T12c | dns.rules 变化走 hot-reload + 日志 + route 规则保留 |
| T13/T13b | dns.rules 清空也是 hot-reload |
| T14/T14b | logical OR + 跨 rule_set 嵌套引用 reload 后生效 |
| T15/T15b | rule_set 内容变化（同 tag、不同 rules）热透传 |

### 压力 (`run-stress.sh`)

| 检查 | 验证 |
|---|---|
| STRESS-1 | sing-box PID 全程不变 |
| STRESS-2 | 无 panic |
| STRESS-3 | race detector 输出（`/tmp/race.*`）不存在 |
| STRESS-4 | 日志无 `DATA RACE` 警告 |
| STRESS-5 | reload 计数 ≥ rotator 触发次数 × 80% |
| STRESS-6 | 全程未触发 stop-restart 路径（所有配置都是 rules-only diff） |

## 测试架构

```
┌─ 容器 ─────────────────────────────────────────────────────────┐
│                                                                 │
│  Caddy (upstream)                                              │
│    :8080 /hello   → "OK"                                       │
│    :8080 /bigfile → 10MB file_server (用于长连接测试)            │
│                                                                 │
│  sing-box-nvpn (proxy)                                         │
│    :7890 mixed inbound                                         │
│    config swap v1..v9 触发各种路径                              │
│                                                                 │
│  curl (client)                                                  │
│    -x 127.0.0.1:7890 http://upstream.local:8080/...            │
│                                                                 │
│  /etc/hosts: upstream.local → 127.0.0.1                        │
│                                                                 │
└─────────────────────────────────────────────────────────────────┘
```

## 文件清单

| 文件 | 内容 |
|---|---|
| `Dockerfile` | 功能测试镜像（multi-stage：golang:1.25-alpine → alpine:3.19） |
| `Dockerfile.race` | 压力测试镜像（`go build -race` + entrypoint dispatcher） |
| `entrypoint.sh` | MODE=test\|stress\|both 分发到对应脚本 |
| `Caddyfile` | upstream HTTP server，提供 /hello 和 /bigfile |
| `configs/v1.json` | 初始 config（无规则） |
| `configs/v2.json` | + domain block 规则 |
| `configs/v3.json` | + 新 outbound（触发 stop-restart） |
| `configs/v4.json` | + process_name 规则 |
| `configs/v5.json` | + inline rule_set 引用 |
| `configs/v6.json` | + dns section（servers + 空 rules） |
| `configs/v7.json` | v6 + dns.rules（reject 规则） |
| `configs/v8.json` | + logical OR 跨多个 rule_set |
| `configs/v9.json` | v8 + rs-blocked 内容换掉 |
| `run-test.sh` | 25 个功能 case |
| `run-stress.sh` | 高并发 + 高频 SIGHUP，6 项检查 |

## 与上游 sing-box 测试的差异

上游 `test/` 用 dockertest 跑各种 outbound 联调（VLESS/Trojan/...）。
本目录专门验证 nvpn fork 加的 SIGHUP 热加载行为，不混在上游测试里。
