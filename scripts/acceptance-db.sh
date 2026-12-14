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

# PASS/FAIL/SKIP/section/assert 统一在 scripts/lib-assert.sh（三个验收脚本共用一份）：
# assert 的 `!子串` 否定语义也随之一份——本脚本原有这条，另两个脚本没有，合并后三处一致。
source "$ROOT/scripts/lib-assert.sh"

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
# ADR-085：薄宿主由依赖方向守，不由字节数守。0.1 断言宿主里没有业务驱动。
if bash scripts/check-host-deps.sh >/dev/null 2>&1; then
  ok "0.1 宿主依赖方向（无业务驱动）" "$SIZE"
else
  bad "0.1 宿主依赖方向（无业务驱动）" "$SIZE"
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
  # ADR-106：affected = 各命令**整数回复**之和（SET 回 OK，没有计数，所以是 0），
  # commands = 实际执行条数。"写了几条"读 commands，affected 在 SET 上本来就是 0。
  assert "B1 SET → commands:1（affected 为整数回复之和，SET 无计数）" 0 '"commands":1' -- L db write --instance app --sql "SET lo:accept v"
  assert "B2 GET 读回" 0 '"rows":[["v"]]' -- L db query --instance app --sql "GET lo:accept"
  assert "B3 多命令批 → commands:2" 0 '"commands":2' -- L db write --instance app --sql "SET lo:a 1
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
  # C4c 是"声明面"而不是"实现面"：agent 只读 `loom schema db.schema` 就知道怎么解析 tables[]，
  # 不必先跑一次看返回。以前 sqlite 只声明 `tables: array`、其余三个驱动声明到
  # `columns: {type: object}` 就断了——opaque 声明在运行期对账里永远查不出。
  assert "C4c db.schema 声明精确到列（tables[].columns[].name/type）" 0 '"required":["name","type"]' -- L schema db.schema
  assert "C5 DROP 后查询 → GENERIC(1) 原文" 1 "no such table" -- L db query --instance app --sql "SELECT * FROM notes"
  # C6–C7 行数上限（ADR-061）：显式上限 → 读满即停 + 如实标注 truncated；不给上限 → 不截断。
  # 这一格此前只有 db-file 的单测，CLI 面一条断言都没有，等于"声明了但没人验过"。
  L db write --instance app --sql "CREATE TABLE many (id INTEGER PRIMARY KEY)" >/dev/null 2>&1
  L db write --instance app --sql "INSERT INTO many (id) VALUES (1), (2), (3)" >/dev/null 2>&1
  assert "C6 db.query --max-rows 2 → truncated=true" 0 '"truncated":true' -- L db query --instance app --sql "SELECT id FROM many ORDER BY id" --max-rows 2
  assert "C6b --max-rows 2 → row_count=2（不是 3）" 0 '"row_count":2' -- L db query --instance app --sql "SELECT id FROM many ORDER BY id" --max-rows 2
  assert "C7 未给上限 → truncated=false（默认不截断）" 0 '"truncated":false' -- L db query --instance app --sql "SELECT id FROM many ORDER BY id"
  # C8 列类型（ADR-083）：值在插件层已被归一化成 JSON（时间→RFC3339、JSONB→字符串、BLOB→字符串），
  # agent 只拿 rows 无法反推"这列本来是时间/JSON/二进制还是文本"。所以类型名必须随结果一起给。
  # 类型名的口径**随驱动/方言**（INT4/TEXT、INT/VARCHAR、NUMBER/VARCHAR2、INTEGER/TEXT），
  # 故通用断言只要求"有非空的类型名数组"，逐字对应留给 C8b 在 sqlite 上做——各驱动的具体取值
  # 由 acceptance-backend.sh 在真实后端上另行逐条核对。
  L db write --instance app --sql "CREATE TABLE typed (n INTEGER, s TEXT)" >/dev/null 2>&1
  L db write --instance app --sql "INSERT INTO typed (n, s) VALUES (1, 'x')" >/dev/null 2>&1
  assert "C8 db.query 出参带驱动自述列类型（column_types 非空）" 0 '"column_types":["' -- L db query --instance app --sql "SELECT n, s FROM typed"
  if [[ "$MODE" == "sqlite" ]]; then
    assert "C8b sqlite 类型名逐列同序（INTEGER/TEXT）" 0 '"column_types":["INTEGER","TEXT"]' -- L db query --instance app --sql "SELECT n, s FROM typed"
  fi
  assert "C8c 无 params 时列类型与行仍一一对应（row_count 不变）" 0 '"row_count":1' -- L db query --instance app --sql "SELECT n, s FROM typed"
  # C9 二进制列（ADR-084）：x'00FF80FE' 里有一个 NUL 和三个非法 UTF-8 字节。
  # 以前 []byte 直接 string()，出去变成 "\u0000\ufffd\ufffd\ufffd" —— 4 字节丢 3 个且不可逆。
  # 现在出成 {"$b64":"AP+A/g=="}（与入参同构，值自己带标签，不依赖类型名）。
  L db write --instance app --sql "CREATE TABLE binb (v BLOB, s TEXT)" >/dev/null 2>&1
  L db write --instance app --sql "INSERT INTO binb (v, s) VALUES (x'00FF80FE', 'plain')" >/dev/null 2>&1
  assert "C9 二进制列出成 {\"\$b64\":...}（任意字节无损）" 0 '"$b64":"AP+A/g=="' -- L db query --instance app --sql "SELECT v, s FROM binb"
  assert "C9b 同一行的文本列仍是原文（不被当二进制）" 0 '"plain"' -- L db query --instance app --sql "SELECT v, s FROM binb"
  assert "C9c 二进制列的 column_types 是驱动原文（BLOB）" 0 '"column_types":["BLOB","TEXT"]' -- L db query --instance app --sql "SELECT v, s FROM binb"
  # C9d 表达式列没有列类型（decltype 为空），只能靠"字节本身不是合法 UTF-8"判定：
  # 这种列如果仍按 string() 出，就是又回到不可逆损坏。
  assert "C9d 无类型名的表达式列也不丢字节" 0 '"$b64":"AP+A/g=="' -- L db query --instance app --sql "SELECT x'00FF80FE'"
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

# ---------- G 参数绑定（ADR-082） ----------
# 断言的是"参数真的走了驱动的绑定通道"，不是"我们把它拼进了字符串"：
# 值里带引号与换行，往返必须逐字一致；占位符与参数个数不符必须是**驱动原文**。
section "G. 参数绑定（ADR-082）"
if [[ "$MODE" != "redis" ]]; then
  assert "G1 四类标量各自保型" 0 '"rows":[[1,"it'"'"'s",null,1]]' -- \
    L db query --instance app --sql "SELECT ? AS i, ? AS s, ? AS n, ? AS b" --params '[1,"it'"'"'s",null,true]'
  L db write --instance app --sql "CREATE TABLE bound (id INTEGER PRIMARY KEY, body TEXT)" >/dev/null 2>&1
  assert "G2 写入含引号+换行的值（绑定而非拼接）" 0 '"affected":1' -- \
    L db write --instance app --sql "INSERT INTO bound (body) VALUES (?)" --params '["a'"'"'b\nc"]'
  assert "G3 读回逐字一致（引号与换行都在）" 0 '"a'"'"'b\nc"' -- \
    L db query --instance app --sql "SELECT body FROM bound WHERE id = ?" --params '[1]'
  # 拼接实现下这条会是"SQL 语法错"；绑定实现下是驱动自己的"少给了参数"。
  # 0.5.20 起个数不符由 sdk/types.BindCountViolation 统一归 BAD_ARGUMENT/2
  # （此前落 GENERIC/1，agent 会把它读成"后端出错"），message 仍是驱动原文。
  out="$(L db query --instance app --sql "SELECT ?, ?" --params '[1]' 2>/dev/null)"; code=$?
  if [[ "$code" == "2" && "$out" == *'"code":"BAD_ARGUMENT"'* && "$out" == *"argument"* ]]; then
    ok "G4 参数个数不符 → BAD_ARGUMENT(2) + 驱动原文（不预检、不改写）"
  else
    bad "G4 参数个数不符 → BAD_ARGUMENT(2) + 驱动原文" "exit=$code | $(printf '%s' "$out" | head -c 200)"
  fi
  assert "G5 嵌套值 → BAD_ARGUMENT(2) 且给出做法" 2 "只绑定标量" -- \
    L db query --instance app --sql "SELECT ?" --params '[[1]]'
  # 坏 JSON 的文案有三种合法来源：宿主按 contentMediaType 判语法（"--params 不是合法 JSON：…"）、
  # 宿主按 x-loom-json-top 判顶层形状（"--params 必须是 JSON 数组…"）、SDK 判"不是数组文本"。
  # 这里只钉"是 BAD_ARGUMENT(2) 且以 --params 开头"，具体措辞由那三层各自的单测盯住。
  assert "G6 坏 JSON → BAD_ARGUMENT(2)" 2 '--params 不是合法 JSON' -- \
    L db query --instance app --sql "SELECT ?" --params '[1,'
  assert "G7 大整数不丢精度（int64 上限）" 0 '9223372036854775807' -- \
    L db query --instance app --sql "SELECT ?" --params '[9223372036854775807]'
  assert "G8 不带 params 的老用法不变" 0 '"rows":[[42]]' -- L db query --instance app --sql "SELECT 42"
  # G9 二进制入参（ADR-084）：与出参对称。写入的 4 字节（00 FF 80 FE）必须原样回到库里，
  # 读回来又是同一个 base64 —— 若插件把 {"$b64":...} 当普通字符串塞进去，读回值就对不上。
  L db write --instance app --sql "CREATE TABLE binw (v BLOB)" >/dev/null 2>&1
  assert "G9 二进制入参 {\"\$b64\"} 写入 → affected:1" 0 '"affected":1' -- \
    L db write --instance app --sql "INSERT INTO binw (v) VALUES (?)" --params '[{"$b64":"AP+A/g=="}]'
  assert "G9b 读回与入参同一串（字节无损往返）" 0 '"$b64":"AP+A/g=="' -- \
    L db query --instance app --sql "SELECT v FROM binw"
  assert "G9c 坏 base64 → BAD_ARGUMENT(2) 且给出口径" 2 "不是合法 base64" -- \
    L db query --instance app --sql "SELECT ?" --params '[{"$b64":"不是base64"}]'
  assert "G9d 多带一个键的对象仍拒收（不住泛化成“传个对象也行”）" 2 "嵌套对象" -- \
    L db query --instance app --sql "SELECT ?" --params '[{"$b64":"AP+A/g==","x":1}]'
else
  # Redis 没有可绑定的位置位，插件不声明 params。拒绝分两种形态，取决于**环境里装了什么**：
  #   - 只装了 db-redis（CI 的 redis 步骤就是这样）→ 命令面上根本没这个 flag：`unknown flag: --params`；
  #   - 同时装了 SQL 驱动（用户机常态）→ flag 在并集里，但本插件没声明：`未由插件 db:redis 声明`。
  # 两种都是 exit 2，都不静默接受——断言只要求"被拒且说清了是 --params"，不写死是哪一种。
  out="$(L db query --instance app --sql "GET k" --params '["v"]' 2>/dev/null)"; code=$?
  if [[ "$code" == "2" && "$out" == *"BAD_ARGUMENT"* && "$out" == *"--params"* ]]; then
    ok "G1 redis 不声明 params → BAD_ARGUMENT(2)" "$(printf '%s' "$out" | head -c 110)"
  else
    bad "G1 redis 不声明 params → BAD_ARGUMENT(2)" "exit=$code | $(printf '%s' "$out" | head -c 300)"
  fi
fi

# ---------- 汇总 ----------
# 汇总也走共享 lib：三个数字一起打（本脚本没有 SKIP 分支，但"没验"要能被看见，
# 不能因为"这个脚本用不到"就把那一列省掉——读报告的人看不出是 0 还是没有）。
lib_summary "$MODE" "验收通过：loom 可作为完整 DB 客户端（模式 $MODE）"
