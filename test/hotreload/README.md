# nvpn-hotreload PoC 测试

验证 fork 加的 SIGHUP 热加载逻辑：sing-box 收到 SIGHUP 时不重启 instance，
只 swap route.rules / rule_set，已建立的 TCP/UDP 连接不断。

## 一键运行（容器内）

```bash
# 在 dep/sing-box 目录下
docker build -f test/hotreload/Dockerfile -t sb-hotreload-test .
docker run --rm sb-hotreload-test
```

期望输出（每行都是 ✓）：

```
T1 v1: upstream.local → direct → 200
T2 sing-box PID=N 仍存活（未被 stop-restart）
T3 日志含 [hotreload] 标记
T4 v2 拦截规则生效：HTTP 502/000 (非 200)
T5 长连接保活：reload 后仍在接收数据（X → Y bytes）

  所有测试通过 — hot-reload PoC 验证完成
```

## 测试矩阵

| 用例 | 验证 |
|---|---|
| T1 | v1 状态下匹配规则按预期工作（base line） |
| T2 | SIGHUP 后 sing-box 进程 PID 不变（不重启） |
| T3 | 日志含 `[hotreload]` 标记（确认走了新代码而非旧 stop-restart） |
| T4 | v2 新加的 block 规则立即生效（新连接被拦截） |
| T5 | 切换前启动的长连接（限速下载 10MB）reload 后仍在接收数据 |

T5 是核心 — 解决上游 [#3731](https://github.com/SagerNet/sing-box/issues/3731)
报告的"reload 断现有连接"问题。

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
│    rules v1 = []                                                │
│    rules v2 = [domain upstream.local → block]                   │
│                                                                 │
│  curl (client，run-test.sh 里跑)                                │
│    proxy = 127.0.0.1:7890                                      │
│    target = http://upstream.local:8080/...                      │
│                                                                 │
│  /etc/hosts: upstream.local → 127.0.0.1                        │
│                                                                 │
└─────────────────────────────────────────────────────────────────┘
```

## 文件清单

| 文件 | 内容 |
|---|---|
| `Dockerfile` | multi-stage：golang:1.25-alpine 编译 sing-box → alpine:3.19 跑测试 |
| `Caddyfile` | upstream HTTP server，提供 /hello 和 /bigfile |
| `configs/v1.json` | sing-box 初始 config（无 block 规则） |
| `configs/v2.json` | sing-box 新 config（加 upstream.local → block） |
| `run-test.sh` | 测试主逻辑（含 5 个用例） |
| `.dockerignore` | 排除 .git / docs 加快 build context 上传 |

## 与上游 sing-box 测试的差异

上游 `test/` 用 dockertest 跑各种 outbound 联调（VLESS/Trojan/...）。
本目录专门验证 nvpn fork 加的 SIGHUP 热加载行为，不混在上游测试里。
