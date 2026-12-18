# 被测服务 Demo：订单支付链路

供「核心服务回归测试工具」运行官方示例的被测服务。功能可以薄，但**接口完整、行为确定、上下游真实**——同样的输入永远产生同样的状态流转、同样的日志、同样的存储写入。

## 场景

下单 → 发起支付 → 调支付渠道 → 渠道回调 → 发货 → 查最终态 SHIPPED。渠道侧刻意模拟了两个真实系统里常见的麻烦：要求按约定的报文格式请求（格式不符就拒绝），以及同一订单首次请求超时、重试才成功。

压住的机制：HTTP 接口输入、结构化日志落盘（工具可按 offset 增量读）、MySQL 状态存储、Redis 状态缓存、异步下游调用（超时重试 + 回调）。

## 组件

```
pay-service/    被测服务（:8080）
mock-gateway/   模拟支付渠道（:9091）：第一次请求返回 504，第二次成功并回调
schema.sql      orders 建表 SQL
config.env.example  环境变量样例
log/            pay-service 运行日志落盘位置
```

## 依赖

- Go 1.24+
- MySQL（默认 127.0.0.1:3306）
- Redis（默认 127.0.0.1:6379）

## 启动

```bash
# 1. 建库建表（连接信息按实际环境调整）
mysql -uroot -p -e "CREATE DATABASE IF NOT EXISTS pay_demo DEFAULT CHARACTER SET utf8mb4;"
mysql -uroot -p pay_demo < schema.sql

# 2. 编译
go build -o bin/pay-service ./pay-service
go build -o bin/mock-gateway ./mock-gateway

# 3. 起两个服务（MySQL 密码走环境变量，不写死）
MYSQL_PASSWORD=你的密码 LOG_DIR=$PWD/log ./bin/pay-service &
MOCK_GATEWAY_ADDR=:9091 PAY_CALLBACK_URL=http://127.0.0.1:8080/api/pay/callback ./bin/mock-gateway &
```

事故复现的三个档位由 `PAY_DEMO_ENV` 控制（默认不设 = 正确版，`beta` = 事故版但网络全通，`prod` = 事故版 + 主通道隔离），起服务前 `export` 即可切换；三档的差异与一键复现脚本见主 README 的「亲手体会那次事故」。

## 手动验证链路

```bash
# 下单（amount/channel/traceId 必填）
curl -s -X POST http://127.0.0.1:8080/api/orders \
  -H 'Content-Type: application/json' \
  -d '{"amount": 9900, "channel": "alipay_legacy", "traceId": "TRACE-001"}'
# → {"code":"0","orderId":"ORDER-xxxxxxxx","status":"CREATED",...}

# 发起支付（触发异步下游：第一次 504 重试 → 第二次成功 → 回调 → 发货）
curl -s -X POST http://127.0.0.1:8080/api/pay/pay \
  -H 'Content-Type: application/json' \
  -d '{"orderId": "ORDER-xxxxxxxx"}'

# 立即查（PAYING，retryCount 已 +1）；约 7 秒后查（SHIPPED）
curl -s http://127.0.0.1:8080/api/orders/ORDER-xxxxxxxx
```

数据落点：

| 介质 | 内容 |
| --- | --- |
| MySQL `pay_demo.orders` | 订单状态、retry_count、trace_id |
| Redis | `pay:{orderId}:status`（当前态）、`pay:{orderId}:result`（SUCCESS），TTL 10 分钟 |
| 日志 `log/pay-service.log` | 每步一行：order created / payment started / gateway timeout / gateway success / payment confirmed / order shipped |

## 接口清单

| 接口 | 作用 | 错误返回 |
| --- | --- | --- |
| `POST /api/orders` | 下单 | 400 BAD_JSON / MISSING_FIELD |
| `POST /api/pay/pay` | 发起支付（触发异步链路） | 404 NOT_FOUND / 409 BAD_STATUS |
| `POST /api/orders/{orderId}/cancel` | 取消（仅 CREATED/PAYING 可取消） | 400 BAD_ID / 404 / 409 |
| `GET /api/orders/{orderId}` | 查订单 | 400 BAD_ID / 404 NOT_FOUND |
| `GET /health` | 健康检查 | — |

状态机：`CREATED → PAYING → SHIPPED`；`CREATED/PAYING → CANCELLED`。同一输入永远同一路径，不掷骰子。

## 切下游地址（工具测试时用）

| 环境变量 | 默认 | 说明 |
| --- | --- | --- |
| `PAY_GATEWAY_URL` | `http://127.0.0.1:9091` | 被测服务调渠道的地址。工具测试时指向插件的监听端口，即可用 mock_response 接住渠道请求并核对报文 |
| `PAY_GATEWAY_MODE` | `http` | 渠道形态：`http` = HTTP JSON；`tcp` = 私有文本协议（一行 `PAY\|orderId\|amount\|traceId`，经 gateway-plugin 翻译成 HTTP 发给工具）。tcp 模式时 PAY_GATEWAY_URL 填 host:port |
| `PAY_CALLBACK_URL` | `http://127.0.0.1:8080/api/pay/callback` | 渠道回调被测服务的地址（传给 mock-gateway） |
| `PAY_SERVICE_ADDR` | `:8080` | 被测服务监听地址 |
| `MOCK_GATEWAY_ADDR` | `:9091` | 模拟渠道监听地址 |
| `MYSQL_ADDR` / `MYSQL_USER` / `MYSQL_PASSWORD` / `MYSQL_DATABASE` | 见 config.env.example | MySQL 连接 |
| `REDIS_ADDR` | `127.0.0.1:6379` | Redis 连接 |
| `LOG_DIR` | `./log` | 日志落盘目录 |
