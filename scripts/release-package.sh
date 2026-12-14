#!/usr/bin/env bash
# 打一个平台的可分发产物：loom 宿主 + 全部第一方插件，tar.gz + sha256。
#
# 用法：bash scripts/release-package.sh [version] [goos] [goarch] [outdir]
#   bash scripts/release-package.sh                     # 当前平台，版本取自 internal/cli/misc.go
#   bash scripts/release-package.sh 0.1.0 linux amd64   # CI：显式平台矩阵
#
# 设计取舍：
#   - 不用 goreleaser：插件是各自的独立 module，goreleaser 的 builds 不跨 module；
#     而这里要保证"宿主 + 插件"同版本一起发，脚本比配置更直白、可本地复现。
#   - 插件二进制名必须等于 manifest 自述的 loom-plugin-<kind>-<driver>（06 §3 完整性校验），
#     故 kind/driver 从插件自己的 main.go 常量读——那是唯一的事实源，不在这里再抄一份。
#   - 版本只注入宿主（-X internal/cli.version）；插件版本来自各自 manifest，不在打包时改写。
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1

ARG_VERSION="${1:-auto}"
GOOS="${2:-auto}"
GOARCH="${3:-auto}"
OUT="${4:-dist/release}"

# OUT 的三种写法都接受：相对路径（CI/默认）、POSIX 绝对路径（Git-bash 的 /c/…）、
# Windows 盘符（D:\… 或 D:/…）。盘符写法必须归一成 POSIX：`mkdir -p` 会把它当成
# 字面目录名（建出一个叫 `D:\…` 的目录），GNU tar 更会把 `D:` 读成**远程主机**，
# 于是打包静默写到别处或直接失败（本机 Windows 发版时实测）。
case "$OUT" in
  [A-Za-z]:[\\/]*)
    drive="$(printf '%s' "${OUT%%:*}" | tr 'A-Z' 'a-z')"
    OUT="/$drive$(printf '%s' "${OUT#??}" | tr '\\' '/')"
    ;;
esac

if [ "$ARG_VERSION" = "auto" ]; then
  # 版本唯一事实源：宿主自身的内联常量（`loom version` 读的就是它）。
  VERSION="$(sed -n 's/^var version = "\(.*\)"$/\1/p' internal/cli/misc.go | head -1)"
  if [ -z "$VERSION" ]; then
    echo "读不到 internal/cli/misc.go 的 version 常量（也可显式传 <version>）" >&2
    exit 1
  fi
else
  VERSION="$ARG_VERSION"
fi
[ "$GOOS" = "auto" ] && GOOS="$(go env GOOS)"
[ "$GOARCH" = "auto" ] && GOARCH="$(go env GOARCH)"

export CGO_ENABLED=0
export GOWORK=off
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

exe=""
[ "$GOOS" = "windows" ] && exe=".exe"

stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT

echo "== 宿主（${GOOS}/${GOARCH}, version=${VERSION}）"
GOOS="$GOOS" GOARCH="$GOARCH" go build -trimpath \
  -ldflags="-s -w -X github.com/waylondev/loom/internal/cli.version=$VERSION" \
  -o "$stage/loom$exe" ./cmd/loom || exit 1

mkdir -p "$stage/plugins"

# plugin_const：从插件目录的非测试源码里取第一条 `name = "value"` 常量。
# 常量不必写在 main.go（plugins/http 放在 transport.go），故扫全目录。
plugin_const() {
  local name="$1" dir="$2" f
  for f in "$dir"*.go; do
    case "$f" in *_test.go) continue ;; esac
    sed -n 's/^[[:space:]]*'"${name}"'[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "$f"
  done | head -1
}
for dir in plugins/*/; do
  name="$(basename "$dir")"
  kind="$(plugin_const kind "$dir")"
  driver="$(plugin_const driver "$dir")"
  if [ -z "$kind" ] || [ -z "$driver" ]; then
    echo "无法从 $dir 的源码读出 kind/driver（期望形如 kind = \"db\"）" >&2
    exit 1
  fi
  bin="$stage/plugins/loom-plugin-$kind-$driver$exe"
  echo "== 插件 $name → $(basename "$bin")"
  ( cd "$dir" && GOOS="$GOOS" GOARCH="$GOARCH" go build -trimpath -ldflags="-s -w" -o "$bin" . ) || exit 1
done

cat > "$stage/INSTALL.txt" <<EOF
loom ${VERSION}（${GOOS}/${GOARCH}）
================================

1) 宿主：把 loom$exe 放到 PATH（如 ~/.local/bin 或 /usr/local/bin）。
2) 插件：把 plugins/ 下的 loom-plugin-* 全部放进 \$LOOM_HOME/plugins（默认 ~/.loom/plugins）。
3) 配置：\$LOOM_HOME/config.yaml 里为每个实例声明 plugin（kind-driver，如 db-file）与 config（dsn 等）。
4) 自检：loom status（看注册/磁盘/漂移）、loom doctor、loom schema <kind>.<capability>。

约定：授权在目标系统（数据库 GRANT/RLS、MQ ACL、SFTP chroot），loom 不做二次把关；
stdout 恒为单行 JSON 信封，人类可读信息只走 stderr。
EOF

asset="loom-$VERSION-$GOOS-$GOARCH.tar.gz"
mkdir -p "$OUT"
# -f 写在 -C 之前：GNU tar 里 -C 会改变**其后续文件名**的解析基准，
# 顺序反了产物就会落进 $stage 内部，而脚本的 `-f "$OUT/$asset"` 检查仍会通过（假成功）。
tar -czf "$OUT/$asset" -C "$stage" . || exit 1
[ -f "$OUT/$asset" ] || { echo "打包没有产出 $OUT/$asset" >&2; exit 1; }
# 哈希工具按平台选：Linux/Windows(git-bash) 有 sha256sum，macOS 只有 shasum；两者输出都是
# 「<hash>  <name>」，故 SHA256SUMS.txt 可以直接 cat 汇总（07 §3.2）。GNU coreutils 在 Windows
# 会给二进制文件加 `*` 标记，混进同一份清单就成了两种格式，故一律去掉（哈希是十六进制，不含它）。
if command -v sha256sum >/dev/null 2>&1; then
  ( cd "$OUT" && sha256sum "$asset" | sed 's/*//g' > "$asset.sha256" )
else
  ( cd "$OUT" && shasum -a 256 "$asset" | sed 's/*//g' > "$asset.sha256" )
fi
[ -s "$OUT/$asset.sha256" ] || { echo "没有算出 $asset 的 sha256" >&2; exit 1; }
echo "== 产物：$OUT/$asset"
cat "$OUT/$asset.sha256"
