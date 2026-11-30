#!/usr/bin/env bash
# loom 真实后端冒烟验收（PostgreSQL / MySQL / Redis）——CI 用，也可本机跑。
#
# 与 acceptance-db.sh 的分工：
#   acceptance-db.sh 是"完整客户端"验收（方言细节多，sqlite/redis 两模式）；
#   本脚本只做**真实后端的最小闭环**：连上、读、写、错误原文、协议契约。
#   它存在的理由是 CI：有 services 容器时把"代码+单测绿"升级成"真连真跑"。
#
# 用法：
#   bash scripts/acceptance-backend.sh postgres   # 需要 PG_DSN
#   bash scripts/acceptance-backend.sh mysql      # 需要 MYSQL_DSN（go-sql-driver DSN）
#   bash scripts/acceptance-backend.sh redis      # 需要 REDIS_DSN
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

DRIVER="${1:-}"
case "$DRIVER" in
  postgres) DSN="${PG_DSN:?需要 PG_DSN，如 postgres://user:pass@127.0.0.1:5432/db?sslmode=disable}" ;;
  mysql)    DSN="${MYSQL_DSN:?需要 MYSQL_DSN，如 user:pass@tcp(127.0.0.1:3306)/db?parseTime=true}" ;;
  redis)    DSN="${REDIS_DSN:?需要 REDIS_DSN，如 redis://127.0.0.1:6379/0}" ;;
  *) echo "用法: $0 <postgres|mysql|redis>"; exit 2 ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

WORK="$ROOT/dist/acceptance-$DRIVER"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  \033[32mPASS\033[0m %-46s %s\n' "$1" "${2:-}"; }
# bad 同时在 GitHub Actions 上发一条 annotation：CI 里失败原因不必翻日志就能看见
# （Actions 只对 ::error:: 行做标注，普通 stdout 要登录后才能读）。
bad() {
  fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %-46s %s\n' "$1" "$2"
  if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
    printf '::error title=%s::%s\n' "$1" "$(printf '%s' "${2:-}" | tr '\n' ' ' | head -c 1000)"
  fi
}
section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

# assert <desc> <want_exit> <want_substr> -- <cmd...>
assert() {
  local desc="$1" want_exit="$2" want="$3"; shift 3; [[ "${1:-}" == "--" ]] && shift
  local out code lines
  out="$("$@" 2>/dev/null)"; code=$?
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 160)"; return
  fi
  if [[ -n "$want" && "$out" != *"$want"* ]]; then
    bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 160)"; return
  fi
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 70)"
}

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + db-$DRIVER）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
(cd "plugins/db-$DRIVER" && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-db-$DRIVER" .) \
  || { echo "db-$DRIVER 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "$DRIVER"

# ---------- 1. 配置（无任何策略文件：授权归目标账号） ----------
cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: db-$DRIVER
    config:
      dsn: "$DSN"
EOF
L() { "$BIN" --home "$WORK" "$@"; }

# ---------- 2. 读 ----------
section "2. 读通道"
if [[ "$DRIVER" == "redis" ]]; then
  L db write --instance app --sql "SET lo:ci hello" >/dev/null 2>&1
  assert "2.1 GET 读回" 0 '"rows":[["hello"]]' -- L db query --instance app --sql "GET lo:ci"
else
  assert "2.1 SELECT 1 → columns+rows" 0 '"row_count":1' -- L db query --instance app --sql "SELECT 1 AS one"
  assert "2.2 空结果集 rows 是 []" 0 '"rows":[]' -- L db query --instance app --sql "SELECT 1 WHERE 1=0"
fi

# ---------- 3. 写 ----------
section "3. 写通道（affected 真实变更行数）"
if [[ "$DRIVER" == "redis" ]]; then
  assert "3.1 SET → affected:1" 0 '"affected":1' -- L db write --instance app --sql "SET lo:a 1"
  assert "3.2 多命令批 → affected:2" 0 '"affected":2' -- L db write --instance app --sql "SET lo:x 1
SET lo:y 2"
else
  assert "3.1 DROP 残余表（幂等准备）" 0 '"ok":true' -- L db write --instance app --sql "DROP TABLE IF EXISTS loom_ci"
  assert "3.2 CREATE TABLE" 0 '"ok":true' -- L db write --instance app --sql "CREATE TABLE loom_ci (id INT PRIMARY KEY, note VARCHAR(50))"
  assert "3.3 INSERT → affected:1" 0 '"affected":1' -- L db write --instance app --sql "INSERT INTO loom_ci (id, note) VALUES (1, 'hello')"
  assert "3.4 写后读回（数据真的落库）" 0 '"rows":[[1]]' -- L db query --instance app --sql "SELECT COUNT(*) FROM loom_ci WHERE note='hello'"
fi

# ---------- 4. 错误原文保真（N16） ----------
section "4. 目标系统错误原文（不改写、不加前缀）"
if [[ "$DRIVER" == "redis" ]]; then
  out="$(L db write --instance app --sql "SET onlykey" 2>/dev/null)"
  if [[ "$out" == *'"ok":false'* && "$out" == *"wrong number of arguments"* ]]; then
    ok "4.1 坏参数 → 目标系统原文"
  else
    bad "4.1 坏参数原文" "$(printf '%s' "$out" | head -c 160)"
  fi
else
  out="$(L db query --instance app --sql "SELECT * FROM loom_no_such_table" 2>/dev/null)"
  if [[ "$out" == *'"ok":false'* && "$out" == *"exist"* ]]; then
    ok "4.1 表不存在 → 原文（含 exist）"
  else
    bad "4.1 表不存在原文" "$(printf '%s' "$out" | head -c 160)"
  fi
  # message 里不得出现插件名或错误码前缀（错误由 code 表达类别，由 message 保留原文）
  if [[ "$out" == *"db-$DRIVER: "* || "$out" == *"GENERIC: "* ]]; then
    bad "4.2 message 无插件名/代号前缀" "$(printf '%s' "$out" | head -c 160)"
  else
    ok "4.2 message 无插件名/代号前缀"
  fi
fi

# ---------- 5. 协议契约 ----------
section "5. Agent 协议契约"
if [[ "$DRIVER" == "redis" ]]; then
  PROBE_SQL="PING"; BAD_SQL="SET onlykey"
else
  PROBE_SQL="SELECT 1"; BAD_SQL="SELECT * FROM loom_no_such_table"
fi
out="$(L db query --instance app --sql "$PROBE_SQL" 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "5.1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "5.1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == '{"envelope_version":1,'* ]]; then ok "5.2 信封首键 envelope_version"; else bad "5.2 envelope_version" "$(printf '%s' "$out" | head -c 120)"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *"\"plugin\":\"db-$DRIVER\""* ]]; then ok "5.3 instance/plugin 定位"; else bad "5.3 定位字段" "$(printf '%s' "$out" | head -c 160)"; fi
out="$(L db write --instance app --sql "$BAD_SQL" 2>/dev/null)"
if [[ "$out" == *'"instance":"app"'* ]]; then ok "5.4 失败信封同样带定位"; else bad "5.4 失败信封定位" "$(printf '%s' "$out" | head -c 160)"; fi

# ---------- 6. 清理 ----------
section "6. 清理"
if [[ "$DRIVER" == "redis" ]]; then
  L db write --instance app --sql "DEL lo:ci
DEL lo:a
DEL lo:x
DEL lo:y" >/dev/null 2>&1 || true
  ok "6.1 清理测试键"
else
  assert "6.1 DROP TABLE" 0 '"ok":true' -- L db write --instance app --sql "DROP TABLE IF EXISTS loom_ci"
fi

# ---------- 汇总 ----------
printf '\n\033[1m====== 结果（%s）======\033[0m\n' "$DRIVER"
printf '  PASS: %d\n  FAIL: %d\n' "$pass" "$fail"
if [[ "$fail" -gt 0 ]]; then printf '\n\033[31m验收未通过\033[0m\n'; exit 1; fi
printf '\n\033[32m验收通过：db-%s 与真实后端闭环\033[0m\n' "$DRIVER"
