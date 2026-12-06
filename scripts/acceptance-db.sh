#!/usr/bin/env bash
# loom 「完整 CLI 客户端」验收脚本（DB 能力）
#
# 验收口径（ADR-027/028/029）：
#   A 连接    真实连接、缺参/坏地址的可判错误
#   B 完整能力 无任何策略文件即可 DDL / DML / 索引 / 触发器体 / 多语句 / 显式事务
#   C 结果形态 db.query=columns+rows、db.write=affected；空结果集是 [] 不是 null
#   D 错误原文 目标系统报错逐字进信封，不加插件名前缀、不加类别前缀
#   E 无授权层 宿主源码无 guard/policy；flag 无法提权；读通道不按动词拦写
#   F 协议    stdout 单行 JSON、exit_code 恒等、失败带 instance/plugin 定位
#
# 用法：bash scripts/acceptance-db.sh [sqlite|redis]
#   默认 sqlite（零外部依赖，开箱可跑）
#   redis 需要 REDIS_DSN 指向可达 Redis（如 redis://127.0.0.1:6379/0）
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

MODE="${1:-sqlite}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1

export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

# Windows（Git Bash）下 Go 程序需要 D:/... 形式路径
winpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

WORK="$(winpath "$ROOT/dist/acceptance")"
EXE=""; [[ "$(uname -s)" == MINGW* || "$(uname -s)" == MSYS* ]] && EXE=".exe"
BIN="$WORK/loom$EXE"
PLUGDIR="$WORK/plugins"
DBFILE="$WORK/app.db"

pass=0; fail=0
ok()   { pass=$((pass+1)); printf '  \033[32mPASS\033[0m %-50s %s\n' "$1" "${2:-}"; }
bad()  { fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %-50s %s\n' "$1" "$2"
         # CI 下同时发 check-run annotation：job 日志下载要 token，annotation 匿名可读
         [[ -n "${GITHUB_ACTIONS:-}" ]] && printf '::error::%s | %s\n' "$1" "$2"
         return 0; }

# assert <desc> <want_exit> <want_substr> -- <cmd...>
# want_substr 以 '!' 开头表示"必须不含该子串"
assert() {
  local desc="$1" want_exit="$2" want="$3"; shift 3; [[ "${1:-}" == "--" ]] && shift
  local out code lines
  out="$("$@" 2>/dev/null)"; code=$?
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 150)"; return
  fi
  if [[ -n "$want" ]]; then
    if [[ "$want" == !* ]]; then
      if [[ "$out" == *"${want#!}"* ]]; then
        bad "$desc" "must NOT contain '${want#!}' | $(printf '%s' "$out" | head -c 150)"; return
      fi
    elif [[ "$out" != *"$want"* ]]; then
      bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 150)"; return
    fi
  fi
  # 协议：stdout 必须是单行 JSON（wc -l 为 0 表示无换行结尾，即单行）
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 74)"
}

section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

# ---------- 准备 ----------
section "0. 构建（宿主 + 插件）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
if [[ "$MODE" == "redis" ]]; then
  (cd plugins/db-redis && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-db-redis$EXE" .) \
    || { echo "db-redis 构建失败"; exit 1; }
else
  (cd plugins/db-file && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-db-file$EXE" .) \
    || { echo "db-file 构建失败"; exit 1; }
fi
SIZE="$(du -h "$BIN" | cut -f1)"
echo "  宿主: $SIZE   模式: $MODE"
if [[ "$(du -k "$BIN" | cut -f1)" -lt 10240 ]]; then
  ok "0.1 空载体积 <10MB" "$SIZE"
else
  bad "0.1 空载体积 <10MB" "$SIZE"
fi

# 配置 + 实例（**没有任何策略文件**——授权归目标账号）
if [[ "$MODE" == "redis" ]]; then
  DSN="${REDIS_DSN:-redis://127.0.0.1:6379/0}"
  printf '%s\n' 'version: 1' 'instances:' '  app:' '    plugin: db-redis' '    config:' "      dsn: \"$DSN\"" > "$WORK/config.yaml"
else
  "$PLUGDIR/loom-plugin-db-file$EXE" initdb "$DBFILE" >/dev/null 2>&1 || true
  printf '%s\n' 'version: 1' 'instances:' '  app:' '    plugin: db-file' '    config:' "      dsn: $(winpath "$DBFILE")" '  other:' '    plugin: db-file' '    config:' "      dsn: $(winpath "$DBFILE")" > "$WORK/config.yaml"
fi

L() { "$BIN" --home "$WORK" "$@"; }

# ---------- A 连接 ----------
section "A. 连接与错误可判性"
assert "A1 缺 --instance → BAD_ARGUMENT(2)" 2 "BAD_ARGUMENT" -- "$BIN" --home "$WORK" db query --sql "SELECT 1"
assert "A2 未知 instance → UNKNOWN_INSTANCE(2)" 2 "UNKNOWN_INSTANCE" -- "$BIN" --home "$WORK" db query --instance ghost --sql "SELECT 1"
assert "A3 缺 --sql → BAD_ARGUMENT(2)" 2 "BAD_ARGUMENT" -- L db write --instance app
if [[ "$MODE" == "redis" ]]; then
  printf '%s\n' '  bad:' '    plugin: db-redis' '    config:' '      dsn: "redis://127.0.0.1:1/0"' >> "$WORK/config.yaml"
  assert "A4 不可达 Redis → CONNECT_FAILED(5)" 5 "CONNECT_FAILED" -- L db query --instance bad --sql "GET k"
fi

# ---------- E 无授权层（结构断言） ----------
section "E. 无宿主授权层（结构断言）"
if [[ -d internal/guard || -d internal/policy ]]; then
  bad "E1 无 internal/guard、internal/policy" "目录仍存在"
else
  ok "E1 无 internal/guard、internal/policy" "已删除"
fi
if grep -rq "READONLY_VIOLATION\|WriteAllowed\|write-policy" --include=*.go internal cmd sdk plugins 2>/dev/null; then
  bad "E2 源码无只读违规码/授权字段" "$(grep -rl "READONLY_VIOLATION\|WriteAllowed\|write-policy" --include=*.go internal cmd sdk plugins | head -3 | tr '\n' ' ')"
else
  ok "E2 源码无只读违规码/授权字段" "clean"
fi
assert "E3 未知 flag 被拒（无 --force 提权路径）" 2 "unknown flag" -- L db write --instance app --force --sql "SELECT 1"

# ---------- B 完整客户端能力 ----------
section "B. 完整客户端能力（无策略文件）"
if [[ "$MODE" == "redis" ]]; then
  assert "B1 SET → affected:1" 0 '"affected":1' -- L db write --instance app --sql "SET lo:accept v"
  assert "B2 GET 读回" 0 '"rows":[["v"]]' -- L db query --instance app --sql "GET lo:accept"
  assert "B3 多命令批（affected=命令条数）" 0 '"affected":2' -- L db write --instance app --sql "SET lo:a 1
SET lo:b 2"
  assert "B4 DEL → affected:1" 0 '"affected":1' -- L db write --instance app --sql "DEL lo:accept"
  assert "B5 db.schema 返回键清单" 0 '"tables"' -- L db schema --instance app
  assert "B6 读通道跑写命令 → 不拦" 0 '"ok":true' -- L db query --instance app --sql "SET lo:viaquery 1"
  assert "B7 目标系统原文（坏参数）" 1 "wrong number of arguments" -- L db write --instance app --sql "SET onlykey"
else
  assert "B1 CREATE TABLE" 0 '"ok":true' -- L db write --instance app --sql "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT, score INTEGER)"
  assert "B2 CREATE INDEX" 0 '"ok":true' -- L db write --instance app --sql "CREATE INDEX idx_notes_body ON notes (body)"
  assert "B3 ALTER TABLE ADD COLUMN" 0 '"ok":true' -- L db write --instance app --sql "ALTER TABLE notes ADD COLUMN tags TEXT"
  assert "B4 INSERT → affected:1" 0 '"affected":1' -- L db write --instance app --sql "INSERT INTO notes (body, score) VALUES ('hello', 10)"
  assert "B5 多语句 INSERT → affected:2（真实总和）" 0 '"affected":2' -- L db write --instance app --sql "INSERT INTO notes (body) VALUES ('m1'); INSERT INTO notes (body) VALUES ('m2')"
  assert "B6 两条都落库（证明未被截断）" 0 '"rows":[[2]]' -- L db query --instance app --sql "SELECT COUNT(*) FROM notes WHERE body IN ('m1','m2')"
  assert "B7 显式事务 BEGIN/COMMIT" 0 '"ok":true' -- L db write --instance app --sql "BEGIN; INSERT INTO notes (body) VALUES ('tx1'); COMMIT"
  assert "B8 事务内写入生效" 0 '"rows":[[1]]' -- L db query --instance app --sql "SELECT COUNT(*) FROM notes WHERE body='tx1'"
  assert "B9 CREATE TRIGGER 复合语句" 0 '"ok":true' -- L db write --instance app --sql "CREATE TRIGGER trg_notes AFTER INSERT ON notes BEGIN UPDATE notes SET score = 99 WHERE id = NEW.id; END"
  L db write --instance app --sql "INSERT INTO notes (body) VALUES ('trig')" >/dev/null 2>&1 || true
  assert "B10 触发器真实生效（score=99）" 0 '"rows":[[99]]' -- L db query --instance app --sql "SELECT score FROM notes WHERE body='trig'"
  assert "B11 PRAGMA（维护语句）" 0 '"ok":true' -- L db write --instance app --sql "PRAGMA user_version = 7"
  assert "B12 DROP TABLE" 0 '"ok":true' -- L db write --instance app --sql "DROP TABLE notes"
fi

# ---------- C 结果形态 ----------
section "C. 结果形态（query=rows，write=affected）"
if [[ "$MODE" != "redis" ]]; then
  assert "C1 db.query 返回 columns+rows" 0 '"columns"' -- L db query --instance app --sql "SELECT name FROM users"
  assert "C2 空结果集 rows 是 [] 不是 null" 0 '"rows":[]' -- L db query --instance app --sql "SELECT name FROM users WHERE 1=0"
  assert "C3 聚合 row_count" 0 '"row_count":1' -- L db query --instance app --sql "SELECT COUNT(*) FROM users"
  assert "C4 db.schema 返回 tables" 0 '"tables"' -- L db schema --instance app
  assert "C4b db.schema 含列定义（ADR-036）" 0 '"name":"id"' -- L db schema --instance app
  assert "C5 DROP 后查询 → GENERIC(1) 原文" 1 "no such table" -- L db query --instance app --sql "SELECT * FROM notes"
  # C6–C7 行数上限（ADR-061）：显式上限 → 读满即停 + 如实标注 truncated；不给上限 → 不截断。
  # 这一格此前只有 db-file 的单测，CLI 面一条断言都没有，等于"声明了但没人验过"。
  L db write --instance app --sql "CREATE TABLE many (id INTEGER PRIMARY KEY)" >/dev/null 2>&1
  L db write --instance app --sql "INSERT INTO many (id) VALUES (1), (2), (3)" >/dev/null 2>&1
  assert "C6 db.query --max-rows 2 → truncated=true" 0 '"truncated":true' -- L db query --instance app --sql "SELECT id FROM many ORDER BY id" --max-rows 2
  assert "C6b --max-rows 2 → row_count=2（不是 3）" 0 '"row_count":2' -- L db query --instance app --sql "SELECT id FROM many ORDER BY id" --max-rows 2
  assert "C7 未给上限 → truncated=false（默认不截断）" 0 '"truncated":false' -- L db query --instance app --sql "SELECT id FROM many ORDER BY id"
fi

# ---------- D 错误原文保真（N16） ----------
section "D. 错误原文保真（N16/ADR-028）"
if [[ "$MODE" != "redis" ]]; then
  out="$(L db query --instance app --sql "SELECT * FROM no_such_table" 2>/dev/null)"
  if [[ "$out" == *'"code":"GENERIC"'* && "$out" == *"no such table"* ]]; then
    ok "D1 表不存在 → GENERIC + 原文" "$(printf '%s' "$out" | head -c 74)"
  else
    bad "D1 表不存在 → GENERIC + 原文" "$(printf '%s' "$out" | head -c 150)"
  fi
  if [[ "$out" == *"db-file:"* || "$out" == *"GENERIC:"* ]]; then
    bad "D2 message 无插件名/代号前缀" "$(printf '%s' "$out" | head -c 150)"
  else
    ok "D2 message 无插件名/代号前缀" "raw"
  fi
  L db write --instance app --sql "INSERT INTO users (id, name) VALUES (9001, 'first')" >/dev/null 2>&1
  out="$(L db write --instance app --sql "INSERT INTO users (id, name) VALUES (9001, 'dup')" 2>/dev/null)"
  if [[ "$out" == *"UNIQUE constraint failed"* ]]; then
    ok "D3 约束冲突原文（含约束名）" "$(printf '%s' "$out" | head -c 74)"
  else
    bad "D3 约束冲突原文" "$(printf '%s' "$out" | head -c 150)"
  fi
fi

# ---------- F 协议契约 ----------
section "F. Agent 协议契约"
out="$(L db query --instance app --sql "SELECT * FROM no_such_table" 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "F1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "F1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *'"plugin":'*'"'* ]]; then ok "F2 失败信封带 instance/plugin 定位"; else bad "F2 失败信封定位" "$(printf '%s' "$out" | head -c 150)"; fi
out="$(L db write --instance app --force --sql "SELECT 1" 2>/dev/null)"
if [[ "$out" == *'"command":"db.write"'* ]]; then ok "F3 cobra 兜底错误信封 command 正确"; else bad "F3 兜底信封 command" "$(printf '%s' "$out" | head -c 150)"; fi

# ---------- 汇总 ----------
printf '\n\033[1m====== 结果 ======\033[0m\n'
printf '  PASS: %d\n  FAIL: %d\n' "$pass" "$fail"
if [[ "$fail" -gt 0 ]]; then
  printf '\n\033[31m验收未通过\033[0m\n'; exit 1
fi
printf '\n\033[32m验收通过：loom 可作为完整 DB 客户端（模式 %s）\033[0m\n' "$MODE"
