#!/usr/bin/env bash
# 手工回归测试：验证被测服务接口行为与预期一致
# 用法：./manual-test.sh [BASE_URL]   默认 http://127.0.0.1:8080
# 前提：pay-service 与 mock-gateway 已启动
set -u
BASE="${1:-http://127.0.0.1:8080}"
PASS=0; FAIL=0
declare -a FAILED_CASES

# 断言函数：assert <名称> <实际> <期望>
assert() {
  local name="$1" actual="$2" expect="$3"
  if [ "$actual" = "$expect" ]; then
    PASS=$((PASS+1)); echo "PASS  $name"
  else
    FAIL=$((FAIL+1)); FAILED_CASES+=("$name")
    echo "FAIL  $name"
    echo "        期望: $expect"
    echo "        实际: $actual"
  fi
}

# 辅助：取 JSON 字段
jget() { python3 -c "import sys,json;d=json.load(sys.stdin);print(d.get('$1',''))" 2>/dev/null; }

echo "=== 接口手工回归测试（BASE=${BASE}）==="
echo

# ---------- 1. 健康检查 ----------
R=$(curl -s -w "|%{http_code}" "$BASE/health")
assert "1.1 health 返回体" "$(echo "$R" | cut -d'|' -f1)" '{"status":"UP"}'
assert "1.2 health 状态码" "${R##*|}" "200"

# ---------- 2. 下单接口 ----------
echo
# 2.1 正常下单
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders" -H 'Content-Type: application/json' \
  -d '{"amount": 9900, "channel": "alipay_legacy", "traceId": "TRACE-MANUAL-001"}')
BODY="${R%%|*}"; CODE="${R##*|}"
assert "2.1 下单状态码" "$CODE" "200"
assert "2.1 下单 code" "$(echo "$BODY" | jget code)" "0"
assert "2.1 下单初始状态" "$(echo "$BODY" | jget status)" "CREATED"
assert "2.1 下单回显 amount" "$(echo "$BODY" | jget amount)" "9900"
assert "2.1 下单回显 channel" "$(echo "$BODY" | jget channel)" "alipay_legacy"
assert "2.1 下单回显 traceId" "$(echo "$BODY" | jget traceId)" "TRACE-MANUAL-001"
assert "2.1 orderId 格式" "$(echo "$BODY" | jget orderId | grep -cE '^ORDER-[0-9]{8}$')" "1"
OID_A=$(echo "$BODY" | jget orderId)

# 2.2 缺字段
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders" -H 'Content-Type: application/json' -d '{"amount": 100}')
assert "2.2 下单缺字段 code" "$(echo "${R%%|*}" | jget code)" "MISSING_FIELD"
assert "2.2 下单缺字段状态码" "${R##*|}" "400"

# 2.3 非法 JSON
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders" -H 'Content-Type: application/json' -d 'not-json')
assert "2.3 下单非法 JSON code" "$(echo "${R%%|*}" | jget code)" "BAD_JSON"
assert "2.3 下单非法 JSON 状态码" "${R##*|}" "400"

# 2.4 amount 非法
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders" -H 'Content-Type: application/json' \
  -d '{"amount": 0, "channel": "alipay_legacy", "traceId": "TRACE-MANUAL-002"}')
assert "2.4 amount=0 code" "$(echo "${R%%|*}" | jget code)" "MISSING_FIELD"

# ---------- 3. 查询接口 ----------
echo
# 3.1 查刚建的订单
R=$(curl -s -w "|%{http_code}" "$BASE/api/orders/$OID_A")
assert "3.1 查询状态码" "${R##*|}" "200"
assert "3.1 查询初始状态" "$(echo "${R%%|*}" | jget status)" "CREATED"

# 3.2 ID 格式非法
R=$(curl -s -w "|%{http_code}" "$BASE/api/orders/not-an-id")
assert "3.2 查询非法 ID code" "$(echo "${R%%|*}" | jget code)" "BAD_ID"
assert "3.2 查询非法 ID 状态码" "${R##*|}" "400"

# 3.3 不存在的订单
R=$(curl -s -w "|%{http_code}" "$BASE/api/orders/ORDER-99999999")
assert "3.3 查询不存在订单 code" "$(echo "${R%%|*}" | jget code)" "NOT_FOUND"
assert "3.3 查询不存在订单状态码" "${R##*|}" "404"

# ---------- 4. 支付与异步链路（重试 + 回调 + 发货）----------
echo
# 4.1 发起支付
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/pay/pay" -H 'Content-Type: application/json' -d "{\"orderId\": \"$OID_A\"}")
assert "4.1 支付状态码" "${R##*|}" "200"
assert "4.1 支付 code" "$(echo "${R%%|*}" | jget code)" "0"
assert "4.1 支付返回状态" "$(echo "${R%%|*}" | jget status)" "PAYING"

# 4.2 立即查询：应 PAYING 且第一次渠道调用已超时（retryCount>=1）
R=$(curl -s "$BASE/api/orders/$OID_A")
assert "4.2 支付后立即查状态" "$(echo "$R" | jget status)" "PAYING"
RETRY=$(echo "$R" | jget retryCount)
if [ "$RETRY" -ge 1 ] 2>/dev/null; then
  PASS=$((PASS+1)); echo "PASS  4.2 首次渠道调用超时已计入（retryCount=${RETRY}）"
else
  FAIL=$((FAIL+1)); FAILED_CASES+=("4.2 首次渠道超时重试")
  echo "FAIL  4.2 首次渠道调用超时未计入（retryCount=${RETRY}，期望>=1）"
fi

# 4.3 等异步链路走完（渠道第二次成功 + 回调 + 发货）
sleep 7
R=$(curl -s "$BASE/api/orders/$OID_A")
assert "4.3 最终态 SHIPPED" "$(echo "$R" | jget status)" "SHIPPED"
assert "4.3 retryCount 仍为首次值" "$(echo "$R" | jget retryCount)" "$RETRY"

# 4.4 重复支付
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/pay/pay" -H 'Content-Type: application/json' -d "{\"orderId\": \"$OID_A\"}")
assert "4.4 重复支付 code" "$(echo "${R%%|*}" | jget code)" "BAD_STATUS"
assert "4.4 重复支付状态码" "${R##*|}" "409"

# 4.5 支付不存在的订单
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/pay/pay" -H 'Content-Type: application/json' -d '{"orderId": "ORDER-99999999"}')
assert "4.5 支付不存在订单 code" "$(echo "${R%%|*}" | jget code)" "NOT_FOUND"
assert "4.5 支付不存在订单状态码" "${R##*|}" "404"

# 4.6 支付缺 orderId
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/pay/pay" -H 'Content-Type: application/json' -d '{}')
assert "4.6 支付缺 orderId code" "$(echo "${R%%|*}" | jget code)" "MISSING_FIELD"

# ---------- 5. 取消接口 ----------
echo
# 5.1 正常下单并取消
R=$(curl -s -X POST "$BASE/api/orders" -H 'Content-Type: application/json' \
  -d '{"amount": 100, "channel": "alipay_legacy", "traceId": "TRACE-MANUAL-003"}')
OID_B=$(echo "$R" | jget orderId)
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders/$OID_B/cancel")
assert "5.1 取消 CREATED 订单状态码" "${R##*|}" "200"
assert "5.1 取消 code" "$(echo "${R%%|*}" | jget code)" "0"

# 5.2 查询确认 CANCELLED
R=$(curl -s "$BASE/api/orders/$OID_B")
assert "5.2 取消后查询状态" "$(echo "$R" | jget status)" "CANCELLED"

# 5.3 重复取消
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders/$OID_B/cancel")
assert "5.3 重复取消 code" "$(echo "${R%%|*}" | jget code)" "BAD_STATUS"
assert "5.3 重复取消状态码" "${R##*|}" "409"

# 5.4 支付已取消订单
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/pay/pay" -H 'Content-Type: application/json' -d "{\"orderId\": \"$OID_B\"}")
assert "5.4 支付已取消订单 code" "$(echo "${R%%|*}" | jget code)" "BAD_STATUS"
assert "5.4 支付已取消订单状态码" "${R##*|}" "409"

# 5.5 取消已完成订单（SHIPPED 不可取消）
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders/$OID_A/cancel")
assert "5.5 取消 SHIPPED 订单 code" "$(echo "${R%%|*}" | jget code)" "BAD_STATUS"
assert "5.5 取消 SHIPPED 订单状态码" "${R##*|}" "409"

# 5.6 取消非法 ID
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders/bad-id/cancel")
assert "5.6 取消非法 ID code" "$(echo "${R%%|*}" | jget code)" "BAD_ID"
assert "5.6 取消非法 ID 状态码" "${R##*|}" "400"

# 5.7 取消不存在的订单
R=$(curl -s -w "|%{http_code}" -X POST "$BASE/api/orders/ORDER-99999999/cancel")
assert "5.7 取消不存在订单 code" "$(echo "${R%%|*}" | jget code)" "NOT_FOUND"

# ---------- 6. 存储落点核对 ----------
echo
echo "--- 6. 存储落点（MySQL / Redis / 日志）---"
if [ -n "${MYSQL_PWD:-}" ] || [ -f "$HOME/.my_default.cnf" ]; then true; fi
MYSQL_BIN=$(command -v mysql || true)
if [ -n "$MYSQL_BIN" ] && [ -n "${MYSQL_PASSWORD:-}" ]; then
  ST=$(MYSQL_PWD="$MYSQL_PASSWORD" mysql -uroot -h127.0.0.1 pay_demo -N -e "SELECT status FROM orders WHERE order_id='$OID_A';" 2>/dev/null)
  assert "6.1 MySQL 最终态" "$ST" "SHIPPED"
  RC=$(MYSQL_PWD="$MYSQL_PASSWORD" mysql -uroot -h127.0.0.1 pay_demo -N -e "SELECT retry_count FROM orders WHERE order_id='$OID_A';" 2>/dev/null)
  assert "6.1 MySQL retry_count" "$RC" "$RETRY"
else
  echo "SKIP  6.x MySQL 核对（未设 MYSQL_PASSWORD 环境变量）"
fi
if command -v redis-cli >/dev/null 2>&1; then
  ST=$(redis-cli -h 127.0.0.1 -p 6379 GET "pay:$OID_B:status" 2>/dev/null)
  assert "6.2 Redis 取消订单状态" "$ST" "CANCELLED"
  RS=$(redis-cli -h 127.0.0.1 -p 6379 GET "pay:$OID_A:result" 2>/dev/null)
  assert "6.3 Redis 完成订单 result" "$RS" "SUCCESS"
else
  echo "SKIP  6.x Redis 核对（无 redis-cli）"
fi

# 日志核对（从脚本位置向上找 log/pay-service.log）
LOG=""
for cand in "$PWD/log/pay-service.log" "$(dirname "$0")/log/pay-service.log" "$(dirname "$0")/../log/pay-service.log"; do
  [ -f "$cand" ] && LOG="$cand" && break
done
if [ -n "$LOG" ] && [ -f "$LOG" ]; then
  N=$(grep -c "gateway timeout orderId=$OID_A" "$LOG")
  assert "6.4 日志含渠道超时记录" "$N" "1"
  N=$(grep -c "order shipped orderId=$OID_A" "$LOG")
  assert "6.5 日志含发货记录" "$N" "1"
  N=$(grep -c "order cancelled orderId=$OID_B" "$LOG")
  assert "6.6 日志含取消记录" "$N" "1"
else
  echo "SKIP  6.x 日志核对（未找到 pay-service.log）"
fi

# ---------- 汇总 ----------
echo
echo "=============================================="
echo "结果：PASS=$PASS FAIL=$FAIL"
if [ "$FAIL" -gt 0 ]; then
  echo "失败用例："
  for c in "${FAILED_CASES[@]}"; do echo "  - $c"; done
  exit 1
fi
echo "全部通过"
