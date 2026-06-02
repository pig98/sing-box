#!/bin/bash
# nvpn-hotreload entrypoint
# MODE 环境变量决定跑哪个脚本：
#   MODE=test   — 默认，跑功能/回归测试套件 (run-test.sh)
#   MODE=stress — 跑高并发 + 高频 SIGHUP 压力测试 (run-stress.sh)
#   MODE=both   — 先跑 test，再跑 stress
set -u
MODE=${MODE:-test}
case "$MODE" in
    test)
        exec /usr/local/bin/run-test.sh
        ;;
    stress)
        exec /usr/local/bin/run-stress.sh
        ;;
    both)
        /usr/local/bin/run-test.sh || exit $?
        echo ""
        echo "============================================="
        echo "  test suite 通过 — 进入 stress 模式"
        echo "============================================="
        echo ""
        exec /usr/local/bin/run-stress.sh
        ;;
    *)
        echo "unknown MODE=$MODE (expected: test | stress | both)" >&2
        exit 2
        ;;
esac
