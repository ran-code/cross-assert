# Store driver 接口约定

本文是对外接口规范：写自定义 driver 只需要看这一份。工具按配置主动调用 driver，拿回统一的 JSON 结果。

## 基本概念

DB、缓存、文件等一切存储统一走 driver。driver 无状态，支持三种动作：

| 动作 | 触发 | 用途 |
|---|---|---|
| `query` | `store` 断言 | 查询存储当前值，供断言比对 |
| `exec` | `sync.exec` | 模拟另一个参与者做写入（上游落库、后台改状态等） |
| `reset` | 全量用例开始前 | 清理数据，只对配了 `reset` 的 store 各调一次 |

driver 有两种形态，**具体用哪种由 `driver` 配置值是否以 `http(s)://` 开头自动识别，不增加配置字段**：

| 形态 | `driver` 配置示例 | 调用方式 | 适用 |
|---|---|---|---|
| 命令行（默认） | `./drivers/tair` | fork 进程，stdin 写请求、stdout 读响应 | 脚本或二进制包装的存储 |
| HTTP | `http://localhost:18081/query` | POST 请求 JSON，读响应 JSON | jar 等不易打包成可执行文件的二方件、已有 HTTP 接口的存储 |

两种形态的请求/响应 JSON 完全相同，工具核心的查询、断言、报告逻辑共用一套，底层只是多一个 client 实现。

**官方集成包与用户覆盖**：官方提供一个命令行 driver 可执行文件，当前内置 `mysql` 和 `redis` 两种，按请求里的 `type` 内部路由，开箱即用。store 配了 `driver` 路径就改用用户自己的可执行文件；配了 `driver: http://...` 就用用户的 HTTP driver（常驻服务，用户自己起停）。覆盖是按 store 粒度的，不需要全局替换机制。其他存储类型可自行按本规范写 driver。

## 连接信息放哪

工具的 `config` 是通用字段表（`host` / `port` / `user` / `password` / `database` + driver 专属字段），工具不理解字段语义、不拼串、不编码，只做 `${ENV}` 替换后原样透传。拼串与特殊字符编码由 driver 按自己的协议做——MySQL 按 MySQL 的规矩，URL 类数据源按 URL 的规矩。

| driver | 连接信息放哪 | `config` |
|---|---|---|
| 官方 driver | 必须放工具配置（`store.config`） | **必填**——加载期校验存在；字段由 driver 解释 |
| 自定义 driver（命令行/HTTP） | 放工具配置或 driver 自身（自己的环境变量/配置文件） | **可选**——放什么字段完全由用户定义 |

密码值有三种形态，工具一视同仁：明文、`${ENV}`（加载期替换，特殊字符原样安全）、密文（用户自己加密，由自己的 driver 解密）。明文只在内存和本次调用里，不落盘、不进报告。

## 请求 / 响应报文

两种形态共用同一套 JSON。以下示例中的注释仅为说明，实际报文不带注释。

**查询（query）**：

```json
// 工具 → driver
{ "action": "query", "type": "mysql",
  "config": { "host": "localhost", "port": 3306, "user": "root",
              "password": "p@ss/w:rd", "database": "order_db" },
  "query": "SELECT status FROM orders WHERE id='ORD-001'" }

// driver → 工具
{ "ok": true, "data": [ { "status": "PAID" } ] }
```

**清理（reset）**：全量测试前，只对配了 `reset` 的 store 各调一次；没配的不调、不清理。工具读取 `reset.file` 的文件内容，与 `reset.run` 原文一起放进报文——传内容不传路径，HTTP 形态 driver 在别的机器也能用。

```json
{ "action": "reset", "type": "mysql", "config": { ... },
  "scripts": ["<reset.file 的文件内容>"],
  "run": "TRUNCATE orders" }

{ "ok": true, "data": { "rows_affected": 12 } }
```

driver 收到 `scripts`（内容列表）+ `run`（内联原文），先 scripts 后 run 按序执行；语法由 driver 定义——SQL 类是 SQL 语句，redis 类是它自己的命令。清理只发给自己的 driver，同类型几个库互不相干，不存在"同一份脚本发给所有库"的跨库事故。清理范围由用户显式声明，工具不推导、不自动收窄。

**写入（exec）**：由 `sync.exec` 触发。

```json
{ "action": "exec", "type": "mysql", "config": { ... },
  "run": "UPDATE tasks SET status='RETRY' WHERE id='T-001'" }

{ "ok": true, "data": { "rows_affected": 1 } }
```

`reset` 只有一个真相源：`store.reset` 字段。每个 store 的清理自己声明、一对一配对，工具不做脚本发现、不做类型推断。

## 调用约定

- `config` / `query` / `scripts` / `run` 由工具从配置或用例原样透传（变量已替换为对应用例的值），工具不理解其语法。
- driver 把结果转成统一 JSON（`data` 为数组或标量），工具用同一套断言逻辑比对。`data` 里的受影响行数等信息只进报告，不做断言。
- HTTP driver 必须**无状态**：每次调用只依据请求与自身进程环境，不依赖调用历史。
- 每次调用受 `driver_timeout_ms` 约束，超时按退出码 2 中断。
- 失败语义：命令行退出码非 0、HTTP 非 2xx 或 JSON 解析失败 → 退出码 2。退出码非 0 / 非 2xx 时仍先解析响应报文，`ok:false` 的 `error` 原文透出，不吞成 "exit status N"。

## 与插件的区别（方向相反，勿混淆）

| | 插件 | 命令行 driver | HTTP driver |
|---|---|---|---|
| 方向 | 被测服务 → 插件 → 工具（工具被动接收） | 工具 → driver → 存储（工具主动调用） | 同左 |
| 进程形态 | 常驻监听 HTTP | 一次性命令行，调完即退 | 常驻 HTTP 服务，用户自己起停 |
| 接口 | 工具无专用接口——监听端口收到的 HTTP 请求即调用 | driver 读 stdin / 写 stdout | driver 提供 POST 接口，收/发同样的 JSON |
| 扩展方式 | 用户自写插件 | 官方包内置常用 + 用户按 store 覆盖路径 | 用户按 store 配 `http://...` |

工具不托管 HTTP driver 进程——它由用户自己起停，工具只发请求。
