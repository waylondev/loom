#!/usr/bin/env bash
# 验收脚本的自检包装 —— 验的是"SKIP 分支真的会 SKIP"，以及"条件齐备时一格都没被跳过"。
#
# 为什么需要它：验收脚本里的 SKIP 是"环境没给"与"能力有缺口"的混口。一个拼错的环境变量
# 会让某格永远 SKIP，汇总照样打印"验收通过"，报告里再被抄成"已验证"。这类错误骗不了 CI，
# 但骗得过读日志的人——所以 SKIP 分支本身必须被执行过一次。
#
# 两个方向，缺一条等于没验：
#   正向 STRICT=1              条件齐备时 SKIP 一律算 FAIL（断言 SKIP: 0、FAIL: 0）
#   反向 env -u <VAR>...        缺条件时必须 SKIP 且写明原因（断言退出码仍是 0、无 FAIL）
#
# 反向那条不靠"SKIP 数字对得上"这一句就算完，还核一条结构不变量：
#   **反向的 PASS 数 + SKIP 数 == 正向的 PASS 数**
# 即"全部断言都还在，只是该跳的那几格从 PASS 挪到了 SKIP"。少一条断言、或多出一条静默跳过，
# 这个等式都会破——比逐个 grep 标签更难过期。
#
# 用法：
#   bash scripts/acceptance-selfcheck.sh scripts/acceptance-mongo.sh MONGO_ADMIN_DSN
#   bash scripts/acceptance-selfcheck.sh scripts/acceptance-backend.sh postgres PG_LOW_DSN PG_BADAUTH_DSN
#       ↑ 第一个参数是要跑两次的脚本，**其余参数原样作为该脚本的参数**，
#         最后一个参数之后的 VAR 用 `--unset` 分隔：
#   bash scripts/acceptance-selfcheck.sh scripts/acceptance-backend.sh --unset PG_LOW_DSN PG_BADAUTH_DSN -- postgres
#
# 退出码：0 两个方向都成立；1 任一方向不成立。
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1

TARGET="${1:-}"
[[ -n "$TARGET" ]] || { echo "用法：$0 <脚本> [--unset VAR...] [-- [脚本参数...]]" >&2; exit 2; }
shift

unset_vars=()
[[ "${1:-}" == "--unset" ]] && { shift; while [[ $# -gt 0 && "$1" != "--" ]]; do unset_vars+=("$1"); shift; done; }
[[ "${1:-}" == "--" ]] && shift
target_args=("$@")

[[ ${#unset_vars[@]} -gt 0 ]] || { echo "至少给一个 --unset VAR（否则反向那条没有可缺的条件）" >&2; exit 2; }

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
plain() { sed -e 's/\x1b\[[0-9;]*m//g' "$1" > "$1.plain"; }
die() { echo "acceptance-selfcheck: $*" >&2; exit 1; }

fwd="$TMP/fwd.log"; rev="$TMP/rev.log"

# ---------- 正向 ----------
STRICT=1 bash "$TARGET" "${target_args[@]}" >"$fwd" 2>&1
fwd_code=$?
plain "$fwd"
cat "$fwd"
[[ "$fwd_code" = 0 ]] || die "正向（STRICT=1）不通过，退出码 $fwd_code"
grep -q 'SKIP: 0' "$fwd" || die "正向用了 STRICT=1，却有格子被 SKIP（见上）"
grep -q 'FAIL: 0' "$fwd" || die "正向有 FAIL"
fwd_pass="$(grep -o 'PASS: [0-9]*' "$fwd" | tail -1 | cut -d' ' -f2)"
[[ -n "$fwd_pass" && "$fwd_pass" -gt 0 ]] || die "正向 PASS 数解析不出来（汇总行变了？）"

# ---------- 反向 ----------
unset_flags=(); for v in "${unset_vars[@]}"; do unset_flags+=(-u "$v"); done
env "${unset_flags[@]}" bash "$TARGET" "${target_args[@]}" >"$rev" 2>&1
rev_code=$?
plain "$rev"
cat "$rev"
[[ "$rev_code" = 0 ]] || die "反向（缺 ${unset_vars[*]}）退出码 $rev_code：SKIP 不该是失败，这是脚本把 SKIP 当 FAIL 了"
grep -q 'FAIL: 0' "$rev" || die "反向有 FAIL"
rev_pass="$(grep -o 'PASS: [0-9]*' "$rev" | tail -1 | cut -d' ' -f2)"
rev_skip="$(grep -o 'SKIP: [0-9]*' "$rev" | tail -1 | cut -d' ' -f2)"
[[ -n "$rev_pass" && -n "$rev_skip" ]] || die "反向汇总数解析不出来"
[[ "$rev_skip" = "${#unset_vars[@]}" ]] \
  || die "反向 SKIP 数 $rev_skip ≠ 缺的条件数 ${#unset_vars[@]}（${unset_vars[*]}）：要么有别的格子被顺带跳过，要么缺的条件根本没触发 SKIP"
[[ $((rev_pass + rev_skip)) = "$fwd_pass" ]] \
  || die "结构不变量破了：反向 PASS($rev_pass)+SKIP($rev_skip) ≠ 正向 PASS($fwd_pass)——有断言消失或多出静默跳过"

printf '\nacceptance-selfcheck ok: %s｜正向 %s PASS / 0 SKIP；反向 %s PASS + %s SKIP = %s\n' \
  "$TARGET" "$fwd_pass" "$rev_pass" "$rev_skip" "$fwd_pass"
