#!/usr/bin/env bash
# 验收脚本的共享断言原语 —— PASS / FAIL / SKIP / section / assert。
#
# 为什么抽出来：三个 acceptance 脚本各自有一份几乎相同的 ok/bad/assert，而 `skip()`
# 的语义（以及 STRICT 行为）只写在家里那份里，改一处另两处不会跟着变。同一事实只允许
# 一处表达，所以收成这一份，三个脚本 `source` 它。
#
# 纪律（不是风格偏好）：
#   - SKIP 与 PASS 分开计数：**"没验"不许冒充"验过"**。汇总必须同时给出三个数字。
#   - `STRICT=1` 时 SKIP 改判 FAIL：那是"本该提供的条件没到"，与"环境本来不支持"是两回事；
#     混在一起就会出现"拼错一个环境变量、某格永远 SKIP、报告仍写验收通过"。
#   - 反向（条件缺失时必须 SKIP）由 CI 用 `env -u <VAR>` 再跑一遍验证——SKIP 分支本身
#     也要被执行过，否则它只是写在文件里的字符串。
#   - bad() 在 GitHub Actions 上额外发一条 annotation：Actions 的 job 日志要登录才能读，
#     而 annotation 匿名可读，失败原因不必翻日志。
#
# 用法：在脚本里
#   ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
#   source "$ROOT/scripts/lib-assert.sh"
# 之后直接用 ok / bad / skip / section / assert / lib_summary。
# 占位宽度用 LIB_W=46 之类的差异属于观感，这里统一成一个值，不做逐脚本参数化。

STRICT="${STRICT:-}"
pass=0; fail=0; skipped=0
LIB_W=46

ok() { pass=$((pass+1)); printf '  \033[32mPASS\033[0m %-'"$LIB_W"'s %s\n' "$1" "${2:-}"; }

bad() {
  fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %-'"$LIB_W"'s %s\n' "$1" "${2:-}"
  if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
    printf '::error title=%s::%s\n' "$1" "$(printf '%s' "${2:-}" | tr '\n' ' ' | head -c 1000)"
  fi
}

# skip：条件不齐时如实标 SKIP 并写明缺哪一条；STRICT=1 下改为 FAIL（见文件头）。
skip() {
  if [[ -n "$STRICT" ]]; then
    bad "$1" "STRICT：条件齐备时不该 SKIP（${2:-}）"; return
  fi
  skipped=$((skipped+1)); printf '  \033[33mSKIP\033[0m %-'"$LIB_W"'s %s\n' "$1" "${2:-}"
}

section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

# assert <desc> <want_exit> <want_substr|!must_not_contain> -- <cmd...>
# want_substr 以 '!' 开头表示"必须不含该子串"（acceptance-db.sh 的既有语义）。
assert() {
  local desc="$1" want_exit="$2" want="$3"; shift 3; [[ "${1:-}" == "--" ]] && shift
  local out code lines
  out="$("$@" 2>/dev/null)"; code=$?
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 600)"; return
  fi
  if [[ -n "$want" ]]; then
    if [[ "$want" == !* ]]; then
      if [[ "$out" == *"${want#!}"* ]]; then
        bad "$desc" "must NOT contain '${want#!}' | $(printf '%s' "$out" | head -c 600)"; return
      fi
    elif [[ "$out" != *"$want"* ]]; then
      bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 600)"; return
    fi
  fi
  # 协议：stdout 必须单行（wc -l 为 0 表示没有换行结尾）
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 74)"
}

# lib_summary <label> <通过时的结语>
# 汇总永远打印三个数字；有 FAIL 就退出 1。"SKIP 不为 0"本身不算失败——那是调用方
# 用 STRICT=1 决定的事，不在这里替它判断。
lib_summary() {
  local label="$1" blessed="${2:-验收通过}"
  printf '\n\033[1m====== 结果（%s）======\033[0m\n' "$label"
  printf '  PASS: %d\n  FAIL: %d\n  SKIP: %d\n' "$pass" "$fail" "$skipped"
  if [[ "$fail" -gt 0 ]]; then printf '\n\033[31m验收未通过\033[0m\n'; exit 1; fi
  printf '\n\033[32m%s\033[0m\n' "$blessed"
}
