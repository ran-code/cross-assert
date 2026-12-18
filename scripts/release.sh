#!/usr/bin/env bash
# 发布打包：按 tag 注入版本号，六平台交叉编译、打包、生成 checksum。
# 用法：./scripts/release.sh v0.1.0
# 前提：CHANGELOG 已有该版本条目；git tag 已打在该提交上；go test 通过。
# 产物：dist/cross-assert_<版本>_<系统>_<架构>.tar.gz（Windows 为 .zip）+ checksums.txt
# 脚本只产出本地文件，不 push、不建 GitHub Release——上传由发布者确认后手动完成。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

log() { printf '[release] %s\n' "$*"; }
die() { printf '[release] 错误：%s\n' "$*" >&2; exit 1; }

VER="${1:-}"
[ -n "$VER" ] || die "用法：$0 vX.Y.Z"
case "$VER" in
  v[0-9]*.[0-9]*.[0-9]*) ;;
  *) die "版本号格式应为 vX.Y.Z（如 v0.1.0），实际：${VER}" ;;
esac

# 工作区必须干净，避免把未提交内容打进发布包
[ -z "$(git status --porcelain 2>/dev/null)" ] || die "工作区不干净，请先提交或暂存改动"
# tag 必须存在且指向当前提交——版本号与代码一一对应
git rev-parse -q --verify "refs/tags/${VER}" >/dev/null || die "tag ${VER} 不存在；先执行 git tag -a ${VER} -m 'release ${VER}'"
# 附注 tag 的 rev-parse 返回标签对象 hash，需 ^{commit} 剥到它指向的提交再比
[ "$(git rev-parse "${VER}^{commit}")" = "$(git rev-parse HEAD)" ] || die "tag ${VER} 不指向当前 HEAD"

log "跑单测与静态检查..."
go test ./... >/dev/null
go vet ./... >/dev/null

DIST="$ROOT/dist"
rm -rf "$DIST"
mkdir -p "$DIST"
STAGE="$DIST/.stage"
trap 'rm -rf "$STAGE"' EXIT

PKG="github.com/ran-code/cross-assert/internal/version.Version"
PLATFORMS="darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64"

log "六平台交叉编译并打包（版本 ${VER}）..."
for pair in $PLATFORMS; do
  os="${pair%%/*}"
  arch="${pair##*/}"
  name="cross-assert_${VER}_${os}_${arch}"
  ext=""
  [ "$os" = "windows" ] && ext=".exe"

  rm -rf "$STAGE"
  mkdir -p "$STAGE"

  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
    go build -trimpath -ldflags "-s -w -X ${PKG}=${VER}" -o "$STAGE/cross-assert${ext}" .
  [ -s "$STAGE/cross-assert${ext}" ] || die "$os/$arch 产物为空"

  cp "$ROOT/README.md" "$ROOT/CHANGELOG.md" "$ROOT/LICENSE" "$ROOT/NOTICE" "$STAGE/"

  if [ "$os" = "windows" ] && command -v zip >/dev/null 2>&1; then
    (cd "$STAGE" && zip -q "$DIST/${name}.zip" "cross-assert${ext}" README.md CHANGELOG.md LICENSE NOTICE)
    artifact="${name}.zip"
  else
    tar -czf "$DIST/${name}.tar.gz" -C "$STAGE" "cross-assert${ext}" README.md CHANGELOG.md LICENSE NOTICE
    artifact="${name}.tar.gz"
  fi
  log "  ✓ $artifact"
done

log "生成 checksums.txt..."
if command -v shasum >/dev/null 2>&1; then
  (cd "$DIST" && shasum -a 256 cross-assert_* > checksums.txt)
elif command -v sha256sum >/dev/null 2>&1; then
  (cd "$DIST" && sha256sum cross-assert_* > checksums.txt)
else
  die "找不到 shasum 或 sha256sum，无法生成 checksum"
fi

log "完成。产物在 $DIST"
log "下一步：核对 CHANGELOG 与 tag 说明一致，再把 dist/ 下所有文件上传到 GitHub Release ${VER}。"
