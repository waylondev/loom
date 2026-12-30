#!/bin/sh
# loom 安装脚本：下载一个平台包 → 校验 sha256 → 把宿主放进 PATH、插件放进 $LOOM_HOME/plugins。
#
# 用法（最常见的一条）：
#   curl -fsSL https://raw.githubusercontent.com/waylondev/loom/main/install.sh | sh
#   curl -fsSL … | sh -s -- --version 0.7.0 --dir /usr/local/bin
#
# 也支持离线/本地包（CI 就是这么验的，不碰网络）：
#   sh install.sh --from dist/release/loom-0.7.0-linux-amd64.tar.gz
#
# 设计取舍（少一个猜测就少一个坑）：
#   - **不 curl | sh 静默改 PATH**：只把二进制放好，最后把"需要加哪一行"打印出来，让人自己决定。
#   - **校验 sha256 才解包**：拿到的包要么与发布清单一致，要么直接失败；不做"解不开就跳过校验"。
#   - **不覆盖已有插件**？反过来：同一版本重复安装是幂等的，直接覆盖（插件名就是身份）。
#   - **不碰 config.yaml**：安装不该改用户的实例声明；`loom init` 只在完全没有配置时提示一下。
set -eu

VERSION="${LOOM_VERSION:-}"
BIN_DIR="${LOOM_BIN_DIR:-}"
LOOM_HOME_DIR="${LOOM_HOME:-$HOME/.loom}"
FROM=""
REPO="waylondev/loom"

while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="${2:-}"; shift 2 ;;
    --dir) BIN_DIR="${2:-}"; shift 2 ;;
    --loom-home) LOOM_HOME_DIR="${2:-}"; shift 2 ;;
    --from) FROM="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,20p' "$0"; exit 0 ;;
    *) echo "未知参数：$1（--version / --dir / --loom-home / --from）" >&2; exit 2 ;;
  esac
done

os="$(uname -s)"; arch="$(uname -m)"
case "$os" in
  Linux) goos=linux ;;
  Darwin) goos=darwin ;;
  MINGW*|MSYS*|CYGWIN*) goos=windows ;;
  *) echo "不支持的平台：$os（可加 --from 用本地包）" >&2; exit 1 ;;
esac
case "$arch" in
  x86_64|amd64) goarch=amd64 ;;
  aarch64|arm64) goarch=arm64 ;;
  *) echo "不支持的架构：$arch（可加 --from 用本地包）" >&2; exit 1 ;;
esac
[ "$goos" = windows ] && exe=".exe" || exe=""

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

tarball=""
sums=""
if [ -n "$FROM" ]; then
  tarball="$FROM"
  [ -f "$tarball" ] || { echo "本地包不存在：$tarball" >&2; exit 1; }
  # 同目录若带 .sha256（release-package.sh 会写），就一并校验
  [ -f "$tarball.sha256" ] && sums="$tarball.sha256"
else
  command -v curl >/dev/null 2>&1 || { echo "需要 curl（或用 --from 给本地包）" >&2; exit 1; }
  if [ -z "$VERSION" ]; then
    VERSION="$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" \
      | sed -n 's/.*"tag_name": *"v\{0,1\}\([^"]*\)".*/\1/p' | head -1)"
    [ -n "$VERSION" ] || { echo "拿不到 latest release 版本号（可用 --version 指定）" >&2; exit 1; }
  fi
  base="https://github.com/$REPO/releases/download/v$VERSION"
  asset="loom-$VERSION-$goos-$goarch.tar.gz"
  echo "== 下载 $asset"
  curl -fsSL -o "$tmp/$asset" "$base/$asset" || {
    echo "下载失败：$base/$asset（版本/平台是否存在？）" >&2; exit 1; }
  tarball="$tmp/$asset"
  if curl -fsSL -o "$tmp/SHA256SUMS.txt" "$base/SHA256SUMS.txt"; then sums="$tmp/SHA256SUMS.txt"; fi
fi

# ---- 校验（有清单才校验，没有清单就明说"未校验"，不假装验过） ----
if [ -n "$sums" ]; then
  name="$(basename "$tarball")"
  want="$(sed -n "s/^\([0-9a-f]\{64\}\)[ *]*$name\$/\1/p" "$sums" | head -1)"
  if [ -z "$want" ]; then
    echo "sha256 清单里没有 $name —— 拒绝安装（清单与产物不是同一批）" >&2; exit 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    got="$(sha256sum "$tarball" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    got="$(shasum -a 256 "$tarball" | awk '{print $1}')"
  else
    echo "没有 sha256sum/shasum，无法校验。" >&2; exit 1
  fi
  [ "$want" = "$got" ] || { echo "sha256 不匹配：期望 $want，实际 $got" >&2; exit 1; }
  echo "== sha256 OK（$got）"
else
  echo "!! 没有 sha256 清单：本次安装未校验（本地包常见；发布包请带 .sha256）" >&2
fi

tar -xzf "$tarball" -C "$tmp"
[ -f "$tmp/loom$exe" ] || { echo "包里没有 loom$exe（包结构不对？）" >&2; exit 1; }

# ---- 落地：宿主进 PATH 目录，插件进 $LOOM_HOME/plugins ----
if [ -z "$BIN_DIR" ]; then
  if [ -w /usr/local/bin ] 2>/dev/null; then BIN_DIR=/usr/local/bin; else BIN_DIR="$HOME/.local/bin"; fi
fi
mkdir -p "$BIN_DIR" "$LOOM_HOME_DIR/plugins"
cp "$tmp/loom$exe" "$BIN_DIR/loom$exe"
chmod 755 "$BIN_DIR/loom$exe" 2>/dev/null || true
n=0
for f in "$tmp"/plugins/*; do
  [ -f "$f" ] || continue
  cp "$f" "$LOOM_HOME_DIR/plugins/$(basename "$f")"
  chmod 755 "$LOOM_HOME_DIR/plugins/$(basename "$f")" 2>/dev/null || true
  n=$((n+1))
done
echo "== 宿主 → $BIN_DIR/loom$exe"
echo "== 插件 → $LOOM_HOME_DIR/plugins（$n 个）"

# ---- 自检：新装的二进制用自己的 --home 跑一次 version 与 status（不替你建 config） ----
"$BIN_DIR/loom$exe" version >/dev/null 2>&1 && echo "== loom version 可用" || {
  echo "!! 装好的二进制跑不起来（平台/权限？）" >&2; exit 1; }
if [ -f "$LOOM_HOME_DIR/config.yaml" ]; then
  "$BIN_DIR/loom$exe" --home "$LOOM_HOME_DIR" status >/dev/null 2>&1 \
    && echo "== 现有实例自检通过（$LOOM_HOME_DIR/config.yaml）" \
    || echo "!! status 有告警：跑一次 loom --home $LOOM_HOME_DIR status 看明细" >&2
else
  echo "== 还没有配置：跑一次 loom init 然后 loom login <id> --plugin <kind:driver> …"
fi

case ":$PATH:" in
  *":$BIN_DIR:"*) ;;
  *) echo "提示：把 $BIN_DIR 加进 PATH：export PATH=\"$BIN_DIR:\$PATH\"" ;;
esac
echo "完成。下一步：loom init && loom doctor"
