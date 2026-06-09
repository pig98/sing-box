#!/bin/bash
# nvpn-hotreload PoC 端到端测试
# 运行环境：容器内（同时含 sing-box-nvpn / caddy / curl）
# 验证：SIGHUP 切换 v1.json → v2.json 时
#   - sing-box 进程不重启（PID 不变）
#   - 已建立的长连接不断
#   - 新规则下次匹配立即生效

set -u

GREEN='\033[0;32m'
RED='\033[0;31m'
YELLOW='\033[0;33m'
NC='\033[0m'

pass() { echo -e "${GREEN}✓${NC} $*"; }
fail() { echo -e "${RED}✗${NC} $*"; FAILED=1; }
info() { echo -e "${YELLOW}→${NC} $*"; }

FAILED=0
SB_LOG=/tmp/sb.log
ACTIVE_CFG=/tmp/active.json
LONGCONN_OUT=/tmp/longconn.out

# ── setup ──────────────────────────────────────────────────────────────────

info "准备 bigfile (10MB) 给长连接 curl 用"
dd if=/dev/zero of=/srv/bigfile bs=1M count=10 status=none

info "启动 caddy（upstream，:8080）"
caddy run --config /etc/Caddyfile --adapter caddyfile > /tmp/caddy.log 2>&1 &
CADDY_PID=$!
sleep 0.5

# /etc/hosts 加 upstream.local → 127.0.0.1，让 sing-box 按 domain 规则匹配
echo "127.0.0.1 upstream.local" >> /etc/hosts

# 启动 wg-test-server：T22d/T26d/T26e/T27d 用它做真握手 + 数据面验证
# server-A: UDP :51821, HTTP on 10.10.0.1:8080
# server-B: UDP :51830, HTTP on 10.20.0.1:8080
info "启动 wg-test-server（gVisor netstack-backed WireGuard server）"
/usr/local/bin/wg-test-server > /tmp/wg-test-server.log 2>&1 &
WG_SRV_PID=$!
sleep 1
if ! kill -0 $WG_SRV_PID 2>/dev/null; then
    fail "wg-test-server 启动失败"
    cat /tmp/wg-test-server.log
    exit 1
fi
info "wg-test-server PID=$WG_SRV_PID"

info "启动 sing-box-nvpn with v1 (无 block 规则)"
cp /etc/sb/v1.json $ACTIVE_CFG
sing-box-nvpn run -c $ACTIVE_CFG > $SB_LOG 2>&1 &
SB_PID=$!
sleep 1.5

if ! kill -0 $SB_PID 2>/dev/null; then
    fail "sing-box 启动失败"
    cat $SB_LOG
    exit 1
fi
info "sing-box PID=$SB_PID, caddy PID=$CADDY_PID"

# ── T1: v1 状态下 upstream.local → direct → 200 ────────────────────────────

info "[T1] v1 状态：curl upstream.local:8080/hello 应返回 200"
RESULT1=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT1" = "200" ]; then
    pass "T1 v1: upstream.local → direct → 200"
else
    fail "T1 v1: expected 200, got $RESULT1"
fi

# ── 启动长连接 curl ─────────────────────────────────────────────────────────

info "启动长连接 curl（10MB 文件，限速 50KB/s ≈ 200s 总耗时）"
rm -f $LONGCONN_OUT
( curl -s --max-time 60 --limit-rate 50K \
       -x 127.0.0.1:7890 http://upstream.local:8080/bigfile \
       -o $LONGCONN_OUT 2> /tmp/curl-longconn.err ) &
LONG_PID=$!

# 等 1.5s 确保长连接确实在下载
sleep 1.5
BYTES_BEFORE=$(stat -c %s $LONGCONN_OUT 2>/dev/null || echo 0)
info "长连接已下载 $BYTES_BEFORE bytes (应该 > 0)"
if [ "$BYTES_BEFORE" = "0" ]; then
    fail "长连接没启动 / 立即失败，无法测保活"
    cat /tmp/curl-longconn.err
fi

# ── 切换 v1 → v2 + SIGHUP ──────────────────────────────────────────────────

info "[switch] cp v2.json → active.json + kill -HUP $SB_PID"
cp /etc/sb/v2.json $ACTIVE_CFG
kill -HUP $SB_PID
sleep 0.8

# ── T2: sing-box 进程未重启 ────────────────────────────────────────────────

if kill -0 $SB_PID 2>/dev/null; then
    pass "T2 sing-box PID=$SB_PID 仍存活（未被 stop-restart）"
else
    fail "T2 sing-box PID=$SB_PID 已退出（说明走了旧的 stop-restart 路径）"
fi

# ── T3: 日志确认 hotreload ─────────────────────────────────────────────────

if grep -q "hotreload" $SB_LOG; then
    pass "T3 日志含 [hotreload] 标记"
    grep "hotreload" $SB_LOG | sed 's/^/      /'
else
    fail "T3 日志无 hotreload 标记 — SIGHUP 可能没触发新代码"
    tail -20 $SB_LOG
fi

# ── T4: v2 新规则立即生效 — upstream.local → block ─────────────────────────

info "[T4] v2 状态：curl upstream.local:8080/hello 应被 block 拦截"
# block outbound 通常表现为 502 或超时；只要不是 200 就算 block 生效
RESULT4=$(curl -s --max-time 4 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT4" != "200" ]; then
    pass "T4 v2 拦截规则生效：HTTP $RESULT4 (非 200)"
else
    fail "T4 v2 规则未生效：仍是 200，规则没切过去"
fi

# ── T5: 长连接保活 ─────────────────────────────────────────────────────────

sleep 1
BYTES_AFTER=$(stat -c %s $LONGCONN_OUT 2>/dev/null || echo 0)
info "长连接最新累计 $BYTES_AFTER bytes (vs 切换前 $BYTES_BEFORE)"
if [ "$BYTES_AFTER" -gt "$BYTES_BEFORE" ]; then
    pass "T5 长连接保活：reload 后仍在接收数据（$BYTES_BEFORE → $BYTES_AFTER bytes）"
else
    fail "T5 长连接断开：reload 后未再接收数据（卡在 $BYTES_BEFORE bytes）"
fi

# ── T6: 连续多次 SIGHUP（v2 → v1 → v2）都热加载，PID 不变 ───────────────────

info "[T6] 连续 SIGHUP：v2 → v1 → v2，PID 应始终是 $SB_PID"
cp /etc/sb/v1.json $ACTIVE_CFG; kill -HUP $SB_PID; sleep 0.4
cp /etc/sb/v2.json $ACTIVE_CFG; kill -HUP $SB_PID; sleep 0.4
RELOAD_COUNT=$(grep "rules reloaded without restart" $SB_LOG | wc -l)
if kill -0 $SB_PID 2>/dev/null && [ "$RELOAD_COUNT" -ge 3 ]; then
    pass "T6 连续 SIGHUP：PID=$SB_PID 仍存活；热加载触发 $RELOAD_COUNT 次（≥ 3 = T4 那次 + 这里 2 次）"
else
    fail "T6 连续 SIGHUP 异常：alive=$(kill -0 $SB_PID 2>/dev/null && echo yes || echo no), reload_count=$RELOAD_COUNT"
fi

# ── T7: SIGHUP 但 config 无变化 → no-op ────────────────────────────────────

info "[T7] config 无变化的 SIGHUP 应输出 no-op"
kill -HUP $SB_PID; sleep 0.4
if grep -q "config unchanged, no-op" $SB_LOG; then
    pass "T7 unchanged SIGHUP no-op 生效"
else
    fail "T7 unchanged SIGHUP 没有 no-op 日志"
fi

# ── T8: 改 outbound（v3 新增 direct-alt）现在走 hot-reload（不 stop-restart） ────
# 历史：之前 outbound 变化只能 stop-restart；新版支持 hot add/remove/modify。
# 期望：PID 不变 + 日志含 hot-reload + 新 outbound 出现在 clash-api。

info "[T8] 切到 v3 (新增 direct-alt outbound)：outbound hot-add 验证（不重启）"
OLD_PID=$SB_PID
PRE_T8_RELOAD=$(grep "rules reloaded without restart" $SB_LOG | wc -l)
cp /etc/sb/v3.json $ACTIVE_CFG
kill -HUP $SB_PID
sleep 1
NEW_T8_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$OLD_PID" = "$NEW_T8_PID" ] && kill -0 $NEW_T8_PID 2>/dev/null; then
    pass "T8 outbound hot-add 未触发 stop-restart（PID=$NEW_T8_PID 不变）"
else
    fail "T8 PID 变了或进程死了（OLD=$OLD_PID, NEW=$NEW_T8_PID）"
fi
if curl -s --max-time 2 http://127.0.0.1:9091/proxies/direct-alt | grep -q "direct-alt"; then
    pass "T8b clash-api 能看到新加的 direct-alt outbound"
else
    fail "T8b clash-api 看不到 direct-alt（hot-add 没生效）"
fi
# 长连接此时仍在跑（从 T5/T6 起来的），验证 outbound 增删不影响它
sleep 1
BYTES_T8=$(stat -c %s $LONGCONN_OUT 2>/dev/null || echo 0)
info "T8c 长连接累计 $BYTES_T8 bytes（outbound 变化不应中断已建连接）"

# 找出当前 sing-box 进程
NEW_SB_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
info "OLD PID=$OLD_PID, NEW PID=$NEW_SB_PID"

# ── T9: process_name 规则 reload（验证 B6 修复：processSearcher 按需起） ────

info "[T9] 切到 v4 (含 process_name 规则)：reload 不能 panic"
cp /etc/sb/v4.json $ACTIVE_CFG
kill -HUP $NEW_SB_PID
sleep 0.8
if kill -0 $NEW_SB_PID 2>/dev/null; then
    pass "T9 process_name reload 后 sing-box 仍存活（B6 修复：processSearcher 按需初始化未 panic）"
    if grep -q "rules reloaded.*needFindProcess=true" $SB_LOG; then
        pass "T9b hot-reload 日志含 needFindProcess=true（process 规则识别 + processSearcher 初始化）"
    else
        fail "T9b hot-reload 没识别到 process 规则（B7 未修复）"
    fi
else
    fail "T9 process_name reload 后 sing-box 进程死了（B6 没修复）"
    tail -20 $SB_LOG
fi
# 验证 process_name 规则不会拦截到 curl（__nvpn_never_match__ 永远不命中）
RESULT9=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT9" = "200" ]; then
    pass "T9c curl 不被 process 规则误拦（200 OK，process 规则未命中 curl）"
else
    fail "T9c curl 异常被拦：HTTP $RESULT9"
fi

# ── T10: rule_set 引用 reload（验证 B1 修复：rule.Start 拉到新 ruleSet） ───

info "[T10] 切到 v5 (含 inline rule_set 引用)：rule_set 必须真生效"
cp /etc/sb/v5.json $ACTIVE_CFG
kill -HUP $NEW_SB_PID
sleep 0.8
if ! kill -0 $NEW_SB_PID 2>/dev/null; then
    fail "T10 rule_set reload 后进程死了"
    tail -20 $SB_LOG
else
    pass "T10 rule_set reload 后 sing-box 仍存活"
fi
# rule_set 引用 upstream.local，curl 应该被 block
RESULT10=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT10" != "200" ]; then
    pass "T10b rule_set 引用生效：HTTP $RESULT10 (非 200) — 说明 RuleSetItem.Start 正确拉到新 ruleSet (B1 修复)"
else
    fail "T10b rule_set 引用未生效：HTTP 200（B1 没修对，RuleSetItem.setList 是空的）"
fi

# 找最新 PID（中间可能没 stop-restart 因为都是纯 route 变化）
NEW_SB_PID=$(pgrep -f "sing-box-nvpn run" | head -1)

# ── T11: 切到 v6 (新增 dns.servers + dns 段)：新版支持 dns server hot-add → PID 不变 ─

info "[T11] 切到 v6 (新增 dns 段含 servers)：dns server hot-add（PID 不变）"
PRE_T11_PID=$NEW_SB_PID
cp /etc/sb/v6.json $ACTIVE_CFG
kill -HUP $NEW_SB_PID
sleep 1
POST_T11_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
NEW_SB_PID=$POST_T11_PID
if [ "$PRE_T11_PID" = "$POST_T11_PID" ] && kill -0 $POST_T11_PID 2>/dev/null; then
    pass "T11 dns servers 变化走 hot-reload，PID=$POST_T11_PID 不变（新版功能）"
else
    fail "T11 PID 变了（PRE=$PRE_T11_PID, POST=$POST_T11_PID）"
fi
# v6 含 block 规则，HTTP 仍应被拦
RESULT11=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT11" != "200" ]; then
    pass "T11b hot-reload 后 v6 规则仍然生效（block: HTTP $RESULT11）"
else
    fail "T11b hot-reload 后 v6 规则未生效（仍 200）"
fi

# ── T12: 切到 v7 (仅 dns.rules 变化)：DNSOnlyRules=true → hot-reload ──────

info "[T12] 切到 v7 (仅追加一条 dns.rules)：CanHotReload=true → hot-reload"
PRE_T12_PID=$NEW_SB_PID
PRE_T12_RELOAD_COUNT=$(grep "dns rules reloaded" $SB_LOG | wc -l)
cp /etc/sb/v7.json $ACTIVE_CFG
kill -HUP $NEW_SB_PID
sleep 0.8
POST_T12_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T12_PID" = "$POST_T12_PID" ] && kill -0 $POST_T12_PID 2>/dev/null; then
    pass "T12 dns.rules 变化未触发 stop-restart（PID=$POST_T12_PID 不变）"
else
    fail "T12 dns.rules 变化错误触发了 stop-restart（PRE=$PRE_T12_PID, POST=$POST_T12_PID）"
fi
POST_T12_RELOAD_COUNT=$(grep "dns rules reloaded" $SB_LOG | wc -l)
if [ "$POST_T12_RELOAD_COUNT" -gt "$PRE_T12_RELOAD_COUNT" ]; then
    pass "T12b 日志含 'dns rules reloaded'（dns.Router.ReloadRules 已执行：$PRE_T12_RELOAD_COUNT → $POST_T12_RELOAD_COUNT）"
else
    fail "T12b 日志没有 'dns rules reloaded'（dns hot-reload 未触发）"
    tail -20 $SB_LOG
fi
# route 规则没变，curl 仍应被 block
RESULT12=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT12" != "200" ]; then
    pass "T12c hot-reload 后 route 规则仍生效（block: HTTP $RESULT12）"
else
    fail "T12c hot-reload 后 route 规则丢失（仍 200）"
fi

# ── T13: v7 → v6 移除 dns.rules：hot-reload + log 含 'dns rules reloaded: 0' ─

info "[T13] 切回 v6 (移除 dns.rules)：dns rules 减少也走 hot-reload"
cp /etc/sb/v6.json $ACTIVE_CFG
kill -HUP $POST_T12_PID
sleep 0.8
POST_T13_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T12_PID" = "$POST_T13_PID" ] && kill -0 $POST_T13_PID 2>/dev/null; then
    pass "T13 dns rules 移除走 hot-reload（PID=$POST_T13_PID 不变）"
else
    fail "T13 dns rules 移除错误触发 stop-restart（PRE=$POST_T12_PID, POST=$POST_T13_PID）"
fi
if grep -q "dns rules reloaded: 0 rules" $SB_LOG; then
    pass "T13b 日志含 'dns rules reloaded: 0 rules'（dns rules 清空生效）"
else
    fail "T13b 日志没有 'dns rules reloaded: 0 rules'"
fi

# 最终 PID 用于 cleanup
NEW_SB_PID=$POST_T13_PID

# ── T14: 切到 v8 (logical OR 跨多个 rule_set)：嵌套引用必须 reload 后仍生效 ─

info "[T14] 切到 v8 (logical OR 跨 rs-blocked + rs-trusted-ip)：hot-reload + 嵌套 rule_set 引用生效"
PRE_T14_PID=$NEW_SB_PID
cp /etc/sb/v8.json $ACTIVE_CFG
kill -HUP $PRE_T14_PID
sleep 0.8
POST_T14_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T14_PID" = "$POST_T14_PID" ] && kill -0 $POST_T14_PID 2>/dev/null; then
    pass "T14 logical+rule_set 嵌套 reload 走 hot-reload（PID=$POST_T14_PID 不变）"
else
    fail "T14 logical+rule_set 嵌套 reload 错误触发 stop-restart（PRE=$PRE_T14_PID, POST=$POST_T14_PID）"
fi
# upstream.local 命中 rs-blocked → logical OR → block
RESULT14=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT14" != "200" ]; then
    pass "T14b logical OR 命中 rs-blocked → block 生效（HTTP $RESULT14）"
else
    fail "T14b logical OR 未命中 rs-blocked（仍 200，嵌套 rule_set 引用没生效）"
    tail -30 $SB_LOG
fi

# ── T15: 切到 v9 (修改 rs-blocked 内容)：rule_set 内容变化要透传到 logical 规则 ─

info "[T15] 切到 v9 (rs-blocked 域名换成 unused，upstream.local 不再被 block)"
cp /etc/sb/v9.json $ACTIVE_CFG
kill -HUP $POST_T14_PID
sleep 0.8
POST_T15_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T14_PID" = "$POST_T15_PID" ] && kill -0 $POST_T15_PID 2>/dev/null; then
    pass "T15 rule_set 内容变化走 hot-reload（PID=$POST_T15_PID 不变）"
else
    fail "T15 rule_set 内容变化错误触发 stop-restart（PRE=$POST_T14_PID, POST=$POST_T15_PID）"
fi
# upstream.local 不再命中 rs-blocked；rs-trusted-ip 是 192.0.2.0/24 也不匹配 127.0.0.1 → final=direct
RESULT15=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT15" = "200" ]; then
    pass "T15b rule_set 内容变化生效：upstream.local 不再被 block（HTTP 200）"
else
    fail "T15b rule_set 内容变化未生效：HTTP $RESULT15（期望 200，旧 rs-blocked 还在生效）"
    tail -30 $SB_LOG
fi

NEW_SB_PID=$POST_T15_PID

# ── T16: 启动一个新长连接 + hot-add outbound (v9→v11) ─────────────────────

info "[T16] 切到 v11（追加 direct-extra outbound）：outbound hot-add 验证"
# 起一个新长连接，等会儿测它会不会断
rm -f /tmp/longconn2.out
( curl -s --max-time 30 --limit-rate 50K \
       -x 127.0.0.1:7890 http://upstream.local:8080/bigfile \
       -o /tmp/longconn2.out 2> /tmp/curl-longconn2.err ) &
LONG2_PID=$!
sleep 1.5
BYTES_T16_BEFORE=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
info "T16 长连接预热 $BYTES_T16_BEFORE bytes"

PRE_T16_PID=$NEW_SB_PID
cp /etc/sb/v11.json $ACTIVE_CFG
kill -HUP $PRE_T16_PID
sleep 1
POST_T16_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T16_PID" = "$POST_T16_PID" ] && kill -0 $POST_T16_PID 2>/dev/null; then
    pass "T16 outbound hot-add 未触发 stop-restart（PID=$POST_T16_PID 不变）"
else
    fail "T16 PID 变了或进程死了（PRE=$PRE_T16_PID, POST=$POST_T16_PID）"
fi
# 长连接是否在 hot-add 后继续接收
sleep 1
BYTES_T16_AFTER=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
if [ "$BYTES_T16_AFTER" -gt "$BYTES_T16_BEFORE" ]; then
    pass "T16b 长连接 outbound hot-add 期间保活：$BYTES_T16_BEFORE → $BYTES_T16_AFTER bytes"
else
    fail "T16b 长连接断了：仍 $BYTES_T16_BEFORE bytes"
fi
# 新 outbound 应能 query 到（通过 clash-api）
if curl -s --max-time 2 http://127.0.0.1:9091/proxies/direct-extra | grep -q "direct-extra"; then
    pass "T16c clash-api 能看到新加的 direct-extra outbound"
else
    fail "T16c clash-api 看不到 direct-extra（hot-add 没生效）"
fi

# ── T17: hot-remove outbound (v11→v12 删 direct-alt) ───────────────────

info "[T17] 切到 v12（删 direct-alt outbound）：outbound hot-remove"
BYTES_T17_BEFORE=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
cp /etc/sb/v12.json $ACTIVE_CFG
kill -HUP $POST_T16_PID
sleep 1
POST_T17_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T16_PID" = "$POST_T17_PID" ] && kill -0 $POST_T17_PID 2>/dev/null; then
    pass "T17 outbound hot-remove 未触发 stop-restart（PID=$POST_T17_PID 不变）"
else
    fail "T17 PID 变了（PRE=$POST_T16_PID, POST=$POST_T17_PID）"
fi
sleep 1
BYTES_T17_AFTER=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
if [ "$BYTES_T17_AFTER" -gt "$BYTES_T17_BEFORE" ]; then
    pass "T17b 长连接 hot-remove 期间保活：$BYTES_T17_BEFORE → $BYTES_T17_AFTER bytes（长连接走 direct，没被 remove 影响）"
else
    fail "T17b 长连接断了：卡在 $BYTES_T17_BEFORE bytes"
fi
# direct-alt 应该没了
if ! curl -s --max-time 2 http://127.0.0.1:9091/proxies/direct-alt | grep -q "direct-alt"; then
    pass "T17c clash-api direct-alt 已不存在（hot-remove 生效）"
else
    fail "T17c direct-alt 仍可查到（remove 没生效）"
fi

# ── T18: hot-add inbound (v12→v13 加 mixed-in-secondary on :7891) ─────

info "[T18] 切到 v13（追加 mixed-in-secondary on :7891）：inbound hot-add"
BYTES_T18_BEFORE=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
cp /etc/sb/v13.json $ACTIVE_CFG
kill -HUP $POST_T17_PID
sleep 1
POST_T18_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T17_PID" = "$POST_T18_PID" ] && kill -0 $POST_T18_PID 2>/dev/null; then
    pass "T18 inbound hot-add 未触发 stop-restart（PID=$POST_T18_PID 不变）"
else
    fail "T18 PID 变了（PRE=$POST_T17_PID, POST=$POST_T18_PID）"
fi
sleep 0.5
BYTES_T18_AFTER=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
if [ "$BYTES_T18_AFTER" -gt "$BYTES_T18_BEFORE" ]; then
    pass "T18b 长连接 inbound hot-add 期间保活（老 :7890 不动）：$BYTES_T18_BEFORE → $BYTES_T18_AFTER bytes"
else
    fail "T18b 长连接断了：卡在 $BYTES_T18_BEFORE bytes"
fi
# 新 inbound :7891 应能接受连接
RESULT_T18=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7891 http://upstream.local:8080/hello)
if [ "$RESULT_T18" = "200" ]; then
    pass "T18c 新 inbound :7891 可服务（HTTP 200）"
else
    fail "T18c 新 inbound :7891 无响应（HTTP $RESULT_T18）"
fi

# ── T19: hot-remove inbound (v13→v12 删 mixed-in-secondary) ────────────

info "[T19] 切回 v12（删 mixed-in-secondary）：inbound hot-remove"
BYTES_T19_BEFORE=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
cp /etc/sb/v12.json $ACTIVE_CFG
kill -HUP $POST_T18_PID
sleep 1
POST_T19_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T18_PID" = "$POST_T19_PID" ] && kill -0 $POST_T19_PID 2>/dev/null; then
    pass "T19 inbound hot-remove 未触发 stop-restart（PID=$POST_T19_PID 不变）"
else
    fail "T19 PID 变了（PRE=$POST_T18_PID, POST=$POST_T19_PID）"
fi
sleep 0.5
BYTES_T19_AFTER=$(stat -c %s /tmp/longconn2.out 2>/dev/null || echo 0)
if [ "$BYTES_T19_AFTER" -gt "$BYTES_T19_BEFORE" ]; then
    pass "T19b 长连接（走 :7890）hot-remove 期间保活：$BYTES_T19_BEFORE → $BYTES_T19_AFTER bytes"
else
    fail "T19b 长连接断了"
fi
# 7891 应该没了
RESULT_T19=$(curl -s --max-time 2 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7891 http://upstream.local:8080/hello 2>/dev/null)
# curl 失败时 -w 输出 "000"；不再 `|| echo 000`（会产生 "000000" 重复）
if [ -z "$RESULT_T19" ] || [ "$RESULT_T19" = "000" ]; then
    pass "T19c :7891 已关闭（curl 无连接，code=$RESULT_T19）"
else
    fail "T19c :7891 仍可连（HTTP $RESULT_T19，remove 没生效）"
fi

NEW_SB_PID=$POST_T19_PID
kill $LONG2_PID 2>/dev/null

# ── T20: DNS server hot-add (v12→v14 加 local-2 server) ──────────────────

info "[T20] 切到 v14（追加 local-2 DNS server）：dns server hot-add"
PRE_T20_PID=$NEW_SB_PID
cp /etc/sb/v14.json $ACTIVE_CFG
kill -HUP $PRE_T20_PID
sleep 1
POST_T20_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T20_PID" = "$POST_T20_PID" ] && kill -0 $POST_T20_PID 2>/dev/null; then
    pass "T20 dns server hot-add 未触发 stop-restart（PID=$POST_T20_PID 不变）"
else
    fail "T20 PID 变了（PRE=$PRE_T20_PID, POST=$POST_T20_PID）"
fi
# 新 DNS server 进 clash-api
if curl -s --max-time 2 http://127.0.0.1:9091/dns/query?name=example.com 2>/dev/null > /tmp/dnsq.out; then
    info "T20 clash-api DNS query 端点可用"
fi
# 主要验证：sing-box 没死，PID 不变
RESULT_T20=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT_T20" = "200" ]; then
    pass "T20b dns server hot-add 后流量仍正常"
else
    fail "T20b dns server hot-add 后流量异常（HTTP $RESULT_T20）"
fi

# ── T21: DNS server hot-remove (v14→v12 删 local-2) ──────────────────

info "[T21] 切回 v12（删 local-2 DNS server）：dns server hot-remove"
cp /etc/sb/v12.json $ACTIVE_CFG
kill -HUP $POST_T20_PID
sleep 1
POST_T21_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T20_PID" = "$POST_T21_PID" ] && kill -0 $POST_T21_PID 2>/dev/null; then
    pass "T21 dns server hot-remove 未触发 stop-restart（PID=$POST_T21_PID 不变）"
else
    fail "T21 PID 变了（PRE=$POST_T20_PID, POST=$POST_T21_PID）"
fi
RESULT_T21=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello)
if [ "$RESULT_T21" = "200" ]; then
    pass "T21b dns server hot-remove 后流量仍正常"
else
    fail "T21b dns server hot-remove 后流量异常（HTTP $RESULT_T21）"
fi

NEW_SB_PID=$POST_T21_PID

# ── T22: WireGuard endpoint hot-add (v12→v15 加 wg-A) ────────────────────

info "[T22] 切到 v15（加 wg-A endpoint）：endpoint hot-add（gVisor 用户态栈）"
PRE_T22_PID=$NEW_SB_PID
cp /etc/sb/v15.json $ACTIVE_CFG
kill -HUP $PRE_T22_PID
sleep 2
POST_T22_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T22_PID" = "$POST_T22_PID" ] && kill -0 $POST_T22_PID 2>/dev/null; then
    pass "T22 wg endpoint hot-add 未触发 stop-restart（PID=$POST_T22_PID 不变）"
else
    fail "T22 PID 变了（PRE=$PRE_T22_PID, POST=$POST_T22_PID）"
fi
if curl -s --max-time 2 http://127.0.0.1:9091/proxies/wg-A 2>/dev/null | grep -q "WireGuard"; then
    pass "T22b clash-api 能看到新加的 wg-A endpoint"
else
    fail "T22b clash-api 看不到 wg-A"
fi

# T22d: 数据面真打通——curl 走 sing-box → wg-A 出口 → 10.10.0.1:8080/hello → 200
# 验证：握手真完成、netstack 双向通、wg-test-server 的 http server 回了 "OK"
# 注意 sing-box 启动 wg-A 后 wireguard-go 需要 1-2s 完成首次握手，所以 sleep 2 在 T22 已经做过了
RESULT_T22D=$(curl -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://10.10.0.1:8080/hello 2>/dev/null)
if [ "$RESULT_T22D" = "200" ]; then
    pass "T22d 数据面：curl → wg-A → server-A:10.10.0.1:8080 → 200（WG 握手 + netstack 双向都通）"
else
    fail "T22d 数据面失败：HTTP=$RESULT_T22D（wg-test-server 没回，或握手未完成）"
    grep -i "wireguard\|wg-A\|handshake" $SB_LOG | tail -5
fi

# ── T23: wg peer 同 public_key + endpoint 不变，仅加 persistent_keepalive（UpdatePeers 快路径） ──

info "[T23] 切到 v16（wg-A peer 加 persistent_keepalive_interval=25s）：UpdatePeers 快路径"
PRE_T23_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
cp /etc/sb/v16.json $ACTIVE_CFG
kill -HUP $POST_T22_PID
sleep 1
POST_T23_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T22_PID" = "$POST_T23_PID" ] && kill -0 $POST_T23_PID 2>/dev/null; then
    pass "T23 wg peer endpoint 变化 PID=$POST_T23_PID 不变"
else
    fail "T23 PID 变了（PRE=$POST_T22_PID, POST=$POST_T23_PID）"
fi
POST_T23_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
if [ "$POST_T23_RELOAD" -gt "$PRE_T23_RELOAD" ]; then
    pass "T23b 日志含 'peers updated without tunnel restart'（UpdatePeers 快路径生效：$PRE_T23_RELOAD → $POST_T23_RELOAD）"
else
    fail "T23b UpdatePeers 快路径未触发（log 没有相应行）"
    grep -i "wg\|wireguard\|UpdatePeers" $SB_LOG | tail -5
fi

# ── T24: 添加第二个 peer，allowed_ips 集合变化 → UpdatePeers in-place ──
#
# 历史：旧版 endpoint.UpdatePeers 见到 allowed_ips union 变化直接 reject，
# 上游 cmd_run.go 退回 endpoint recreate。recreate 的 UDP rebind 在快速
# add/remove peer 时撞 "bind: address already in use" 把 endpoint 弄废。
# 现在改成 in-place 调 Device.UpdateRouteAddress 更新 TUN routes，UpdatePeers
# 走 delta IpcSet 全程不重启 endpoint。T24/T24b 保留同 ID 但 PASS 条件翻转：
# 之前是 "看到 fallback recreate"，现在是 "看不到 fallback recreate 且看到
# UpdatePeers 快路径生效"。

info "[T24] 切到 v17（wg-A 加第二个 peer + allowed_ips 集合变化）：in-place UpdatePeers"
PRE_T24_RECREATE=$(grep "UpdatePeers failed, falling back to full recreate" $SB_LOG | wc -l)
PRE_T24_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
cp /etc/sb/v17.json $ACTIVE_CFG
kill -HUP $POST_T23_PID
sleep 2
POST_T24_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T23_PID" = "$POST_T24_PID" ] && kill -0 $POST_T24_PID 2>/dev/null; then
    pass "T24 wg endpoint modify（allowed_ips 变）PID=$POST_T24_PID 不变（hot-reload 路径）"
else
    fail "T24 PID 变了（PRE=$POST_T23_PID, POST=$POST_T24_PID）"
fi
POST_T24_RECREATE=$(grep "UpdatePeers failed, falling back to full recreate" $SB_LOG | wc -l)
POST_T24_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
if [ "$POST_T24_RECREATE" -eq "$PRE_T24_RECREATE" ] && [ "$POST_T24_RELOAD" -gt "$PRE_T24_RELOAD" ]; then
    pass "T24b allowed_ips union 变 → in-place UpdatePeers 成功（recreate $PRE_T24_RECREATE→$POST_T24_RECREATE 不变，updated $PRE_T24_RELOAD→$POST_T24_RELOAD +1）"
else
    fail "T24b in-place UpdatePeers 没生效（recreate $PRE_T24_RECREATE→$POST_T24_RECREATE，updated $PRE_T24_RELOAD→$POST_T24_RELOAD）"
fi

# ── T25: 修改第二个 peer 的 endpoint，allowed_ips 不变 → UpdatePeers ───

info "[T25] 切到 v18（wg-A 第二个 peer port 改 51822→51823）：UpdatePeers 快路径"
PRE_T25_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
cp /etc/sb/v18.json $ACTIVE_CFG
kill -HUP $POST_T24_PID
sleep 1
POST_T25_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T24_PID" = "$POST_T25_PID" ] && kill -0 $POST_T25_PID 2>/dev/null; then
    pass "T25 PID=$POST_T25_PID 不变"
else
    fail "T25 PID 变了（PRE=$POST_T24_PID, POST=$POST_T25_PID）"
fi
POST_T25_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
if [ "$POST_T25_RELOAD" -gt "$PRE_T25_RELOAD" ]; then
    pass "T25b 日志含 'peers updated without tunnel restart'（多 peer 也走 UpdatePeers）"
else
    fail "T25b UpdatePeers 没触发"
fi

# ── T25c: 快速 peer add/remove 振荡（v18→v16→v18，模拟生产 1→0→1 场景）─
#
# 触发动机：2026-06 prod 日志 disconnect-reconnect 3 秒内出现两次 SIGHUP
#   gen=48 peers=0 → gen=49 peers=1
# 旧版本两次都走 fallback recreate，第二次 UDP rebind 撞 EADDRINUSE 把 endpoint 弄废.
# 现在 in-place 走 UpdateRouteAddress, 既不重启 endpoint 也不重 bind，连续多次
# union 变化都应该被吸收掉.
#
# 用 v18→v16 (drop peer2, union shrink 2→1) → v16→v18 (add peer2 back at port
# 51823, union grow 1→2) 在 1 秒内连续两次 SIGHUP. 校验:
#   1. PID 不变（全程没 stop-restart）
#   2. fallback recreate 计数不增（彻底走 in-place 路径）
#   3. peers updated 计数 +2（两次都走 UpdatePeers 快路径）

info "[T25c] 快速 union 振荡：v18→v16→v18 在 1 秒内（模拟生产 disconnect-reconnect）"
PRE_T25C_RECREATE=$(grep "UpdatePeers failed, falling back to full recreate" $SB_LOG | wc -l)
PRE_T25C_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
PRE_T25C_PID=$POST_T25_PID

cp /etc/sb/v16.json $ACTIVE_CFG
kill -HUP $PRE_T25C_PID
sleep 0.5
cp /etc/sb/v18.json $ACTIVE_CFG
kill -HUP $PRE_T25C_PID
sleep 2

POST_T25C_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T25C_PID" = "$POST_T25C_PID" ] && kill -0 $POST_T25C_PID 2>/dev/null; then
    pass "T25c 振荡两次后 PID=$POST_T25C_PID 不变"
else
    fail "T25c PID 变了（PRE=$PRE_T25C_PID, POST=$POST_T25C_PID）—— stop-restart 了，bug 还在"
fi
POST_T25C_RECREATE=$(grep "UpdatePeers failed, falling back to full recreate" $SB_LOG | wc -l)
POST_T25C_RELOAD=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
if [ "$POST_T25C_RECREATE" -eq "$PRE_T25C_RECREATE" ]; then
    pass "T25c-b 快速 union 振荡未触发 fallback recreate（计数 $PRE_T25C_RECREATE 不变）"
else
    fail "T25c-b 振荡触发了 fallback recreate（$PRE_T25C_RECREATE → $POST_T25C_RECREATE）—— EADDRINUSE 风险"
fi
RELOAD_DELTA=$((POST_T25C_RELOAD - PRE_T25C_RELOAD))
if [ "$RELOAD_DELTA" -ge 2 ]; then
    pass "T25c-c 两次 UpdatePeers 都走快路径（updated +$RELOAD_DELTA）"
else
    fail "T25c-c 快路径触发次数不够（updated +$RELOAD_DELTA, 期望 ≥ 2）"
fi

# ── T26: 添加第二个 wg endpoint (wg-B) → endpoint hot-add ─────────────
#
# 数据面：在 v18 状态下先起一个长连接走 wg-A，跨过 v18→v19→v18（T26+T27）reload
# 不断；同时 v19 状态下 curl 走 wg-B 真打通。这是用户在 PR 里要求的核心场景：
#   "老 peer 的流量不断、新 peer 可用"

# T25 之后 wg-A 已经稳了（T24 in-place UpdatePeers 完成、handshake 复用同 key）
# 启动 wg-A 长连接 bigfile 下载（限速 50KB/s ≈ 200s）—— 它要跨越 T26/T27 两次 reload
info "[T26 setup] 起 wg-A 长连接 curl（走 wg-A → server-A:/bigfile，限速 50K）"
WG_LONGCONN_OUT=/tmp/wg-longconn.out
rm -f $WG_LONGCONN_OUT
( curl -s --max-time 30 --limit-rate 50K \
       -x 127.0.0.1:7890 http://10.10.0.1:8080/bigfile \
       -o $WG_LONGCONN_OUT 2> /tmp/wg-curl-longconn.err ) &
WG_LONG_PID=$!
sleep 1.5
WG_BYTES_BEFORE=$(stat -c %s $WG_LONGCONN_OUT 2>/dev/null || echo 0)
info "wg-A 长连接已下载 $WG_BYTES_BEFORE bytes (应该 > 0)"
if [ "$WG_BYTES_BEFORE" = "0" ]; then
    fail "T26 setup 失败：wg-A 长连接没启动，后面 T26d/T27d 无法测"
    cat /tmp/wg-curl-longconn.err
fi

info "[T26] 切到 v19（加 wg-B endpoint）：第二个 endpoint hot-add"
PRE_T26_PID=$POST_T25_PID
cp /etc/sb/v19.json $ACTIVE_CFG
kill -HUP $PRE_T26_PID
sleep 2
POST_T26_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T26_PID" = "$POST_T26_PID" ] && kill -0 $POST_T26_PID 2>/dev/null; then
    pass "T26 第二个 wg endpoint hot-add PID=$POST_T26_PID 不变"
else
    fail "T26 PID 变了（PRE=$PRE_T26_PID, POST=$POST_T26_PID）"
fi
if curl -s --max-time 2 http://127.0.0.1:9091/proxies/wg-B 2>/dev/null | grep -q "WireGuard"; then
    pass "T26b clash-api 能看到新加的 wg-B endpoint"
else
    fail "T26b clash-api 看不到 wg-B"
fi
# wg-A 仍在
if curl -s --max-time 2 http://127.0.0.1:9091/proxies/wg-A 2>/dev/null | grep -q "WireGuard"; then
    pass "T26c wg-A 没受影响仍然存在"
else
    fail "T26c wg-A 居然不见了"
fi

# T26d: 数据面——wg-A 长连接在 v18→v19 reload 期间没断
# 检查方式：reload 后 sleep 1s，看下载字节数仍在增长
WG_BYTES_T26D_1=$(stat -c %s $WG_LONGCONN_OUT 2>/dev/null || echo 0)
sleep 1
WG_BYTES_T26D_2=$(stat -c %s $WG_LONGCONN_OUT 2>/dev/null || echo 0)
if [ "$WG_BYTES_T26D_2" -gt "$WG_BYTES_T26D_1" ]; then
    pass "T26d 数据面：wg-A 长连接在 wg-B hot-add 期间没断（${WG_BYTES_T26D_1}→${WG_BYTES_T26D_2} bytes）"
else
    fail "T26d wg-A 长连接停了（${WG_BYTES_T26D_1}→${WG_BYTES_T26D_2} bytes，应该增长）"
fi

# T26e: 数据面——新加的 wg-B 真打通
RESULT_T26E=$(curl -s --max-time 5 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://10.20.0.1:8080/hello 2>/dev/null)
if [ "$RESULT_T26E" = "200" ]; then
    pass "T26e 数据面：新加的 wg-B 端到端通（curl → wg-B → server-B:10.20.0.1:8080 → 200）"
else
    fail "T26e wg-B 数据面没通（HTTP=$RESULT_T26E）"
fi

# ── T27: 删除 wg-B → endpoint hot-remove ───────────────────────────────

info "[T27] 切回 v18（删 wg-B）：endpoint hot-remove"
cp /etc/sb/v18.json $ACTIVE_CFG
kill -HUP $POST_T26_PID
sleep 1
POST_T27_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T26_PID" = "$POST_T27_PID" ] && kill -0 $POST_T27_PID 2>/dev/null; then
    pass "T27 wg-B hot-remove PID=$POST_T27_PID 不变"
else
    fail "T27 PID 变了（PRE=$POST_T26_PID, POST=$POST_T27_PID）"
fi
if ! curl -s --max-time 2 http://127.0.0.1:9091/proxies/wg-B 2>/dev/null | grep -q "WireGuard"; then
    pass "T27b clash-api 不见 wg-B（hot-remove 生效）"
else
    fail "T27b wg-B 仍可查到"
fi

# T27d: 数据面——wg-A 长连接在 v19→v18 reload 期间没断
WG_BYTES_T27D_1=$(stat -c %s $WG_LONGCONN_OUT 2>/dev/null || echo 0)
sleep 1
WG_BYTES_T27D_2=$(stat -c %s $WG_LONGCONN_OUT 2>/dev/null || echo 0)
if [ "$WG_BYTES_T27D_2" -gt "$WG_BYTES_T27D_1" ]; then
    pass "T27d 数据面：wg-A 长连接在 wg-B hot-remove 期间没断（${WG_BYTES_T27D_1}→${WG_BYTES_T27D_2} bytes）"
else
    fail "T27d wg-A 长连接停了（${WG_BYTES_T27D_1}→${WG_BYTES_T27D_2} bytes）"
fi
# wg-A 长连接收尾——后面 T28 会全量替换 wg-A，长连接必断，所以这里就停掉
kill $WG_LONG_PID 2>/dev/null
wait $WG_LONG_PID 2>/dev/null

# ── T28: modify wg-A 非 peers 字段（mtu）→ wireguardOnlyPeersChanged=false → 直接 Create-replace ──

info "[T28] 切到 v20（wg-A 加 mtu 字段）：非 peers 字段变 → 直接 Endpoint.Create 全量替换"
PRE_T28_UPDATE=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
cp /etc/sb/v20.json $ACTIVE_CFG
kill -HUP $POST_T27_PID
sleep 2
POST_T28_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T27_PID" = "$POST_T28_PID" ] && kill -0 $POST_T28_PID 2>/dev/null; then
    pass "T28 wg-A mtu modify PID=$POST_T28_PID 不变（hot-reload 路径，不是 stop-restart）"
else
    fail "T28 PID 变了（PRE=$POST_T27_PID, POST=$POST_T28_PID）"
fi
POST_T28_UPDATE=$(grep "peers updated without tunnel restart" $SB_LOG | wc -l)
# 非 peers 字段变 → wireguardOnlyPeersChanged 返回 false → 不应该走 UpdatePeers
if [ "$POST_T28_UPDATE" = "$PRE_T28_UPDATE" ]; then
    pass "T28b 非 peers 字段变没触发 UpdatePeers 快路径（正确：走 Endpoint.Create 全量替换）"
else
    fail "T28b 错误触发 UpdatePeers（应该是 fallback）"
fi
if curl -s --max-time 2 http://127.0.0.1:9091/proxies/wg-A 2>/dev/null | grep -q "WireGuard"; then
    pass "T28c modify 后 wg-A 仍在"
else
    fail "T28c wg-A 不见了"
fi

NEW_SB_PID=$POST_T28_PID

# ── T29: route.default_domain_resolver hot-reload（之前要 stop-restart） ──

info "[T29] 切到 v21（加 default_domain_resolver: server=local）：之前是 stop-restart，现在走 hot-reload"
PRE_T29_PID=$NEW_SB_PID
PRE_T29_RELOAD=$(grep "default_domain_resolver reloaded" $SB_LOG | wc -l)
cp /etc/sb/v21.json $ACTIVE_CFG
kill -HUP $PRE_T29_PID
sleep 1
POST_T29_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$PRE_T29_PID" = "$POST_T29_PID" ] && kill -0 $POST_T29_PID 2>/dev/null; then
    pass "T29 default_domain_resolver hot-reload 未触发 stop-restart（PID=$POST_T29_PID 不变）"
else
    fail "T29 PID 变了（PRE=$PRE_T29_PID, POST=$POST_T29_PID）——又回退 stop-restart 了"
fi
POST_T29_RELOAD=$(grep "default_domain_resolver reloaded" $SB_LOG | wc -l)
if [ "$POST_T29_RELOAD" -gt "$PRE_T29_RELOAD" ]; then
    pass "T29b 日志含 'default_domain_resolver reloaded'（$PRE_T29_RELOAD → $POST_T29_RELOAD）"
else
    fail "T29b 日志没找到 ReloadDefaultDomainResolver 标记"
    grep -i "default_domain\|hotreload" $SB_LOG | tail -5
fi
RESULT_T29C=$(curl -s --max-time 3 -o /dev/null -w "%{http_code}" \
    -x 127.0.0.1:7890 http://upstream.local:8080/hello 2>/dev/null)
if [ "$RESULT_T29C" = "200" ]; then
    pass "T29c reload 后老流量正常（HTTP 200）"
else
    fail "T29c reload 后流量异常（HTTP $RESULT_T29C）"
fi

# T29d: reload 回 v20（移除 default_domain_resolver）——nil 化也是热加载
info "[T29d] 切回 v20（删 default_domain_resolver）：nil 化也走 hot-reload"
PRE_T29D_RELOAD=$POST_T29_RELOAD
cp /etc/sb/v20.json $ACTIVE_CFG
kill -HUP $POST_T29_PID
sleep 1
POST_T29D_PID=$(pgrep -f "sing-box-nvpn run" | head -1)
if [ "$POST_T29_PID" = "$POST_T29D_PID" ] && kill -0 $POST_T29D_PID 2>/dev/null; then
    pass "T29d default_domain_resolver 删除走 hot-reload（PID=$POST_T29D_PID 不变）"
else
    fail "T29d PID 变了（PRE=$POST_T29_PID, POST=$POST_T29D_PID）"
fi
POST_T29D_RELOAD=$(grep "default_domain_resolver reloaded" $SB_LOG | wc -l)
if [ "$POST_T29D_RELOAD" -gt "$PRE_T29D_RELOAD" ]; then
    pass "T29e 日志含第二次 reload 标记（$PRE_T29D_RELOAD → $POST_T29D_RELOAD）"
else
    fail "T29e 删除 default_domain_resolver 没触发 reload 日志"
fi

NEW_SB_PID=$POST_T29D_PID

# ── cleanup ────────────────────────────────────────────────────────────────

info "清理..."
kill $LONG_PID 2>/dev/null
kill $WG_LONG_PID 2>/dev/null
kill $NEW_SB_PID 2>/dev/null
kill $CADDY_PID 2>/dev/null
kill $WG_SRV_PID 2>/dev/null
wait 2>/dev/null

echo ""
if [ "$FAILED" = "0" ]; then
    echo -e "${GREEN}========================================${NC}"
    echo -e "${GREEN}  所有测试通过 — hot-reload PoC 验证完成${NC}"
    echo -e "${GREEN}========================================${NC}"
    exit 0
else
    echo -e "${RED}========================================${NC}"
    echo -e "${RED}  有失败用例 — 看上面 ✗ 行${NC}"
    echo -e "${RED}========================================${NC}"
    echo ""
    echo "=== sing-box 日志（末 30 行）==="
    tail -30 $SB_LOG
    exit 1
fi
