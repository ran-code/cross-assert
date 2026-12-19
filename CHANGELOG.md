# 变更日志

本文件记录 cross-assert 的发布版本。格式遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，版本号遵循[语义化版本](https://semver.org/lang/zh-CN/)。

## [v0.1.1] - 2026-12-19

### 修复

- `go install github.com/ran-code/cross-assert@vX.Y.Z` 装出的二进制此前版本号显示 `dev`：现在从 Go 构建信息自动读取模块版本。三种来源的优先级不变——发布包 ldflags 注入最优先；本地源码构建（`go build`）仍显示 `dev`。
- v0.1.0 说明：该版本发布后重打过 tag，模块代理缓存的 v0.1.0 内容与 tag 指向不一致（Go 模块代理对版本内容永久缓存）。装 `@v0.1.0` 若显示 `dev` 即为缓存旧内容，请升级到 v0.1.1。

## [v0.1.0] - 2026-12-19

首个发布版本。CLI 主体、driver 机制、文档与示例、CI 样例均在本版本内。

### 新增

- **核心子命令两条**：`check [服务名]` 只做配置与用例静态校验（不连库、不执行，退出码 2 表示用例或环境问题）；`run [服务名] [用例 id...]` 执行回归，支持指定用例子集重跑并自动带入前置依赖。服务名可省略：项目里只有一个服务时自动识别；多个服务时必须指名（不静默挑第一个，避免跑错对象）。另有 `version` 查版本与内部 `driver` 入口。
- **三原语用例**：`sync`（发业务请求并从响应提取变量）、`async`（接收下游调用、按用例应答，支持匹配与重试）、`assert`（核对存储与日志）。用例用 YAML 声明，被测服务无需改造。
- **四源交叉验证**：每一步执行时核对接口响应、服务日志、下游调用、存储状态四类可观测面，不符即报。
- **退出码约定**：0 全部通过 / 1 被测服务问题 / 2 工具或环境问题，便于 CI 门禁与本地排查共用一套判定。
- **报告**：每次运行在 `report/` 落盘 Markdown 与 JSON 双格式，`latest.md` / `latest.json` 固定指向最新；包含工具版本、结论、环境（连接信息中键名为 `password` 的值打码）、每步请求响应全文、断言逐项、下游调用与失败现场快照。
- **driver 机制**：内置 `mysql`、`redis` 两种官方 driver（随工具分发，无需单独部署）；支持命令行与 HTTP 两种形态的自定义 driver，接口规范见 `docs/Driver接口约定.md`。store 的 `config` 为自由 map，支持 `${ENV}` 环境变量替换，加载期校验必填项与引用关系。
- **版本查询**：`cross-assert version`（或 `-v` / `--version`）打印版本号；源码构建默认 `dev`，发布包由构建流程注入 tag。
- **可运行示例**：`testproj/` 官方用例集（5 条正向 + 1 组负向样本）、`demo/` 被测服务与模拟渠道，`scripts/run-demo.sh` 一键起停与全量验证，`scripts/verify-docs.sh` 保证 README 示例与实现一致。
- **CI 门禁样例**：`ci/` 下 GitHub Actions、GitLab CI、Jenkins 三份配置样例；`.github/workflows/selfcheck.yml` 保护本项目自身的单测、六平台编译与示例实跑。
- **文档**：`README.md`（安装、上手、用例写法、占位符、常见错误、已知限制）、`demo/README.md`、`docs/Driver接口约定.md`。

### 边界

本版本只覆盖命令行工具及其配套内容。工具保证"测试数据可信前提下功能行为无误"，不保证性能、并发、安全；官方内置 driver 仅 mysql 与 redis。详见 README「定位与边界」与「已知限制」。

[v0.1.0]: https://github.com/ran-code/cross-assert/releases/tag/v0.1.0
