#!/usr/bin/env bash
# install.sh 的端到端验收：拿**真实的发布包**装一遍，验"装完就能用"，并验它拒绝坏包。
#
# 存在理由：安装脚本是唯一"用户第一次接触 loom"的路径，而它最危险的两种失败是
#   (1) 装完的二进制跑不起来 / 插件没落地（用户以为装好了，其实 loom 没命令可用）；
#   (2) 校验形同虚设（包里字节被换掉照样装进去）。
# 两者都只能用真包 + 真执行来证明，单测（如果有）证不了"cp 到了没"。
#
# 用法：bash scripts/acceptance-install.sh <tarball>   # 由 release-dryrun 传入刚打的包
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
source "$ROOT/scripts/lib-assert.sh"

PKG="${1:-}"
if [ -z "$PKG" ] || [ ! -f "$PKG" ]; then
  echo "用法：bash scripts/acceptance-install.sh <loom-<ver>-<os>-<arch>.tar.gz>" >&2
  exit 2
fi
PKG="$(cd "$(dirname "$PKG")" && pwd)/$(basename "$PKG")"

WORK="$ROOT/dist/acceptance-install"
rm -rf "$WORK"; mkdir -p "$WORK"

section "1. 正规路径：真包装进空的 --dir / LOOM_HOME"
OUT="$(LOOM_HOME="$WORK/home" sh install.sh --from "$PKG" --dir "$WORK/bin" 2>&1)"
RC=$?
if [ $RC -eq 0 ] && [ -x "$WORK/bin/loom" ]; then
  ok "1.1 install.sh 成功且宿主落地" "$(printf '%s' "$OUT" | grep -c '==')"
else
  bad "1.1 install.sh 成功且宿主落地" "rc=$RC $(printf '%s' "$OUT" | tail -c 400)"
fi
if printf '%s' "$OUT" | grep -qi 'sha256 OK'; then
  ok "1.2 包与 .sha256 清单对得上（真校验过）"
else
  bad "1.2 sha256 校验" "$(printf '%s' "$OUT" | head -c 300)"
fi

n=$(ls "$WORK/home/plugins" 2>/dev/null | wc -l | tr -d ' ')
want=$(ls plugins | wc -l | tr -d ' ')
if [ "$n" = "$want" ] && [ "$n" -gt 0 ]; then
  ok "1.3 插件全部落地（$n 个 = 源码里的 $want 个）"
else
  bad "1.3 插件落地数量" "落地 $n / 期望 $want"
fi

VER="$("$WORK/bin/loom" version 2>/dev/null)"
if [[ "$VER" == *'"ok":true'* && "$VER" == *'"version"'* ]]; then
  ok "1.4 装好的二进制能跑（version ok:true）"
else
  bad "1.4 装好的二进制能跑" "$(printf '%s' "$VER" | head -c 300)"
fi

# 1.5 装完"开箱可用"：init 之后 status 必须认得出全部插件（不是"装了但发现不了"）
"$WORK/bin/loom" --home "$WORK/home" init >/dev/null 2>&1
ST="$("$WORK/bin/loom" --home "$WORK/home" status 2>/dev/null)"
if [[ "$ST" == *'"ok":true'* ]]; then
  got=$("$WORK/bin/loom" --home "$WORK/home" status 2>/dev/null \
    | sed -n 's/.*"on_disk":\([0-9]*\).*/\1/p')
  if [ "${got:-0}" -ge "$want" ]; then
    ok "1.5 init 后 status 认出全部插件（on_disk=$got）"
  else
    bad "1.5 init 后 status 认出全部插件" "on_disk=${got:-0} / 期望 $want"
  fi
else
  bad "1.5 init 后 status" "$(printf '%s' "$ST" | head -c 300)"
fi

section "2. 坏包必须被拒（校验不是摆设）"
# 2.1 字节被改过：清单对不上就拒绝安装，且不留下半装状态
BAD="$WORK/bad"; mkdir -p "$BAD"
cp "$PKG" "$BAD/$(basename "$PKG")"
cp "$PKG.sha256" "$BAD/" 2>/dev/null || true
printf 'x' >> "$BAD/$(basename "$PKG")"   # 追加 1 字节：sha256 必然变
BADOUT="$(LOOM_HOME="$WORK/home2" sh install.sh --from "$BAD/$(basename "$PKG")" --dir "$WORK/bin2" 2>&1)"
BADRC=$?
if [ $BADRC -ne 0 ] && printf '%s' "$BADOUT" | grep -q 'sha256 不匹配'; then
  ok "2.1 包被改过 → 拒装（sha256 不匹配）"
else
  bad "2.1 包被改过" "rc=$BADRC $(printf '%s' "$BADOUT" | tail -c 300)"
fi
if [ -d "$WORK/home2/plugins" ] && [ "$(ls "$WORK/home2/plugins" | wc -l | tr -d ' ')" -gt 0 ]; then
  bad "2.2 拒装后不留半装状态" "plugins 已经被写入"
else
  ok "2.2 拒装后不留半装状态"
fi

# 2.3 清单里没有这个包名：拒绝（清单与产物不是同一批）
MISS="$WORK/miss"; mkdir -p "$MISS"
cp "$PKG" "$MISS/$(basename "$PKG")"
printf '0000000000000000000000000000000000000000000000000000000000000000  other.tar.gz\n' > "$MISS/SHA256SUMS.txt"
cp "$MISS/SHA256SUMS.txt" "$MISS/$(basename "$PKG").sha256"
MOUT="$(LOOM_HOME="$WORK/home3" sh install.sh --from "$MISS/$(basename "$PKG")" --dir "$WORK/bin3" 2>&1)"
MRC=$?
if [ $MRC -ne 0 ] && printf '%s' "$MOUT" | grep -q '清单里没有'; then
  ok "2.3 清单里没有该包 → 拒装（不假装校验过）"
else
  bad "2.3 清单里没有该包" "rc=$MRC $(printf '%s' "$MOUT" | tail -c 300)"
fi

lib_summary "install.sh" "验收通过：真包装得上、坏包装不上"
