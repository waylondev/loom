#!/usr/bin/env bash
# 版本单一事实源守卫：plugin.yaml 的 version 必须等于插件代码里的版本常量。
#
# 为什么：版本有三处会被读到——plugin.yaml（安装/依赖判定）、代码常量（
# 运行期 manifest，宿主用它做 MANIFEST_MISMATCH 比对）、CHANGELOG（人读）。
# 前者与代码对不上时，install 会直接报 MANIFEST_MISMATCH，或者更糟：
# 装上去的是新二进制却按旧版本登记（真实发生过两次：mongo 0.1.4/0.1.5、
# Windows 装机 0.1.5 vs manifest 0.1.0）。只做一件事：两处文本对账。
#
# 不做的事：不解析 Go AST、不生成版本号、不改文件——发现不一致只报错，
# 让人自己改（少一层自动改写就少一处能悄悄改坏的地方）。
set -euo pipefail

cd "$(dirname "$0")/.."
fail=0
checked=0

while IFS= read -r yaml; do
  dir=$(dirname "$yaml")
  name=$(basename "$dir")
  # 行尾的 \r 必须在取值的同一步剥掉：否则 Windows 上编辑过的 plugin.yaml 会让
  # 两个取值"看起来一样"却被判不一致（打印 `0.1.8 代码=0.1.8` 的假失败，
  # 排查成本极高）。这份脚本判的是版本号是否一致，不判行尾。
  yv=$(awk '/^version:/{gsub(/[" \r]/,"",$2); print $2; exit}' "$yaml")
  if [ -z "$yv" ]; then
    echo "FAIL $name: plugin.yaml 缺 version" >&2
    fail=1
    continue
  fi
  # 版本常量写法：`version = "x"`（含 tabs/空格变体）
  cv=$(grep -rhoE '^[[:space:]]*version[[:space:]]*=[[:space:]]*"[^"]+"' "$dir" --include='*.go' 2>/dev/null \
       | head -1 | sed -E 's/.*"([^"]+)".*/\1/')
  if [ -z "$cv" ]; then
    echo "FAIL $name: 代码里找不到 version 常量" >&2
    fail=1
    continue
  fi
  if [ "$yv" != "$cv" ]; then
    echo "FAIL $name: plugin.yaml=$yv 代码=$cv（改版本要两处同改）" >&2
    fail=1
    continue
  fi
  # sdkVersion 是握手号（types.SDKVersion 是唯一事实源）：yaml 写错时，
  # install 会以 SDK_VERSION_MISMATCH 拒绝，或运行期握手失败。这里提前拦。
  sv=$(awk '/^sdkVersion:/{gsub(/[" \r]/,"",$2); print $2; exit}' "$yaml")
  want_sv=$(grep -rhoE 'SDKVersion[[:space:]]*=[[:space:]]*"[^"]+"' sdk/types --include='*.go' | head -1 | sed -E 's/.*"([^"]+)".*/\1/')
  if [ "$sv" != "$want_sv" ]; then
    echo "FAIL $name: sdkVersion=$sv 但 SDK 是 $want_sv" >&2
    fail=1
    continue
  fi
  checked=$((checked + 1))
done < <(find plugins -name plugin.yaml -not -path '*/testdata/*' | sort)

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "ok: $checked 个插件 plugin.yaml 与代码版本一致"
