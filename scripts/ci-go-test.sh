#!/usr/bin/env bash
# CI 里跑 go test，并把失败细节（失败用例名 + 断言位置）输出成 GitHub annotation。
#
# 动机：Actions 的 step 日志要登录才能读（公开仓库也一样），annotation 不需要凭证。
# 没有注解时，外部对失败的全部认知只有一句 "Process completed with exit code 1."，
# 失败用例名无从得知 —— 这与 loom 的可诊断性取向相反。
#
# 用法：bash scripts/ci-go-test.sh [-race] <go test 的参数...>
# 例：  bash scripts/ci-go-test.sh -race ./...
#       bash scripts/ci-go-test.sh ./...
#
# 退出码与 go test 恒等（包装不改变门禁语义）。
set -uo pipefail

log="$(mktemp)"
trap 'rm -f "$log"' EXIT

go test "$@" >"$log" 2>&1
code=$?
cat "$log"

if [[ "$code" -ne 0 && -n "${GITHUB_ACTIONS:-}" ]]; then
  # 只取"定位所需"的行：失败用例名、断言位置、panic。每条一个 annotation，单行截断。
  grep -E '^(--- FAIL|FAIL\t|panic:)|[^ ]+_test\.go:[0-9]+:|^FAIL[[:space:]]' "$log" \
    | head -60 \
    | while IFS= read -r line; do
        printf '::error title=go test::%s\n' "${line:0:240}"
      done
fi

exit "$code"
