#!/usr/bin/env bash
# loom db.schema 信封上限的可复现夹具（ADR-102）——零外部依赖，CI 与本机都能跑。
#
# 存在的理由：ADR-102 的结论（"1 MiB 上限、超限按整表截断、如实给 truncated + warnings"）
# 当初是在云端 PG 上手工造了 250 张 × 101 列验出来的，验完就 DROP 了。
# 手工造数 = 下次只能"信我说过"，违背本项目"证据可复现"的口径。
#
# 口径：被验的是**上限逻辑**（trimTables + 信封自述），五个 db 驱动各有一份同构实现；
# 这里用 `db:file`（SQLite，纯 Go 驱动、无需服务端）做可重复取证，
# PG/MySQL/Oracle 的真机记录见 ADR-102 与 docs/09 #15。
#
# 用法：
#   bash scripts/acceptance-schema-cap.sh            # 300 张 × 101 列（默认）
#   TABLES=200 COLS=60 bash scripts/acceptance-schema-cap.sh
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

TABLES="${TABLES:-300}"
COLS="${COLS:-100}"
BATCH="${BATCH:-20}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

# Windows（Git Bash）下 Go 需要 D:/... 形式路径。
winpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

WORK="$(winpath "$ROOT/dist/acceptance-schema-cap")"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

PLUG_EXT=""
[[ "${OS:-}" == "Windows_NT" ]] && PLUG_EXT=".exe"

source "$ROOT/scripts/lib-assert.sh"

L() { "$BIN" --home "$WORK" "$@"; }

# envelope_bytes <desc>：把一条命令的 stdout 字节数报出来（信封总字节，含固定字段开销）。
envelope_bytes() {
  local desc="$1"; shift
  local out; out="$("$@" 2>/dev/null)"
  printf '%s' "$out" | wc -c | tr -d ' '
}

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + db:file）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
(cd plugins/db-file && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-db-file$PLUG_EXT" .) \
  || { echo "db:file 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "db:file"

cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  big:
    plugin: db:file
    config:
      dsn: "$WORK/big.db"
  small:
    plugin: db:file
    config:
      dsn: "$WORK/small.db"
EOF
BACKEND=file
ok "1.1 配置就绪" "big（大 schema）/ small（对照组）"

# ---------- 1. 造大 schema ----------
section "1. 造 $TABLES 张 × $COLS 列（每列名 30+ 字符，逼出 MB 级信封）"
# 列名/类型都故意偏长：短名会把表数需求抬到几千张，脚本跑不完；
# 这一组参数与 ADR-102 的手工夹具同量级（每表 ≈6.4 KB JSON，160 张就过 1 MiB）。
for start in $(seq 1 "$BATCH" "$TABLES"); do
  sql=""
  for t in $(seq "$start" $((start + BATCH - 1))); do
    (( t > TABLES )) && break
    cols=""
    for c in $(seq 0 $((COLS - 1))); do
      printf -v cn "column_with_long_name_%03d_abcdefghijkl" "$c"
      cols+=", $cn TEXT"
    done
    sql+="CREATE TABLE schema_cap_table_$(printf '%04d' "$t") (id INTEGER$cols);"$'\n'
  done
  "$BIN" --home "$WORK" db write --instance big --sql "$sql" >/dev/null 2>"$WORK/write.err" \
    || { echo "造数失败（第 $start 批）："; cat "$WORK/write.err"; exit 1; }
done
assert "1.2 表数落库（$TABLES 张）" 0 "[[$TABLES]]" -- \
  L db query --instance big --sql "select count(*) from sqlite_master where type='table'"

# ---------- 2. 对照组：小 schema 不截断 ----------
section "2. 对照组（小 schema 不标截断）"
assert "2.1 造第 1 张小表" 0 '"ok":true' -- \
  L db write --instance small --sql "CREATE TABLE a(id INTEGER)"
assert "2.2 造第 2 张小表" 0 '"ok":true' -- \
  L db write --instance small --sql "CREATE TABLE b(id INTEGER)"
assert "2.3 small → truncated:false" 0 '"truncated":false' -- L db schema --instance small
assert "2.4 small 不带截断告警" 0 '!字节上限' -- L db schema --instance small

# ---------- 3. 大 schema 截断自述 ----------
section "3. 大 schema：截断且说清"
assert "3.1 big → truncated:true" 0 '"truncated":true' -- L db schema --instance big
assert "3.2 告警写明字节上限" 0 '字节上限' -- L db schema --instance big
assert "3.3 告警写明保留数与总数" 0 "张表，其余已省略" -- L db schema --instance big
assert "3.4 告警给下一步（db.query）" 0 'db.query' -- L db schema --instance big
assert "3.5 仍返回 tables 数组（不是空信封）" 0 '"tables":[{"' -- L db schema --instance big

# 信封总字节：数组口径 1 MiB，加上 columns 固定开销仍在 1.05 MiB 内（ADR-102 代价一节）。
BYTES="$(envelope_bytes "big schema" L db schema --instance big)"
if [[ -z "$BYTES" ]]; then
  bad "3.6 信封字节可测" "没拿到输出"
elif (( BYTES > 1150000 )); then
  bad "3.6 信封 ≤ 1.15 MB" "实得 ${BYTES} B"
else
  ok "3.6 信封 ≤ 1.15 MB" "${BYTES} B"
fi

# 截断点必须真的在 1 MiB 附近：留得太少（<50 张）说明预算算错，留得太多（>250 张）说明没生效。
KEPT="$("$BIN" --home "$WORK" db schema --instance big 2>/dev/null \
  | tr ',' '\n' | grep -c '"name":"schema_cap_table_')"
if (( KEPT >= 50 && KEPT <= 250 )); then
  ok "3.7 保留表数与 1 MiB 相称" "$KEPT 张"
else
  bad "3.7 保留表数与 1 MiB 相称" "实得 $KEPT 张（应落在 50–250）"
fi

# ---------- 4. 正常路径不回归 ----------
section "4. 不回归"
assert "4.1 db.query 信封不变（truncated:false / row_limit）" 0 '"truncated":false' -- \
  L db query --instance big --sql "select 1 as one"
assert "4.2 db.query 单行 JSON 且 ok" 0 '"ok":true' -- \
  L db query --instance big --sql "select 1 as one"

lib_summary "db.schema 信封上限（$BACKEND）" "ADR-102 可复现：超限按整表截断、自述保留数/总数/下一步"
