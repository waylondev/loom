#!/usr/bin/env bash
# loom 「完整 CLI 客户端」验收脚本（DB 能力）
#
# 验收口径：agent 能否把 loom 当作**完整数据库客户端**使用——
#   A 连接   真实连接、缺参/坏地址的可判错误
#   B DDL    建表/建索引/改结构/删表（策略放行时）
#   C DML    INSERT/UPDATE/DELETE、多语句、affected 准确
#   D 查询   SELECT、db.schema、结果形状
#   E 原子性 多语句失败整体回滚
#   F 安全   默认只读、策略粒度、越界 DDL 永久拒、读通道拒写、跨实例隔离
#   G 协议   stdout 单行 JSON、exit_code 恒等、失败带 instance/plugin 定位
#
# 用法：bash scripts/acceptance-db.sh [sqlite|redis]
#   默认 sqlite（零外部依赖，开箱可跑）
#   redis 需要 REDIS_DSN 环境变量指向可达 Redis（如 redis://127.0.0.1:6379/0）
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
BIN="$WORK/loom$( [[ "$(uname -s)" == MINGW* || "$(uname -s)" == MSYS* ]] && echo .exe )"
PLUGDIR="$WORK/plugins"
DBFILE="$WORK/app.db"

pass=0; fail=0
ok()   { pass=$((pass+1)); printf '  \033[32mPASS\033[0m %-52s %s\n' "$1" "${2:-}"; }
bad()  { fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %-52s %s\n' "$1" "$2"; }

# assert <desc> <want_exit> <want_substr> -- <cmd...>
assert() {
  local desc="$1" want_exit="$2" want="$3"; shift 3; [[ "${1:-}" == "--" ]] && shift
  local out code lines
  out="$("$@" 2>/dev/null)"; code=$?
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 150)"; return
  fi
  if [[ -n "$want" && "$out" != *"$want"* ]]; then
    bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 150)"; return
  fi
  # 协议：stdout 必须是单行 JSON（wc -l 为 0 表示无换行结尾，即单行）
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 78)"
}

section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

# ---------- 准备 ----------
section "0. 构建（宿主 + 插件）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
if [[ "$MODE" == "redis" ]]; then
  (cd plugins/db-redis && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-db-redis$([[ "$BIN" == *.exe ]] && echo .exe)" .) \
    || { echo "db-redis 构建失败"; exit 1; }
else
  (cd plugins/db-file && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-db-file$([[ "$BIN" == *.exe ]] && echo .exe)" .) \
    || { echo "db-file 构建失败"; exit 1; }
fi
echo "  宿主: $(du -h "$BIN" | cut -f1)   模式: $MODE"

# 配置 + 实例
if [[ "$MODE" == "redis" ]]; then
  DSN="${REDIS_DSN:-redis://127.0.0.1:6379/0}"
  PLUGIN="db-redis"; WRITE_CAP="db:redis"
  cat > "$WORK/config.yaml" <<YAML
version: 1
instances:
  app:
    plugin: $PLUGIN
    config:
      dsn: "$DSN"
YAML
else
  "$PLUGDIR/loom-plugin-db-file.exe" initdb "$DBFILE" >/dev/null 2>&1 || "$PLUGDIR/loom-plugin-db-file" initdb "$DBFILE" >/dev/null
  cat > "$WORK/config.yaml" <<YAML
version: 1
instances:
  app:
    plugin: db-file
    config:
      dsn: "$DBFILE"
  other:
    plugin: db-file
    config:
      dsn: "$DBFILE"
YAML
fi

L() { "$BIN" --home "$WORK" "$@"; }
POLICY="$WORK/write-policy.yaml"

# ---------- A 连接 ----------
section "A. 连接与错误可判性"
assert "A1 缺少 instance → BAD_ARGUMENT(2)" 2 "BAD_ARGUMENT" -- "$BIN" --home "$WORK" db query --sql "SELECT 1"
assert "A2 未知 instance → UNKNOWN_INSTANCE(2)" 2 "UNKNOWN_INSTANCE" -- "$BIN" --home "$WORK" db query --instance ghost --sql "SELECT 1"
if [[ "$MODE" == "redis" ]]; then
  # 坏地址：改 dsn 指向不可达端口
  sed -i.bak 's#redis://[^"]*#redis://127.0.0.1:1/0#' "$WORK/config.yaml" 2>/dev/null || \
    perl -pi -e 's#redis://[^"]*#redis://127.0.0.1:1/0#' "$WORK/config.yaml"
  assert "A3 不可达 Redis → CONNECT_FAILED(5)" 5 "CONNECT_FAILED" -- "$BIN" --home "$WORK" db query --instance app --sql "GET k"
  mv "$WORK/config.yaml.bak" "$WORK/config.yaml" 2>/dev/null || true
fi

# ---------- F1 默认只读（无策略文件） ----------
section "F. 安全：默认只读与策略粒度"
rm -f "$POLICY"
assert "F1 无策略 → INSERT 拒 READONLY_VIOLATION(3)" 3 "READONLY_VIOLATION" -- L db write --instance app --sql "INSERT INTO users (name) VALUES ('x')"
assert "F2 无策略 → CREATE 拒(3)" 3 "READONLY_VIOLATION" -- L db write --instance app --sql "CREATE TABLE t0 (id INT)"
assert "F3 只读下 SELECT 仍可用" 0 '"ok":true' -- L db query --instance app --sql "SELECT 1 AS n"

# 放行 DML
cat > "$POLICY" <<'YAML'
version: 1
allow:
  - service: db.write
    instance: app
    operations: [INSERT, UPDATE, DELETE]
YAML

# ---------- C DML ----------
section "C. DML 与 affected 准确性"
assert "C1 INSERT 单条 → affected:1" 0 '"affected":1' -- L db write --instance app --sql "INSERT INTO users (name) VALUES ('alice')"
assert "C2 INSERT 多行 VALUES → affected:2" 0 '"affected":2' -- L db write --instance app --sql "INSERT INTO users (name) VALUES ('bob'), ('carol')"
assert "C3 多语句 INSERT → affected:2（ADR-022 回归）" 0 '"affected":2' -- L db write --instance app --sql "INSERT INTO users (name) VALUES ('dave'); INSERT INTO users (name) VALUES ('erin')"
assert "C4 UPDATE → affected:1" 0 '"affected":1' -- L db write --instance app --sql "UPDATE users SET name='ALICE' WHERE name='alice'"
assert "C5 DELETE → affected:1" 0 '"affected":1' -- L db write --instance app --sql "DELETE FROM users WHERE name='erin'"

# ---------- D 查询 ----------
section "D. 查询与结果形状"
assert "D1 SELECT 返回 columns/rows" 0 '"columns"' -- L db query --instance app --sql "SELECT id, name FROM users ORDER BY id"
assert "D2 db.schema 返回表清单" 0 '"tables"' -- L db schema --instance app
assert "D3 聚合查询" 0 '"row_count":1' -- L db query --instance app --sql "SELECT COUNT(*) AS n FROM users"

# ---------- F2 策略粒度 ----------
assert "F4 策略只放 DML → CREATE 仍拒(3)" 3 "READONLY_VIOLATION" -- L db write --instance app --sql "CREATE TABLE t1 (id INT)"
assert "F5 读通道跑写语句 → 拒(3)" 3 "READONLY_VIOLATION" -- L db query --instance app --sql "INSERT INTO users (name) VALUES ('z')"
assert "F6 跨实例隔离（other 未授权） → 拒(3)" 3 "READONLY_VIOLATION" -- L db write --instance other --sql "INSERT INTO users (name) VALUES ('y')"

# ---------- B DDL ----------
section "B. DDL（策略放行后）"
cat > "$POLICY" <<'YAML'
version: 1
allow:
  - service: db.write
    instance: app
    operations: [INSERT, UPDATE, DELETE, CREATE, ALTER, DROP, TRUNCATE]
YAML
assert "B1 CREATE TABLE → 成功" 0 '"ok":true' -- L db write --instance app --sql "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT, tags TEXT)"
assert "B2 CREATE INDEX → 成功" 0 '"ok":true' -- L db write --instance app --sql "CREATE INDEX idx_notes_body ON notes (body)"
assert "B3 ALTER TABLE ADD COLUMN → 成功" 0 '"ok":true' -- L db write --instance app --sql "ALTER TABLE notes ADD COLUMN score INTEGER"
assert "B4 新表可写入（结构变更生效）" 0 '"affected":1' -- L db write --instance app --sql "INSERT INTO notes (body, score) VALUES ('hello', 10)"
assert "B5 新列可查询" 0 '"columns":["body","score"]' -- L db query --instance app --sql "SELECT body, score FROM notes"

# ---------- E 原子性 ----------
section "E. 多语句原子性"
assert "E1 第 2 条主键冲突 → 整体失败（非 0）" 1 "write failed" -- L db write --instance app --sql "INSERT INTO notes (id, body) VALUES (900, 'ok-first'); INSERT INTO notes (id, body) VALUES (900, 'dup')"
assert "E2 第 1 条已回滚（无残留）" 0 '"rows":[[0]]' -- L db query --instance app --sql "SELECT COUNT(*) FROM notes WHERE id=900"

# ---------- F3 DDL 越界永久拒 ----------
section "F. 安全：DDL 越界对象永久拒绝（即便已放行 CREATE）"
assert "F7 CREATE FUNCTION → 永久拒(3)" 3 "DDL object not allowed" -- L db write --instance app --sql "CREATE FUNCTION f() RETURNS int"
assert "F8 DROP DATABASE → 永久拒(3)" 3 "DDL object not allowed" -- L db write --instance app --sql "DROP DATABASE prod"
assert "F9 GRANT → 永久拒(3)" 3 "READONLY_VIOLATION" -- L db write --instance app --sql "GRANT ALL ON notes TO other"
assert "F10 代码执行（DO/CALL） → 永久拒(3)" 3 "READONLY_VIOLATION" -- L db write --instance app --sql "DO $$ BEGIN DELETE FROM notes; END $$"

# ---------- B' DROP ----------
assert "B6 DROP TABLE → 成功" 0 '"ok":true' -- L db write --instance app --sql "DROP TABLE notes"
assert "B7 DROP 后查询该表 → GENERIC(1)（不是连接错）" 1 '"code":"GENERIC"' -- L db query --instance app --sql "SELECT * FROM notes"

# ---------- G 协议 ----------
section "G. Agent 协议契约"
# exit_code 与进程退出码恒等（用失败用例验证）
out="$(L db write --instance app --sql "CREATE FUNCTION g() RETURNS int" 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "G1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "G1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *'"plugin":'*'"'* ]]; then ok "G2 失败信封带 instance/plugin 定位"; else bad "G2 失败信封定位" "$out"; fi
# stdout 纯净性已在 assert 中逐条断言（每条须单行）

# ---------- 汇总 ----------
printf '\n\033[1m====== 结果 ======\033[0m\n'
printf '  PASS: %d\n  FAIL: %d\n' "$pass" "$fail"
if [[ "$fail" -gt 0 ]]; then
  printf '\n\033[31m验收未通过\033[0m\n'; exit 1
fi
printf '\n\033[32m验收通过：loom 可作为完整 DB 客户端（模式 %s）\033[0m\n' "$MODE"
