#!/usr/bin/env bash
# 验收脚本的共享断言原语 —— PASS / FAIL / SKIP / N/A / section / assert。
#
# 为什么收成一份：六个 acceptance 脚本此前各有一份几乎相同的 ok/bad/assert/skip，
# 而 `skip()` 的语义（尤其 STRICT 行为）只写在其中一份里，改一处另几处不会跟着变。
# 同一事实只允许一处表达。
#
# 四类结果必须分开计数（"没验"不许冒充"验过"，"不存在这一格"也不等于"没条件验"）：
#   PASS  真跑过且断言成立
#   FAIL  跑过但不成立
#   SKIP  **条件没到**（少一个环境变量、少一个账号、缺 python3…）。`STRICT=1` 时改判 FAIL：
#         条件本应齐备时被跳过，只说明有人拼错了变量名或该给的条件没给。
#   N/A   **设计上不存在这一格**（例：http 没有"命令语义错"，403/404 是数据不是错误）。
#         它不是"没条件验"，所以 STRICT 也不动它；矩阵里对应 `—`。
#
# 反向（条件缺失时必须 SKIP 且写明缺哪条）由 CI 用 `env -u <VAR>` 再跑一遍验证 ——
# SKIP 分支本身也要被执行过，否则它只是写在文件里的字符串。
#
# bad() 在 GitHub Actions 上额外发一条 annotation：job 日志要登录才能读，annotation 匿名可读。
#
# 用法：在脚本里
#   ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
#   source "$ROOT/scripts/lib-assert.sh"
# 之后直接用 ok / bad / skip / na / section / assert / lib_summary。
# 占位宽度不逐脚本参数化：观感差异不值得多一处真相。

STRICT="${STRICT:-}"
pass=0; fail=0; skipped=0; na=0
LIB_W=46
# assert 的 stderr 落点：单进程内顺序执行，一个文件名就够；不建临时目录、不泄漏。
LIB_ERR="${TMPDIR:-/tmp}/loom-assert.$$.err"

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

# na：这一格在设计上不存在（不是没条件验）。STRICT 不影响它。
na() { na=$((na+1)); printf '  \033[36mN/A \033[0m %-'"$LIB_W"'s %s\n' "$1" "${2:-}"; }

section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

# assert <desc> <want_exit> <want_substr|!must_not_contain> -- <cmd...>
#   want 以 '!' 开头 = 必须**不含**该子串（"错误原文没被改写"这类断言靠它）。
#   stderr 不参与匹配：目标系统的原文必须出现在信封（stdout）里；stderr 只在失败时带进诊断，
#   因为真后端失败的原因几乎总写在那里。
assert() {
  local desc="$1" want_exit="$2" want="$3"; shift 3; [[ "${1:-}" == "--" ]] && shift
  local out code lines diag
  out="$("$@" 2>"$LIB_ERR")"; code=$?
  diag="$(tr '\n' ' ' <"$LIB_ERR" 2>/dev/null | head -c 400)"
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 600) | stderr: $diag"; return
  fi
  if [[ -n "$want" ]]; then
    if [[ "$want" == !* ]]; then
      if [[ "$out" == *"${want#!}"* ]]; then
        bad "$desc" "must NOT contain '${want#!}' | $(printf '%s' "$out" | head -c 600)"; return
      fi
    elif [[ "$out" != *"$want"* ]]; then
      bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 600) | stderr: $diag"; return
    fi
  fi
  # 协议：stdout 必须单行（wc -l 为 0 表示没有换行结尾）
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 70)"
}

# assert_net <desc> <want_exit> <want_substr> -- <cmd...>
#   对"公网/第三方对端"的断言：同一断言最多重试 ASSERT_NET_TRIES（默认 3）次。
#
#   为什么单单这一类要重试：公网 broker（如 broker.hivemq.com）会限流、会偶发握手超时，
#   一次 CONNECT_FAILED 既不能证明产品坏了，也不能证明产品是好的。三轮复跑时就撞上过：
#   同一脚本第 1/2 轮全绿、第 3 轮 2 条 CONNECT_FAILED。
#   所以：重试用尽且**仍然是 CONNECT_FAILED(5)** → 按"环境"记 SKIP（并写明重试次数）；
#   其它任何错误照常 FAIL —— 不许拿重试掩盖产品问题。
assert_net() {
  local desc="$1" want_exit="$2" want="$3"; shift 3; [[ "${1:-}" == "--" ]] && shift
  local tries="${ASSERT_NET_TRIES:-3}" i out code last_out="" last_code=0
  for ((i=1; i<=tries; i++)); do
    out="$("$@" 2>"$LIB_ERR")"; code=$?
    last_out="$out"; last_code="$code"
    if [[ "$code" == "$want_exit" && "$out" == *"$want"* ]]; then
      ok "$desc" "第 $i 次成功 | $(printf '%s' "$out" | head -c 60)"; return
    fi
  done
  if [[ "$last_code" == 5 && "$last_out" == *CONNECT_FAILED* ]]; then
    skip "$desc" "公网对端连不上（环境）：$tries 次均 CONNECT_FAILED"; return
  fi
  bad "$desc" "重试 $tries 次仍失败 last_exit=$last_code | $(printf '%s' "$last_out" | head -c 400)"
}

# lib_summary <label> <通过时的结语>
# 汇总永远打印四个数字（字段集恒定：读日志的人不必猜这次有几种结果）；
# 有 FAIL 就退出 1。"SKIP 不为 0"本身不算失败 —— 那是调用方用 STRICT=1 决定的事。
lib_summary() {
  local label="$1" blessed="${2:-验收通过}"
  printf '\n\033[1m====== 结果（%s）======\033[0m\n' "$label"
  printf '  PASS: %d\n  FAIL: %d\n  SKIP: %d\n  N/A: %d\n' "$pass" "$fail" "$skipped" "$na"
  if [[ "$fail" -gt 0 ]]; then printf '\n\033[31m验收未通过\033[0m\n'; exit 1; fi
  printf '\n\033[32m%s\033[0m\n' "$blessed"
}
