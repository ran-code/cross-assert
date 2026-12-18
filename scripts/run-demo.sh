#!/usr/bin/env bash
# 一键起停 demo 被测服务 + 跑官方全量用例。
# 用法：./scripts/run-demo.sh start | verify | stop | all
#   start  起 MySQL/Redis（本机没有则用 Docker）、编译 demo 与工具、起三个进程
#   verify check + 全量 run，打印报告路径
#   stop   停掉本脚本起的进程（不动你已有的 MySQL/Redis）
#   all    start + verify + stop（发布前 CI 用这个）
# 设计：进程 PID 记在 demo/bin/*.pid；只停自己起的，不误杀别人的服务。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEMO="$ROOT/demo"
BIN="$DEMO/bin"
PIDDIR="$DEMO/bin"
MYSQL_PASSWORD="${MYSQL_PASSWORD:-123456789}"
MYSQL_PORT="${MYSQL_PORT:-3306}"
REDIS_PORT="${REDIS_PORT:-6379}"
DOWNSTREAM_PORT=19090
SERVICE_PORT=8080
GATEWAY_PORT=9091

log() { printf '[run-demo] %s\n' "$*"; }
die() { printf '[run-demo] 错误：%s\n' "$*" >&2; exit 1; }

port_open() {
  local p="$1"
  if command -v nc >/dev/null 2>&1; then
    nc -z 127.0.0.1 "$p" >/dev/null 2>&1
  else
    (echo >/dev/tcp/127.0.0.1/"$p") >/dev/null 2>&1
  fi
}

wait_port() {
  local p="$1" name="$2" i
  for i in $(seq 1 30); do
    if port_open "$p"; then return 0; fi
    sleep 1
  done
  die "等待 ${name}（127.0.0.1:${p}）超时"
}

ensure_mysql() {
  if port_open "$MYSQL_PORT"; then
    log "MySQL 已在 127.0.0.1:${MYSQL_PORT}（复用，不停它）"
    local cli
    cli="$(command -v mysql || true)"
    if [ -n "$cli" ]; then
      "$cli" -h127.0.0.1 -uroot -p"$MYSQL_PASSWORD" < "$DEMO/schema.sql" >/dev/null 2>&1 || \
        die "建库建表失败：检查 MySQL 密码（当前 ${MYSQL_PASSWORD}）"
    else
      log "本机没有 mysql 客户端，跳过建表——请确认 pay_demo.orders 已存在"
    fi
    return
  fi
  command -v docker >/dev/null 2>&1 || die "MySQL 未起且没有 Docker；请起 MySQL 或安装 Docker"
  log "用 Docker 起 MySQL 8.0..."
  docker rm -f cross-assert-mysql >/dev/null 2>&1 || true
  docker run -d --name cross-assert-mysql \
    -p "$MYSQL_PORT:3306" -e "MYSQL_ROOT_PASSWORD=$MYSQL_PASSWORD" \
    mysql:8.0 >/dev/null
  wait_port "$MYSQL_PORT" MySQL
  log "等 MySQL 初始化并建表..."
  for i in $(seq 1 30); do
    if docker exec cross-assert-mysql mysqladmin -uroot -p"$MYSQL_PASSWORD" ping >/dev/null 2>&1; then
      docker exec -i cross-assert-mysql mysql -uroot -p"$MYSQL_PASSWORD" < "$DEMO/schema.sql" >/dev/null 2>&1 && return 0
    fi
    sleep 2
  done
  die "MySQL 建表失败，请查看 docker logs cross-assert-mysql"
}

ensure_redis() {
  if port_open "$REDIS_PORT"; then
    log "Redis 已在 127.0.0.1:${REDIS_PORT}（复用，不停它）"
    return
  fi
  command -v docker >/dev/null 2>&1 || die "Redis 未起且没有 Docker；请起 Redis 或安装 Docker"
  log "用 Docker 起 Redis 7..."
  docker rm -f cross-assert-redis >/dev/null 2>&1 || true
  docker run -d --name cross-assert-redis -p "$REDIS_PORT:6379" redis:7-alpine >/dev/null
  wait_port "$REDIS_PORT" Redis
}

build_all() {
  log "编译工具与四个 demo 程序..."
  (cd "$ROOT" && go build -o "$ROOT/bin/cross-assert" .)
  (cd "$DEMO" && \
    go build -o "$BIN/pay-service" ./pay-service && \
    go build -o "$BIN/mock-gateway" ./mock-gateway && \
    go build -o "$BIN/gateway-plugin" ./gateway-plugin && \
    go build -o "$BIN/file-driver" ./file-driver)
}

start_proc() {
  local name="$1"; shift
  local logfile="$DEMO/log/${name}.stdout.log"
  mkdir -p "$DEMO/log"
  ("$@" >"$logfile" 2>&1 & echo $! > "$PIDDIR/${name}.pid")
  log "起 ${name}（pid $(cat "$PIDDIR/${name}.pid")，日志 ${logfile}）"
}

start() {
  ensure_mysql
  ensure_redis
  build_all
  start_proc pay-service env \
    MYSQL_PASSWORD="$MYSQL_PASSWORD" LOG_DIR="$DEMO/log" \
    PAY_GATEWAY_MODE=tcp PAY_GATEWAY_URL="127.0.0.1:$DOWNSTREAM_PORT" \
    "$BIN/pay-service"
  start_proc mock-gateway env \
    MOCK_GATEWAY_ADDR=":$GATEWAY_PORT" \
    PAY_CALLBACK_URL="http://127.0.0.1:$SERVICE_PORT/api/pay/callback" \
    "$BIN/mock-gateway"
  start_proc gateway-plugin env "$BIN/gateway-plugin"
  wait_port "$SERVICE_PORT" pay-service
  wait_port "$GATEWAY_PORT" mock-gateway
  wait_port "$DOWNSTREAM_PORT" gateway-plugin
  log "三个服务就绪"
}

verify() {
  cd "$ROOT"
  log "预校验..."
  MYSQL_PASSWORD="$MYSQL_PASSWORD" "$ROOT/bin/cross-assert" check pay-service --root testproj
  log "全量回归..."
  MYSQL_PASSWORD="$MYSQL_PASSWORD" "$ROOT/bin/cross-assert" run pay-service --root testproj
  log "完成。报告：$ROOT/testproj/report/latest.md（JSON：latest.json）"
}

stop() {
  local name pid
  for name in gateway-plugin mock-gateway pay-service; do
    if [ -f "$PIDDIR/${name}.pid" ]; then
      pid="$(cat "$PIDDIR/${name}.pid")"
      if kill -0 "$pid" 2>/dev/null; then
        kill "$pid" && log "停 ${name}（pid ${pid}）"
      fi
      rm -f "$PIDDIR/${name}.pid"
    fi
  done
}

case "${1:-all}" in
  start)  start ;;
  verify) verify ;;
  stop)   stop ;;
  all)    trap stop EXIT; start; verify
          [ -f "$ROOT/scripts/verify-docs.sh" ] && { log "README 示例实跑..."; "$ROOT/scripts/verify-docs.sh"; } ;;
  *)      die "用法：$0 start|verify|stop|all" ;;
esac
