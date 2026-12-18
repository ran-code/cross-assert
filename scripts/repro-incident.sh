#!/usr/bin/env bash
# 事故复现：手工切换 beta / prod，体会 cross-assert 的作用。
#
# 背景：一次新需求把下发请求里本该留空的 route 字段填成了 primary。
#   - beta（测试环境，网络全通）：同样填错也支付成功，页面看不出问题；
#   - prod（生产环境，主通道隔离）：填错导致主通道连不通，支付失败；
#   - cross-assert（在 beta 档）：接住下游请求核对参数，当场发现 route 不符。
#
# 用法：
#   ./scripts/repro-incident.sh beta     起 beta 档，手工跑一笔，看"测试看不出"
#   ./scripts/repro-incident.sh prod     起 prod 档，手工跑一笔，看"上线才炸"
#   ./scripts/repro-incident.sh tool     起 beta 档 + 工具，自动演示工具当场拦住
#   ./scripts/repro-incident.sh stop     停掉本脚本起的进程
#
# 每档用独立端口（服务 8081 / 模拟支付 9092 / 工具 18081），不影响官方 demo 的 8080/9091/18080。
# 前提：MySQL/Redis 已就绪（先跑过 ./scripts/run-demo.sh start，或本机已起）。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEMO="$ROOT/demo"
BIN="$DEMO/bin"
PIDDIR="$BIN"
MYSQL_PASSWORD="${MYSQL_PASSWORD:-123456789}"
SERVICE_PORT=8081
GATEWAY_PORT=9092

log() { printf '[repro] %s\n' "$*"; }
die() { printf '[repro] 错误：%s\n' "$*" >&2; exit 1; }

port_open() {
  local p="$1"
  if command -v nc >/dev/null 2>&1; then
    nc -z 127.0.0.1 "$p" >/dev/null 2>&1
  else
    (echo >/dev/tcp/127.0.0.1/"$p") >/dev/null 2>&1
  fi
}

deps_ready() {
  for p in 3306 6379; do
    port_open "$p" || die "依赖未就绪：127.0.0.1:$p 未起。先跑 ./scripts/run-demo.sh start 起 MySQL/Redis"
  done
}

build() {
  log "编译 pay-service / mock-gateway / 工具..."
  (cd "$DEMO" && \
    go build -o "$BIN/pay-service" ./pay-service && \
    go build -o "$BIN/mock-gateway" ./mock-gateway)
  (cd "$ROOT" && go build -o "$BIN/cross-assert" .)
}

start_proc() {
  local name="$1"; shift
  local logfile="$DEMO/log/repro-${name}.stdout.log"
  mkdir -p "$DEMO/log"
  ("$@" >"$logfile" 2>&1 & echo $! > "$PIDDIR/repro-${name}.pid")
  log "起 ${name}（pid $(cat "$PIDDIR/repro-${name}.pid")）"
}

# 起被测服务 + 模拟支付服务，env 为 beta 或 prod
start_env() {
  local env="$1"
  deps_ready
  build
  stop >/dev/null 2>&1 || true
  start_proc pay-service env \
    MYSQL_PASSWORD="$MYSQL_PASSWORD" LOG_DIR="$DEMO/log" \
    PAY_DEMO_ENV="$env" PAY_GATEWAY_MODE=http \
    PAY_SERVICE_ADDR=":$SERVICE_PORT" \
    PAY_GATEWAY_URL="http://127.0.0.1:$GATEWAY_PORT" \
    PAY_CALLBACK_URL="http://127.0.0.1:$SERVICE_PORT/api/pay/callback" \
    "$BIN/pay-service"
  start_proc mock-gateway env \
    MOCK_GATEWAY_ADDR=":$GATEWAY_PORT" PAY_DEMO_ENV="$env" \
    PAY_CALLBACK_URL="http://127.0.0.1:$SERVICE_PORT/api/pay/callback" \
    "$BIN/mock-gateway"
  for i in $(seq 1 20); do
    if port_open "$SERVICE_PORT" && port_open "$GATEWAY_PORT"; then
      log "${env} 档就绪（服务 :${SERVICE_PORT} / 模拟支付 :${GATEWAY_PORT}）"
      return 0
    fi
    sleep 1
  done
  die "服务启动超时，查看 $DEMO/log/repro-*.stdout.log"
}

# 手工跑一笔支付：下单 → 发起支付 → 查最终态
run_one_payment() {
  local tag="$1"
  local resp oid trace
  trace="REPRO-$tag-$(date +%s)"
  resp="$(curl -s -X POST "http://127.0.0.1:$SERVICE_PORT/api/orders" \
    -H 'Content-Type: application/json' \
    -d "{\"amount\":9900,\"channel\":\"alipay_legacy\",\"traceId\":\"$trace\"}")"
  oid="$(printf '%s' "$resp" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("orderId",""))')"
  [ -n "$oid" ] || die "下单失败：$resp"
  curl -s -X POST "http://127.0.0.1:$SERVICE_PORT/api/pay/pay" \
    -H 'Content-Type: application/json' -d "{\"orderId\":\"$oid\"}" >/dev/null
  sleep 2
  log "订单 $oid 结果：$(curl -s "http://127.0.0.1:$SERVICE_PORT/api/orders/$oid")"
}

cmd_beta() {
  start_env beta
  log "beta（测试环境，网络全通）：跑一笔，route 填错也照常成功——人工看页面发现不了"
  run_one_payment beta
  log "服务保持运行，可手工再跑：curl -s http://127.0.0.1:$SERVICE_PORT/api/orders/<orderId>"
  log "看完执行 ./scripts/repro-incident.sh stop"
}

cmd_prod() {
  start_env prod
  log "prod（生产环境，主通道隔离）：跑一笔，同样的 route 填错导致支付失败——上线才暴露"
  run_one_payment prod
  log "服务保持运行；看完执行 ./scripts/repro-incident.sh stop"
}

cmd_tool() {
  deps_ready
  build
  stop >/dev/null 2>&1 || true
  start_proc pay-service env \
    MYSQL_PASSWORD="$MYSQL_PASSWORD" LOG_DIR="$DEMO/log" \
    PAY_DEMO_ENV=beta PAY_GATEWAY_MODE=http \
    PAY_SERVICE_ADDR=":$SERVICE_PORT" \
    PAY_GATEWAY_URL="http://127.0.0.1:18081" \
    PAY_CALLBACK_URL="http://127.0.0.1:$SERVICE_PORT/api/pay/callback" \
    "$BIN/pay-service"
  for i in $(seq 1 20); do
    port_open "$SERVICE_PORT" && break
    sleep 1
  done
  port_open "$SERVICE_PORT" || die "服务启动超时"

  log "工具在 beta 档核对下游参数（route 应为空）..."
  local out rc
  out="$ROOT/incident/report/repro-run.log"
  set +e
  MYSQL_PASSWORD="$MYSQL_PASSWORD" "$BIN/cross-assert" run pay-service --root "$ROOT/incident" 2>&1 | tee "$out"
  rc=${PIPESTATUS[0]}
  set -e
  echo ""
  # 不能只看退出码：连不上被测服务也是退出码 1（假阳性）。必须命中 route 参数不符才算拦住。
  if [ "$rc" -eq 1 ] && grep -q 'route.*期望.*实际' "$out"; then
    log "工具在 beta 档拦住了这个人工看不出的缺陷：下游 route 参数不符——符合预期"
    log "报告：$ROOT/incident/report/latest.md"
  else
    die "工具退出码 $rc，但未命中 route 参数不符（可能服务没起来或端口不对）。查看上方输出与 $DEMO/log/repro-pay-service.stdout.log"
  fi
  log "执行 ./scripts/repro-incident.sh stop 收尾"
}

stop() {
  local name pid
  for name in mock-gateway pay-service; do
    local f="$PIDDIR/repro-${name}.pid"
    if [ -f "$f" ]; then
      pid="$(cat "$f")"
      if kill -0 "$pid" 2>/dev/null; then
        kill "$pid" && log "停 repro-${name}（pid $pid）"
      fi
      rm -f "$f"
    fi
  done
}

case "${1:-}" in
  beta)  cmd_beta ;;
  prod)  cmd_prod ;;
  tool)  cmd_tool ;;
  stop)  stop ;;
  *)     printf '用法：$0 beta|prod|tool|stop\n' >&2; exit 2 ;;
esac
