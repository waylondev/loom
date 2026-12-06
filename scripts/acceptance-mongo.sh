#!/usr/bin/env bash
# loom 真实 MongoDB 冒烟验收 —— CI 用，也可对任意 mongod 本机跑。
#
# 为什么单独一个脚本：acceptance-backend.sh 通篇围绕 `--sql` 与 SQL 断言（columns/rows），
# Mongo 没有 SQL，塞进去会把每一条断言都变成 if 分支。口径保持一致：
# 同一套 PASS/FAIL/SKIP、同一份 `# matrix-backends:` 自述、同一套 `[E<码>:<后端>]` 标签。
#
# 用法：
#   MONGO_DSN=mongodb://127.0.0.1:27017/loom_ci bash scripts/acceptance-mongo.sh
# 可选（只服务"错误分类"验收，不是任何策略——权限仍在目标账号里）：
#   MONGO_LOW_DSN=...       只读角色账号（撞 not authorized）
#   MONGO_BADAUTH_DSN=...   错口令账号（撞 Authentication failed）
#
# 退出码：0 全通过；1 有失败。
#
# STRICT=1：**SKIP 也算失败**。用途是让 CI 断言"条件齐备时一格都没被跳过"——
# 否则一个拼错的环境变量会让某个格子永远 SKIP，而汇总仍写"验收通过"。
# 反向那条（条件缺失时必须 SKIP 并写明原因）由 CI 用 `env -u MONGO_ADMIN_DSN` 跑一遍验证。
set -uo pipefail

STRICT="${STRICT:-}"

DSN="${MONGO_DSN:?需要 MONGO_DSN，如 mongodb://127.0.0.1:27017/loom_ci}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

WORK="$ROOT/dist/acceptance-mongo"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

pass=0; fail=0; skipped=0
ok()  { pass=$((pass+1)); printf '  \033[32mPASS\033[0m %-48s %s\n' "$1" "${2:-}"; }
bad() {
  fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %-48s %s\n' "$1" "$2"
  if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
    printf '::error title=%s::%s\n' "$1" "$(printf '%s' "${2:-}" | tr '\n' ' ' | head -c 1000)"
  fi
}
# skip：条件不齐时如实标 SKIP 并写明缺哪一条；STRICT=1 下改为 FAIL——
# 那是"本该提供的条件没到"，不是"环境不支持"，两者不能混。
skip() {
  if [[ -n "$STRICT" ]]; then
    bad "$1" "STRICT：条件齐备时不该 SKIP（${2:-}）"; return
  fi
  skipped=$((skipped+1)); printf '  \033[33mSKIP\033[0m %-48s %s\n' "$1" "${2:-}"
}
section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

# assert <desc> <want_exit> <want_substr> -- <cmd...>
assert() {
  local desc="$1" want_exit="$2" want="$3"; shift 3; [[ "${1:-}" == "--" ]] && shift
  local out code lines
  out="$("$@" 2>/dev/null)"; code=$?
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 600)"; return
  fi
  if [[ -n "$want" && "$out" != *"$want"* ]]; then
    bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 600)"; return
  fi
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 70)"
}

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + db-mongo）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
# 二进制名必须与宿主 Find 的候选名逐字一致（06 §3：Windows 才加 .exe）。
# 判据取 uname 而不是"先试 .exe 失败再退"——go build -o 在 Linux 上给 .exe 也会成功，
# 只会留下一个宿主永远找不到的文件名（v0.5.0 CI 的第一次失败就是这个）。
case "$(uname -s)" in
  MINGW*|MSYS*|CYGWIN*) PLUGNAME="loom-plugin-db-mongo.exe"; exe=".exe" ;;
  *)                    PLUGNAME="loom-plugin-db-mongo";     exe=""     ;;
esac
(cd plugins/db-mongo && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/$PLUGNAME" .) \
  || { echo "db-mongo 构建失败"; exit 1; }
[[ -f "$PLUGDIR/$PLUGNAME" ]] || { echo "插件二进制名不符：$PLUGDIR/$PLUGNAME 不存在"; exit 1; }
# 超时那格的控制通道（failCommand failpoint）。管理命令不进插件能力面，见 cmd/mongofail 的注释。
(cd plugins/db-mongo && GOWORK=off go build -ldflags="-s -w" -o "$WORK/mongofail$exe" ./cmd/mongofail) \
  || { echo "mongofail 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "db-mongo"

# ---------- 1. 配置（无任何策略文件：授权归 Mongo 角色） ----------
# 库名写在 DSN 的 path 里（`/loom_ci`），与其它驱动的 DSN 语义一致；
# database 参数在 instance.config 里显式给出时才覆盖。
cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: db-mongo
    config:
      dsn: "$DSN"
EOF
LOW_DSN="${MONGO_LOW_DSN:-}"
BAD_DSN="${MONGO_BADAUTH_DSN:-}"
if [[ -n "$LOW_DSN" ]]; then
  cat >> "$WORK/config.yaml" <<EOF
  low:
    plugin: db-mongo
    config:
      dsn: "$LOW_DSN"
EOF
fi
if [[ -n "$BAD_DSN" ]]; then
  cat >> "$WORK/config.yaml" <<EOF
  badauth:
    plugin: db-mongo
    config:
      dsn: "$BAD_DSN"
EOF
fi
L() { "$BIN" --home "$WORK" "$@"; }

# matrix-backends: mongo
BACKEND=mongo

# ---------- 2. 读通道 ----------
section "2. 读通道（collection + filter → documents）"

# 2.0 种子数据：3 个文档，整数列 n 用来验"整数不会落成 double"。
L db write --instance app --collection items --op insert \
  --documents '{"_id":1,"n":1,"name":"a"}' \
  --documents '{"_id":2,"n":2,"name":"b"}' \
  --documents '{"_id":3,"n":3,"name":"c"}' >/dev/null 2>&1
if [[ $? -eq 0 ]]; then ok "2.0 种子 3 个文档"; else bad "2.0 种子 3 个文档" "insert 失败"; fi

assert "[E0:$BACKEND] 2.1 filter 命中 2 个 → document_count" 0 '"document_count":2' -- \
  L db query --instance app --collection items --filter '{"n":{"$gte":2}}'
assert "2.2 空结果集 documents 是 []" 0 '"documents":[]' -- \
  L db query --instance app --collection items --filter '{"n":99}'
assert "[E0:$BACKEND] 2.3 --max-rows 2 → truncated=true（读满即停）" 0 '"truncated":true' -- \
  L db query --instance app --collection items --filter '{}' --max-rows 2
assert "2.4 未给上限 → truncated=false（默认不截断）" 0 '"truncated":false' -- \
  L db query --instance app --collection items --filter '{}'
assert "2.5 projection 生效（_id 被排除）" 0 '{"name":"a"}' -- \
  L db query --instance app --collection items --filter '{"_id":1}' --projection '{"_id":0,"name":1}'
# 2.6 排序：sort {n:-1} 第一份文档必须是 n=3 的那份（文档键按字典序输出，可稳定断言）
assert "2.6 sort {n:-1} → 第一份是 n=3" 0 '"documents":[{"_id":3,"n":3,"name":"c"}' -- \
  L db query --instance app --collection items --filter '{}' --sort '{"n":-1}'
# 2.7 整数类型保真：入参 `1` 经 ExtJSON 落 int32，读回来还是 1 而不是 1.0
assert "2.7 整数读回仍是整数（不落 double）" 0 '"n":1' -- \
  L db query --instance app --collection items --filter '{"_id":1}' --projection '{"_id":0,"n":1}'

# ---------- 3. 写通道 + 聚合 ----------
section "3. 写通道（affected = 驱动回报的真实计数）"
assert "3.1 insert 单文档 → affected:1" 0 '"affected":1' -- \
  L db write --instance app --collection items --op insert --documents '{"_id":4,"n":4,"name":"d"}'
assert "3.2 update one（\$set）→ affected:1（命中数）" 0 '"affected":1' -- \
  L db write --instance app --collection items --op update --filter '{"_id":4}' --update '{"$set":{"name":"dd"}}'
assert "3.3 写后读回（数据真的落库）" 0 '{"name":"dd"' -- \
  L db query --instance app --collection items --filter '{"_id":4}' --projection '{"_id":0,"name":1}'
assert "3.4 update many → affected:4（全部命中）" 0 '"affected":4' -- \
  L db write --instance app --collection items --op update --many --filter '{}' --update '{"$set":{"tag":"t1"}}'
assert "3.5 update 命中 0 个 → affected:0（不是错误）" 0 '"affected":0' -- \
  L db write --instance app --collection items --op update --filter '{"_id":999}' --update '{"$set":{"x":1}}'
assert "3.6 delete one → affected:1" 0 '"affected":1' -- \
  L db write --instance app --collection items --op delete --filter '{"_id":4}'

# 3.7 聚合管道原样下发：$match + $group 由服务端解释，插件不拆阶段名
assert "3.7 aggregate \$group 汇总为 1 份文档" 0 '"document_count":1' -- \
  L db aggregate --instance app --collection items \
  --pipeline '{"$match":{"tag":"t1"}}' --pipeline '{"$group":{"_id":null,"total":{"$sum":"$n"}}}'
out="$(L db aggregate --instance app --collection items \
  --pipeline '{"$group":{"_id":null,"total":{"$sum":"$n"}}}' 2>/dev/null)"
if [[ "$out" == *'"total":6'* ]]; then
  ok "3.8 聚合结果内容正确（sum(n)=1+2+3=6，整数求和不丢精度）"
else
  bad "3.8 聚合结果内容" "$(printf '%s' "$out" | head -c 400)"
fi
# 3.9 管道的阶段顺序由调用方决定，服务端照办：$sort 在前时的第一份必须是 n=1
assert "3.9 aggregate \$sort 生效（第一份 n=1）" 0 '"documents":[{"_id":1' -- \
  L db aggregate --instance app --collection items --pipeline '{"$sort":{"n":1}}'

# ---------- 4. 目标系统错误原文（不改写、不加前缀） ----------
section "4. 目标系统错误原文（不改写、不加前缀）"
out="$(L db query --instance app --collection items --filter '{"$bogus":1}' 2>/dev/null)"
if [[ "$out" == *'"ok":false'* && "$out" == *"unknown top level operator"* ]]; then
  ok "4.1 坏操作符 → 服务端原文（unknown top level operator）"
else
  bad "4.1 坏操作符原文" "$(printf '%s' "$out" | head -c 600)"
fi
if [[ "$out" == *"db-mongo: "* || "$out" == *"GENERIC: "* ]]; then
  bad "4.2 message 无插件名/代号前缀" "$(printf '%s' "$out" | head -c 600)"
else
  ok "4.2 message 无插件名/代号前缀"
fi

# ---------- 4.5 错误分类（ADR-076：只按驱动错误类型/错误号判定） ----------
section "4.5 错误分类（类别只由驱动类型/错误号决定）"

# 4.5.1 语义错（服务端 2 = BadValue）→ GENERIC，不是"连不上"也不是"没权限"
out="$(L db query --instance app --collection items --filter '{"$bogus":1}' 2>/dev/null)"; code=$?
if [[ "$code" == "1" && "$out" == *'"code":"GENERIC"'* ]]; then
  ok "[E1:$BACKEND] 4.5.1 语义错 → exit 1 GENERIC"
else
  bad "4.5.1 语义错 → exit 1 GENERIC" "exit=$code | $(printf '%s' "$out" | head -c 500)"
fi

# 4.5.2 超时 → 6：Mongo 没有 pg_sleep / SLEEP / BLPOP 那样"文档里就有的慢语句"，
# 但服务端自带 failCommand failpoint（MongoDB 自己测慢路径用的），可以让 find 阻塞固定毫秒。
# 前提是 mongod 以 `--setParameter enableTestCommands=1` 起、并给一个 cluster 权限账号
# （MONGO_ADMIN_DSN）。缺任一条件 → SKIP 并写原因，不冒充 PASS。
if [[ -n "${MONGO_ADMIN_DSN:-}" && -x "$WORK/mongofail$exe" ]]; then
  if "$WORK/mongofail$exe" -uri "$MONGO_ADMIN_DSN" -command find -block-ms 8000 -times 1 >/dev/null 2>&1; then
    t0=$(date +%s)
    out="$(L db query --instance app --collection items --filter '{"_id":1}' --timeout 2s 2>/dev/null)"; code=$?
    t1=$(date +%s); elapsed=$((t1 - t0))
    "$WORK/mongofail$exe" -uri "$MONGO_ADMIN_DSN" -off >/dev/null 2>&1 || true
    # 超时必须在 2s 附近返回，而不是等服务端那 8s：既判类别也判"真的按契约到点返回"
    if [[ "$code" == "6" && "$out" == *'"code":"TIMEOUT"'* && "$elapsed" -le 6 ]]; then
      ok "[E6:$BACKEND] 4.5.2 超时 → exit 6 TIMEOUT（${elapsed}s 返回，服务端被拖 8s）"
    else
      bad "4.5.2 超时 → exit 6 TIMEOUT" "exit=$code elapsed=${elapsed}s | $(printf '%s' "$out" | head -c 400)"
    fi
  else
    skip "4.5.2 超时 → exit 6 TIMEOUT" "failpoint 不可用（服务端未开 enableTestCommands，或 MONGO_ADMIN_DSN 无 cluster 权限）"
  fi
else
  skip "4.5.2 超时 → exit 6 TIMEOUT" "未提供 MONGO_ADMIN_DSN（failpoint 需要管理账号）"
fi

# 4.5.3 授权拒绝 → 7：只读角色账号撞真实权限检查（服务端 13 = Unauthorized）
if [[ -n "$LOW_DSN" ]]; then
  out="$(L db write --instance low --collection items --op insert --documents '{"_id":900,"n":900}' 2>/dev/null)"; code=$?
  if [[ "$code" == "7" && "$out" == *'"code":"AUTHORIZATION_FAILED"'* ]]; then
    ok "[E7:$BACKEND] 4.5.3 授权拒绝 → exit 7 AUTHORIZATION_FAILED"
  else
    bad "4.5.3 授权拒绝 → exit 7" "exit=$code | $(printf '%s' "$out" | head -c 500)"
  fi
else
  skip "4.5.3 授权拒绝 → exit 7" "未提供只读账号 DSN"
fi

# 4.5.4 认证失败 → 5：口令错是"连不上"（服务端 18 = AuthenticationFailed）
if [[ -n "$BAD_DSN" ]]; then
  out="$(L db query --instance badauth --collection items --filter '{}' 2>/dev/null)"; code=$?
  if [[ "$code" == "5" && "$out" == *'"code":"CONNECT_FAILED"'* ]]; then
    ok "[E5:$BACKEND] 4.5.4 口令错 → exit 5 CONNECT_FAILED"
  else
    bad "4.5.4 口令错 → exit 5" "exit=$code | $(printf '%s' "$out" | head -c 500)"
  fi
else
  skip "4.5.4 口令错 → exit 5" "未提供错口令 DSN"
fi

# ---------- 5. 结构自述（db.schema = 集合 + 索引） ----------
section "5. db.schema（文档库的结构自述是索引，不是列）"
out="$(L db schema --instance app 2>/dev/null)"
if [[ "$out" == *'"name":"items"'* ]]; then
  ok "5.1 集合清单含 items"
else
  bad "5.1 集合清单" "$(printf '%s' "$out" | head -c 500)"
fi
if [[ "$out" == *'"_id_"'* && "$out" == *'"keys":{"_id":1}'* ]]; then
  ok "5.2 索引自述含 _id_ 及其 keys（_id_ 索引不回报 unique 字段，唯一性由集合保证）"
else
  bad "5.2 索引自述" "$(printf '%s' "$out" | head -c 500)"
fi

# ---------- 6. 协议契约 ----------
section "6. Agent 协议契约"
out="$(L db query --instance app --collection items --filter '{}' 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "6.1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "6.1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == '{"envelope_version":1,'* ]]; then ok "6.2 信封首键 envelope_version"; else bad "6.2 envelope_version" "$(printf '%s' "$out" | head -c 120)"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *'"plugin":"db-mongo"'* ]]; then ok "6.3 instance/plugin 定位"; else bad "6.3 定位字段" "$(printf '%s' "$out" | head -c 600)"; fi
out="$(L db query --instance app --collection items --filter '{"$bogus":1}' 2>/dev/null)"
if [[ "$out" == *'"instance":"app"'* ]]; then ok "6.4 失败信封同样带定位"; else bad "6.4 失败信封定位" "$(printf '%s' "$out" | head -c 600)"; fi

# ---------- 7. 清理 ----------
section "7. 清理"
assert "7.1 清空集合（显式 filter {}）" 0 '"affected":3' -- \
  L db write --instance app --collection items --op delete --many --filter '{}'

# ---------- 汇总 ----------
printf '\n\033[1m====== 结果（%s）======\033[0m\n' "$BACKEND"
printf '  PASS: %d\n  FAIL: %d\n  SKIP: %d\n' "$pass" "$fail" "$skipped"
if [[ "$fail" -gt 0 ]]; then printf '\n\033[31m验收未通过\033[0m\n'; exit 1; fi
printf '\n\033[32m验收通过：db-mongo 与真实 MongoDB 闭环\033[0m\n'
