#!/usr/bin/env bash
# 把 README「5 分钟上手」里的 YAML 示例原样抽出来，组装成最小 testproj 实跑。
# 文档示例一旦和代码不一致（字段拼错、断言写错），这个脚本就会红——发布前 CI 必跑。
# 前提：demo 三个服务已在跑（先 ./scripts/run-demo.sh start），MySQL/Redis 就绪。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="$ROOT/.doc-examples"
PROJ="$WORK/testproj"
MYSQL_PASSWORD="${MYSQL_PASSWORD:-123456789}"

log() { printf '[verify-docs] %s\n' "$*"; }
die() { printf '[verify-docs] 错误：%s\n' "$*" >&2; exit 1; }

for p in 8080 3306 6379; do
  if command -v nc >/dev/null 2>&1; then
    nc -z 127.0.0.1 "$p" >/dev/null 2>&1 || die "127.0.0.1:$p 未就绪；先跑 ./scripts/run-demo.sh start"
  fi
done
[ -x "$ROOT/bin/cross-assert" ] || die "工具未编译；先跑 ./scripts/run-demo.sh start"

rm -rf "$WORK"
mkdir -p "$PROJ/pay-service/case" "$PROJ/report"

python3 - "$ROOT/README.md" "$PROJ" <<'PY'
import re, sys, pathlib
readme = pathlib.Path(sys.argv[1]).read_text(encoding="utf-8")
proj = pathlib.Path(sys.argv[2])

def section(start, end):
    s = readme.index(start)
    e = readme.index(end, s)
    return readme[s:e]

def yaml_blocks(text):
    return re.findall(r"```yaml\n(.*?)\n```", text, re.S)

root_cfg = yaml_blocks(section("### 2. 根 config.yaml", "### 3. 服务配置"))
svc_and_case = yaml_blocks(section("### 3. 服务配置 + 第一个用例", "### 响应断言怎么写"))
# 第 3 节共 3 个 yaml 块：服务配置、第一个用例、step 写法的片段说明——只取前两个完整文件。
if len(root_cfg) != 1 or len(svc_and_case) < 2:
    sys.exit(f"抽取失败：root={len(root_cfg)} svc+case={len(svc_and_case)}（README 结构变了？）")

(proj / "config.yaml").write_text(root_cfg[0], encoding="utf-8")
(proj / "pay-service" / "config.yaml").write_text(svc_and_case[0], encoding="utf-8")
(proj / "pay-service" / "case" / "pay-01-basic.yaml").write_text(svc_and_case[1], encoding="utf-8")
# 示例服务配置里 log.path 指向 ../pay-service.log；示例用例没有日志断言，造空文件让它可跑
(proj.parent / "pay-service.log").write_text("", encoding="utf-8")
print("抽取：config.yaml / pay-service/config.yaml / case/pay-01-basic.yaml")
PY

cd "$ROOT"
log "README 示例预校验..."
MYSQL_PASSWORD="$MYSQL_PASSWORD" "$ROOT/bin/cross-assert" check pay-service --root "$PROJ"
log "README 示例执行..."
MYSQL_PASSWORD="$MYSQL_PASSWORD" "$ROOT/bin/cross-assert" run pay-service --root "$PROJ"
log "README 示例通过。报告：$PROJ/report/latest.md"
