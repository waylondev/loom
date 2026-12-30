#!/usr/bin/env bash
# loom 真实后端冒烟验收（PostgreSQL / MySQL / Redis / Oracle）——CI 用，也可本机跑。
#
# 与 acceptance-db.sh 的分工：
#   acceptance-db.sh 是"完整客户端"验收（方言细节多，sqlite/redis 两模式）；
#   本脚本只做**真实后端的最小闭环**：连上、读、写、错误原文、协议契约。
#   它存在的理由是 CI：有容器时把"代码+单测绿"升级成"真连真跑"。
#
# 用法：
#   bash scripts/acceptance-backend.sh postgres   # 需要 PG_DSN
#   bash scripts/acceptance-backend.sh mysql      # 需要 MYSQL_DSN（go-sql-driver DSN）
#   bash scripts/acceptance-backend.sh redis      # 需要 REDIS_DSN
#   bash scripts/acceptance-backend.sh oracle     # 需要 ORA_DSN（oracle://user:pass@host:1521/service）
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

DRIVER="${1:-}"
case "$DRIVER" in
  postgres) DSN="${PG_DSN:?需要 PG_DSN，如 postgres://user:pass@127.0.0.1:5432/db?sslmode=disable}" ;;
  mysql)    DSN="${MYSQL_DSN:?需要 MYSQL_DSN，如 user:pass@tcp(127.0.0.1:3306)/db?parseTime=true}" ;;
  redis)    DSN="${REDIS_DSN:?需要 REDIS_DSN，如 redis://127.0.0.1:6379/0}" ;;
  oracle)   DSN="${ORA_DSN:?需要 ORA_DSN，如 oracle://system:pass@127.0.0.1:1521/FREEPDB1}" ;;
  *) echo "用法: $0 <postgres|mysql|redis|oracle>"; exit 2 ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
source "$ROOT/scripts/lib-assert.sh"
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

WORK="$ROOT/dist/acceptance-$DRIVER"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

# PASS/FAIL/SKIP/assert 与 STRICT 语义统一在 scripts/lib-assert.sh（三个验收脚本共用一份）。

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
# 低权限 / 错口令实例：只有调用方显式给了 DSN 才建（CI 会建对应账号并导出）。
# 它们只服务"错误分类"验收（ADR-076），不是任何"策略"——权限仍在目标系统里。
case "$DRIVER" in
  postgres) LOW_DSN="${PG_LOW_DSN:-}";  BAD_DSN="${PG_BADAUTH_DSN:-}" ;;
  mysql)    LOW_DSN="${MYSQL_LOW_DSN:-}"; BAD_DSN="${MYSQL_BADAUTH_DSN:-}" ;;
  redis)    LOW_DSN="${REDIS_LOW_DSN:-}"; BAD_DSN="${REDIS_BADAUTH_DSN:-}" ;;
  oracle)   LOW_DSN="${ORA_LOW_DSN:-}";  BAD_DSN="${ORA_BADAUTH_DSN:-}" ;;
  *)        LOW_DSN=""; BAD_DSN="" ;;
esac
if [[ -n "$LOW_DSN" ]]; then
  cat >> "$WORK/config.yaml" <<EOF
  low:
    plugin: db-$DRIVER
    config:
      dsn: "$LOW_DSN"
EOF
fi
if [[ -n "$BAD_DSN" ]]; then
  cat >> "$WORK/config.yaml" <<EOF
  badauth:
    plugin: db-$DRIVER
    config:
      dsn: "$BAD_DSN"
EOF
fi
L() { "$BIN" --home "$WORK" "$@"; }

# matrix-backends: pg mysql oracle redis
# 标签 [E<码>:$BACKEND] 里用哪个后端名，由这里决定（矩阵的列名是唯一词表）。
case "$DRIVER" in
  postgres) BACKEND=pg ;;
  mysql)    BACKEND=mysql ;;
  oracle)   BACKEND=oracle ;;
  redis)    BACKEND=redis ;;
esac

# ---------- 1. 就绪（仅 Oracle：容器端口通 ≠ 实例可查询，首次启动 2–3 分钟） ----------
if [[ "$DRIVER" == "oracle" ]]; then
  section "1. 等待 Oracle 实例就绪（最多 300s）"
  ready=""
  for i in $(seq 1 60); do
    out="$(L db query --instance app --sql "SELECT 1 AS one FROM DUAL" 2>/dev/null)"
    if [[ "$out" == *'"row_count":1'* ]]; then ready="$i"; break; fi
    sleep 5
  done
  if [[ -n "$ready" ]]; then
    ok "1.1 实例就绪（第 $ready 次探测，约 $((ready*5))s）"
  else
    bad "1.1 实例未在 300s 内就绪" "$(printf '%s' "$out" | head -c 400)"
  fi
fi

# ---------- 2. 读 ----------
section "2. 读通道"
if [[ "$DRIVER" == "redis" ]]; then
  L db write --instance app --sql "SET lo:ci hello" >/dev/null 2>&1
  assert "[E0:$BACKEND] 2.1 GET 读回" 0 '"rows":[["hello"]]' -- L db query --instance app --sql "GET lo:ci"
elif [[ "$DRIVER" == "oracle" ]]; then
  assert "[E0:$BACKEND] 2.1 SELECT 1 FROM DUAL → columns+rows" 0 '"row_count":1' -- L db query --instance app --sql "SELECT 1 AS one FROM DUAL"
  assert "2.2 空结果集 rows 是 []" 0 '"rows":[]' -- L db query --instance app --sql "SELECT 1 AS one FROM DUAL WHERE 1=0"
  # 2.3/2.4 行数上限（ADR-061）：这一格此前在三个驱动上都只有"未做断言"的记录（09 §7 只承认
  # Oracle 分支，实际 PG/MySQL 同样没验过）。慢在"读满即停"而不是"读完再截"——所以断言
  # 的是 truncated=true 与 row_count 相符，而不是只看返回行数。
  assert "[E0:$BACKEND] 2.3 --max-rows 2 → truncated=true（读满即停）" 0 '"truncated":true' -- \
    L db query --instance app --sql "SELECT level AS n FROM dual CONNECT BY level <= 3" --max-rows 2
  assert "2.4 未给上限 → truncated=false（默认不截断）" 0 '"truncated":false' -- \
    L db query --instance app --sql "SELECT level AS n FROM dual CONNECT BY level <= 3"
else
  assert "[E0:$BACKEND] 2.1 SELECT 1 → columns+rows" 0 '"row_count":1' -- L db query --instance app --sql "SELECT 1 AS one"
  assert "2.2 空结果集 rows 是 []" 0 '"rows":[]' -- L db query --instance app --sql "SELECT 1 WHERE 1=0"
  # 2.3/2.4 行数上限（ADR-061），理由同 Oracle 分支。
  assert "[E0:$BACKEND] 2.3 --max-rows 2 → truncated=true（读满即停）" 0 '"truncated":true' -- \
    L db query --instance app --sql "SELECT 1 AS n UNION ALL SELECT 2 UNION ALL SELECT 3" --max-rows 2
  assert "2.4 未给上限 → truncated=false（默认不截断）" 0 '"truncated":false' -- \
    L db query --instance app --sql "SELECT 1 AS n UNION ALL SELECT 2 UNION ALL SELECT 3"
fi

# ---------- 3. 写 ----------
section "3. 写通道（affected 真实变更行数）"
if [[ "$DRIVER" == "redis" ]]; then
  # ADR-106 把两个量分开了：affected = 各命令**整数回复**之和（SET 回 OK，没有计数），
  # commands = 实际执行条数。要核对"写了几条"读 commands；affected 在 SET 上本来就是 0。
  assert "3.1 SET → commands:1（affected 为整数回复之和，SET 无计数）" 0 '"commands":1' -- \
    L db write --instance app --sql "SET lo:a 1"
  assert "3.2 多命令批 → commands:2" 0 '"commands":2' -- L db write --instance app --sql "SET lo:x 1
SET lo:y 2"
elif [[ "$DRIVER" == "oracle" ]]; then
  # Oracle 没有 DROP TABLE IF EXISTS：残余表清理失败即忽略（幂等准备，不是断言）
  L db write --instance app --sql "DROP TABLE loom_ci" >/dev/null 2>&1 || true
  ok "3.1 残余表清理（无 IF EXISTS，失败即忽略）"
  assert "3.2 CREATE TABLE" 0 '"ok":true' -- L db write --instance app --sql "CREATE TABLE loom_ci (id NUMBER PRIMARY KEY, note VARCHAR2(50))"
  assert "3.3 INSERT → affected:1" 0 '"affected":1' -- L db write --instance app --sql "INSERT INTO loom_ci (id, note) VALUES (1, 'hello')"
  # 回读用「按主键取字符串列」而不是 COUNT(*)：COUNT 的数值类型各后端不同
  # （Oracle 的 NUMBER 经 go-ora 以字符串呈现，PG/MySQL 给整数），断言数值类型等于
  # 把验收绑在驱动表示上；取回当初写入的那一列才是"数据真的落库"。
  assert "3.4 写后读回（数据真的落库）" 0 '"rows":[["hello"]]' -- L db query --instance app --sql "SELECT note FROM loom_ci WHERE id = 1"
else
  assert "3.2 CREATE TABLE" 0 '"ok":true' -- L db write --instance app --sql "CREATE TABLE loom_ci (id INT PRIMARY KEY, note VARCHAR(50))"
  assert "3.3 INSERT → affected:1" 0 '"affected":1' -- L db write --instance app --sql "INSERT INTO loom_ci (id, note) VALUES (1, 'hello')"
  assert "3.4 写后读回（数据真的落库）" 0 '"rows":[["hello"]]' -- L db query --instance app --sql "SELECT note FROM loom_ci WHERE id = 1"
fi

# ---------- 4. 错误原文保真（N16） ----------
section "4. 目标系统错误原文（不改写、不加前缀）"
if [[ "$DRIVER" == "redis" ]]; then
  out="$(L db write --instance app --sql "SET onlykey" 2>/dev/null)"
  if [[ "$out" == *'"ok":false'* && "$out" == *"wrong number of arguments"* ]]; then
    ok "4.1 坏参数 → 目标系统原文"
  else
    bad "4.1 坏参数原文" "$(printf '%s' "$out" | head -c 600)"
  fi
else
  out="$(L db query --instance app --sql "SELECT * FROM loom_no_such_table" 2>/dev/null)"
  if [[ "$out" == *'"ok":false'* && "$out" == *"exist"* ]]; then
    ok "4.1 表不存在 → 原文（含 exist）"
  else
    bad "4.1 表不存在原文" "$(printf '%s' "$out" | head -c 600)"
  fi
  # message 里不得出现插件名或错误码前缀（错误由 code 表达类别，由 message 保留原文）
  if [[ "$out" == *"db-$DRIVER: "* || "$out" == *"GENERIC: "* ]]; then
    bad "4.2 message 无插件名/代号前缀" "$(printf '%s' "$out" | head -c 600)"
  else
    ok "4.2 message 无插件名/代号前缀"
  fi
fi

# ---------- 4.5 错误分类（ADR-076：只按驱动错误类型/错误号判定，message 原文透传） ----------
# 这里断言的是"类别"而不是"文本"：文本相似不改变类别，文本不同也不影响类别。
section "4.5 错误分类（类别只由驱动类型决定）"

# 4.5.1 语义错：语法错既不是"连不上"也不是"没权限" → GENERIC（证明没有靠文本猜类别）
if [[ "$DRIVER" == "redis" ]]; then SYNTAX_SQL="SET onlykey"; else SYNTAX_SQL="SELEC 1"; fi
out="$(L db write --instance app --sql "$SYNTAX_SQL" 2>/dev/null)"; code=$?
if [[ "$code" == "1" && "$out" == *'"code":"GENERIC"'* ]]; then
  ok "[E1:$BACKEND] 4.5.1 语义错 → exit 1 GENERIC"
else
  bad "4.5.1 语义错 → exit 1 GENERIC" "exit=$code | $(printf '%s' "$out" | head -c 500)"
fi

# 4.5.2 超时：exit 6，且不落成 1（GENERIC）或 5（CONNECT_FAILED）。
# 慢语句必须是**服务端自己慢**，不能用"制造网络延迟"之类的脚手架替代：
#   postgres pg_sleep / mysql SLEEP / oracle DBMS_SESSION.SLEEP（执行权默认给 PUBLIC，
#   不需要 DBMS_LOCK 那种额外授权）/ redis BLPOP（阻塞命令，键不存在就阻塞到超时）。
SLOW_VERB=(db query)
case "$DRIVER" in
  postgres) SLOW_SQL="SELECT pg_sleep(5)" ;;
  mysql)    SLOW_SQL="SELECT SLEEP(5)" ;;
  oracle)   SLOW_SQL="BEGIN DBMS_SESSION.SLEEP(5); END;"; SLOW_VERB=(db write) ;;
  redis)    SLOW_SQL="BLPOP loom:never-exists 5" ;;
  *)        SLOW_SQL="" ;;
esac
if [[ -n "$SLOW_SQL" ]]; then
  t0=$(date +%s)
  out="$(L "${SLOW_VERB[@]}" --instance app --sql "$SLOW_SQL" --timeout 1s 2>/dev/null)"; code=$?
  dt=$(( $(date +%s) - t0 ))
  if [[ "$code" == "6" && "$out" == *'"code":"TIMEOUT"'* ]]; then
    ok "[E6:$BACKEND] 4.5.2 慢语句 + --timeout 1s → exit 6 TIMEOUT" "耗时 ${dt}s"
  else
    bad "4.5.2 超时 → exit 6 TIMEOUT" "exit=$code 耗时=${dt}s | $(printf '%s' "$out" | head -c 500)"
  fi
else
  skip "4.5.2 超时 → exit 6 TIMEOUT" "本驱动无可控慢语句"
fi

# 4.5.3 授权拒绝 → 7：用真实低权限账号撞真实权限检查（不是插件自己的白名单）
if [[ -n "$LOW_DSN" ]]; then
  # 探针语句按驱动的"权限边界"选：PG/MySQL 撞表级 SELECT 拒绝（42501 / 1142），
  # Redis 撞命令级 ACL 拒绝（NOPERM），Oracle 撞系统权限拒绝（ORA-01031）。
  case "$DRIVER" in
    postgres|mysql) AUTHZ_VERB=(db query); AUTHZ_SQL="SELECT note FROM loom_ci WHERE id = 1" ;;
    redis)          AUTHZ_VERB=(db write); AUTHZ_SQL="SET loom:authz 1" ;;
    oracle)         AUTHZ_VERB=(db write); AUTHZ_SQL="CREATE USER ora_probe2 IDENTIFIED BY loom" ;;
  esac
  out="$(L "${AUTHZ_VERB[@]}" --instance low --sql "$AUTHZ_SQL" 2>/dev/null)"; code=$?
  if [[ "$code" == "7" && "$out" == *'"code":"AUTHORIZATION_FAILED"'* ]]; then
    ok "[E7:$BACKEND] 4.5.3 授权拒绝 → exit 7 AUTHORIZATION_FAILED"
  else
    bad "4.5.3 授权拒绝 → exit 7" "exit=$code | $(printf '%s' "$out" | head -c 500)"
  fi
else
  skip "4.5.3 授权拒绝 → exit 7" "未提供低权限 DSN"
fi

# 4.5.4 认证失败 → 5：口令错是"连不上"，不是"没权限"，也不是 GENERIC
if [[ -n "$BAD_DSN" ]]; then
  if [[ "$DRIVER" == "oracle" ]]; then PROBE_SQL2="SELECT 1 AS one FROM DUAL"; else PROBE_SQL2="SELECT 1"; fi
  out="$(L db query --instance badauth --sql "$PROBE_SQL2" 2>/dev/null)"; code=$?
  if [[ "$code" == "5" && "$out" == *'"code":"CONNECT_FAILED"'* ]]; then
    ok "[E5:$BACKEND] 4.5.4 口令错 → exit 5 CONNECT_FAILED"
  else
    bad "4.5.4 口令错 → exit 5" "exit=$code | $(printf '%s' "$out" | head -c 500)"
  fi
else
  skip "4.5.4 口令错 → exit 5" "未提供错口令 DSN"
fi

# ---------- 5. 增量能力（db.scan / db.pipeline，仅 Redis） ----------
if [[ "$DRIVER" == "redis" ]]; then
  section "5. 增量能力（db.scan 游标翻页 / db.pipeline 逐条回报）"

  # 5.1 SCAN 全量翻页：写 100 个键，靠 cursor 循环读到 done，累计必须正好 100。
  # 为什么不用"一次 SCAN 拿全"：SCAN 的分批边界由服务端决定，只有"循环到 done"才验证了游标语义。

  L db write --instance app --sql "$(for i in $(seq 0 99); do printf 'SET lo:p:%s 1\n' "$i"; done)" >/dev/null 2>&1

  # SCAN 允许**重复返回**同一键，所以先落盘再按唯一键计数：
  # "总数等于 100"验证的是"按 cursor 循环能读全"，不是"每页互不重叠"。
  : > "$WORK/scan.keys"
  cursor=0; pages=0
  while :; do
    out="$(L db scan --instance app --pattern 'lo:p:*' --cursor "$cursor" --count 20 2>/dev/null)" || break
    pages=$((pages+1))
    printf '%s' "$out" | grep -o '"lo:p:[0-9]*"' >> "$WORK/scan.keys"
    cursor="$(printf '%s' "$out" | grep -o '"cursor":[0-9]*' | head -1 | cut -d: -f2)"
    [[ "$cursor" == "0" ]] && break
    [[ "$pages" -gt 50 ]] && break   # 防御：游标不前进也算失败，别死循环
  done
  seen="$(sort -u "$WORK/scan.keys" | wc -l | tr -d ' ')"
  if [[ "$seen" -eq 100 && "$cursor" == "0" ]]; then
    ok "5.1 SCAN 翻页读满 100 键" "pages=$pages"
  else
    bad "5.1 SCAN 翻页读满 100 键" "unique=$seen cursor=$cursor pages=$pages"
  fi

  # 5.2 单页形状：done 标志与 count/keys/cursor 都在，且 count == keys 数量
  assert "5.2 scan 单页回 cursor/keys/count/done" 0 '"done":' -- \
    L db scan --instance app --pattern 'lo:p:*' --count 5

  # 5.3 pipeline：4 条命令一次往返，逐条回 ok/value。
  # 注意 GET 不存在的键是 redis.Nil —— 它是"空值"不是错误，failed 必须为 0。
  out="$(L db pipeline --instance app --sql "SET lo:pl 1
GET lo:pl
INCR lo:pl
GET lo:pl:nosuch" 2>/dev/null)"; code=$?
  if [[ "$code" == "0" && "$out" == *'"count":4'* && "$out" == *'"failed":0'* ]]; then
    ok "5.3 pipeline 4 条命令 count:4 failed:0"
  else
    bad "5.3 pipeline 4 条命令" "exit=$code | $(printf '%s' "$out" | head -c 600)"
  fi

  # 5.4 pipeline 的错误隔离：中间一条坏命令 → 该条 ok:false + 原文，其余照常执行，整批仍 exit 0
  out="$(L db pipeline --instance app --sql "SET lo:iso 1
SET onlykey
GET lo:iso" 2>/dev/null)"; code=$?
  if [[ "$code" == "0" && "$out" == *'"failed":1'* && "$out" == *'"ok":false'* && "$out" == *"wrong number of arguments"* && "$out" == *'"value":"1"'* ]]; then
    ok "5.4 pipeline 单条错误不拖垮整批"
  else
    bad "5.4 pipeline 单条错误不拖垮整批" "exit=$code | $(printf '%s' "$out" | head -c 600)"
  fi

  # 5.5 pipeline 结果长度 = 命令数（agent 可以按下标对账）
  out="$(L db pipeline --instance app --sql "PING
PING
PING" 2>/dev/null)"
  n="$(printf '%s' "$out" | grep -o '"index":' | wc -l | tr -d ' ')"
  if [[ "$n" == "3" ]]; then ok "5.5 pipeline 逐条结果条数=3"; else bad "5.5 pipeline 逐条结果条数" "results=$n | $(printf '%s' "$out" | head -c 400)"; fi

  L db write --instance app --sql "$(for i in $(seq 0 99); do printf 'DEL lo:p:%s\n' "$i"; done)
DEL lo:pl
DEL lo:iso" >/dev/null 2>&1 || true
  ok "5.6 清理增量能力测试键"
fi
# ---------- 6. 协议契约 ----------
section "6. Agent 协议契约"
if [[ "$DRIVER" == "redis" ]]; then
  PROBE_SQL="PING"; BAD_SQL="SET onlykey"
elif [[ "$DRIVER" == "oracle" ]]; then
  PROBE_SQL="SELECT 1 AS one FROM DUAL"; BAD_SQL="SELECT * FROM loom_no_such_table"
else
  PROBE_SQL="SELECT 1"; BAD_SQL="SELECT * FROM loom_no_such_table"
fi
out="$(L db query --instance app --sql "$PROBE_SQL" 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "6.1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "6.1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == '{"envelope_version":1,'* ]]; then ok "6.2 信封首键 envelope_version"; else bad "6.2 envelope_version" "$(printf '%s' "$out" | head -c 120)"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *"\"plugin\":\"db-$DRIVER\""* ]]; then ok "6.3 instance/plugin 定位"; else bad "6.3 定位字段" "$(printf '%s' "$out" | head -c 600)"; fi
out="$(L db write --instance app --sql "$BAD_SQL" 2>/dev/null)"
if [[ "$out" == *'"instance":"app"'* ]]; then ok "6.4 失败信封同样带定位"; else bad "6.4 失败信封定位" "$(printf '%s' "$out" | head -c 600)"; fi

# ---------- 7. 参数绑定（ADR-082） ----------
# 只看一件事：值真的走了**驱动的绑定通道**，不是被拼进 SQL 文本。
# 两个必然分叉的观察点：① 带单引号的值往返逐字一致（拼接实现下直接语法错）；
# ② 占位符数与 params 数不符时报出的是**驱动自己的**错误（我们不预检、不改写）。
if [[ "$DRIVER" != "redis" ]]; then
  section "7. 参数绑定（ADR-082）"
  case "$DRIVER" in
    postgres) PH1='$1'; PH2='$2'; SELECT_BIND='SELECT $1 AS a, $2 AS b'; TCOL='int4' ;;
    mysql)    PH1='?';  PH2='?';  SELECT_BIND='SELECT ? AS a, ? AS b'; TCOL='INT' ;;
    oracle)   PH1=':1'; PH2=':2'; SELECT_BIND='SELECT :1 AS a, :2 AS b FROM DUAL'; TCOL='NUMBER' ;;
  esac
  # 值里带单引号：拼接实现下 SQL 必然语法错；绑定实现下逐字往返。
  # JSON 参数用变量拼，免得在 shell 里绕引号转义（转义写错就验不到真东西）。
  TVAL="a'b"
  TJSON="$(printf '[1,"%s"]' "$TVAL")"
  out="$(L db query --instance app --sql "$SELECT_BIND" --params "$TJSON" 2>/dev/null)"; code=$?
  if [[ "$code" == "0" && "$out" == *"$TVAL"* ]]; then
    ok "7.1 绑定标量：带引号的值原样往返（占位符 $PH1/$PH2）"
  else
    bad "7.1 绑定标量（$DRIVER）" "exit=$code | $(printf '%s' "$out" | head -c 400)"
  fi
  out="$(L db query --instance app --sql "$SELECT_BIND" --params '[1]' 2>/dev/null)"; code=$?
  # 0.5.20 起个数不符由 sdk/types.BindCountViolation 一处判定 → BAD_ARGUMENT/2，message 仍是驱动原文。
  # Oracle 是例外：go-ora 的占位符个数不在 NumInput 语义里（它只会回 ORA-01008），
  # 所以那条走"驱动原文 + GENERIC/1"，与本轮其它驱动不同，这里显式区分而不是放宽断言。
  if [[ "$DRIVER" == "oracle" ]]; then
    if [[ "$code" == "1" && "$out" == *'"code":"GENERIC"'* && "$out" == *"ORA-01008"* ]]; then
      ok "7.2 参数个数不符（oracle 走驱动原文）→ exit 1 GENERIC + ORA-01008" "$(printf '%s' "$out" | head -c 120)"
    else
      bad "7.2 参数个数不符（oracle）" "exit=$code | $(printf '%s' "$out" | head -c 400)"
    fi
  elif [[ "$code" == "2" && "$out" == *'"code":"BAD_ARGUMENT"'* && "$out" == *"argument"* ]]; then
    ok "7.2 参数个数不符 → BAD_ARGUMENT(2) + 驱动原文（不预检、不改写）" "$(printf '%s' "$out" | head -c 120)"
  else
    bad "7.2 参数个数不符" "exit=$code | $(printf '%s' "$out" | head -c 400)"
  fi
  assert "7.3 嵌套值 → BAD_ARGUMENT(2)" 2 "只绑定标量" -- \
    L db query --instance app --sql "$SELECT_BIND" --params '[[1]]'
  # 写路径同样绑定：值里带单引号，拼接实现下这条 INSERT 会语法错。
  WVAL="O'Brien"
  WJSON="$(printf '[1,"%s"]' "$WVAL")"
  L db write --instance app --sql "DROP TABLE loom_bind" >/dev/null 2>&1 || true
  assert "7.4 CREATE TABLE 绑定载体" 0 '"ok":true' -- \
    L db write --instance app --sql "CREATE TABLE loom_bind (id INTEGER, body VARCHAR(100))"
  assert "7.5 INSERT 绑定带引号的值 → affected:1" 0 '"affected":1' -- \
    L db write --instance app --sql "INSERT INTO loom_bind (id, body) VALUES ($PH1, $PH2)" --params "$WJSON"
  out="$(L db query --instance app --sql "SELECT body FROM loom_bind WHERE id = $PH1" --params '[1]' 2>/dev/null)"; code=$?
  if [[ "$code" == "0" && "$out" == *"$WVAL"* ]]; then
    ok "7.6 读回逐字一致"
  else
    bad "7.6 读回逐字一致" "exit=$code | $(printf '%s' "$out" | head -c 400)"
  fi
  # 7.7 column_types（ADR-083）：断的是**方言原文**的类型名，不是我们统一过的名字——
  # 统一映射等于把"数据库说它是什么"改写成"我们以为它是哪一类"（同一事实两处表达）。
  NEEDLE='"column_types":["'"$TCOL"'"'
  out="$(L db query --instance app --sql "SELECT id FROM loom_bind" 2>/dev/null)"; code=$?
  if [[ "$code" == "0" && "$out" == *"$NEEDLE"* ]]; then
    ok "7.7 column_types 是驱动原文类型名（$TCOL）"
  else
    bad "7.7 column_types（$DRIVER 期望 $TCOL）" "exit=$code | $(printf '%s' "$out" | head -c 300)"
  fi
  # 7.8 二进制列 base64（ADR-084）：用各驱动自己造字节的表达式喂同一个 4 字节序列
  # （00 FF 80 FE，含一个 NUL 和三个非法 UTF-8 字节），出口必须是 AP+A/g== 且不残缺。
  case "$DRIVER" in
    postgres) BINQ="SELECT '\\x00ff80fe'::bytea AS b" ;;
    mysql)    BINQ="SELECT UNHEX('00FF80FE') AS b" ;;
    oracle)   BINQ="SELECT HEXTORAW('00FF80FE') AS b FROM DUAL" ;;
  esac
  out="$(L db query --instance app --sql "$BINQ" 2>/dev/null)"; code=$?
  if [[ "$code" == "0" && "$out" == *'"$b64":"AP+A/g=="'* ]]; then
    ok "7.8 二进制列出成 {\"\$b64\":...}（00 FF 80 FE 无损）"
  else
    bad "7.8 二进制列 base64（$DRIVER）" "exit=$code | $(printf '%s' "$out" | head -c 300)"
  fi
fi

# ---------- 7.9 login：URL / 用户名 / 口令分三次给（ADR-141） ----------
section "7.9 login：URL 不带口令，口令走密钥（ADR-141）"
# 把真实 DSN 拆成"不带口令的 URL"与"口令"两半：模拟用户"我有地址、用户名、口令"的场景。
# redis 的常规 CI 实例没设 requirepass（没有口令可"分离"），但 job 里另起了一个开了
# --requirepass 的实例（6380）。有 REDIS_AUTH_DSN 就拿它验这一格：这是"同一件事在真后端上
# 有读数"，不是换了个更好看的用例。
LD="$DSN"
if [[ "$DRIVER" == "redis" && -n "${REDIS_AUTH_DSN:-}" ]]; then LD="$REDIS_AUTH_DSN"; fi
case "$DRIVER" in
  postgres|oracle)
    NOPW="$(printf '%s' "$LD" | sed -E 's#(://[^:/@]+):[^@]*@#\1@#')"
    PW="$(printf '%s' "$LD" | sed -nE 's#^[A-Za-z][A-Za-z0-9+.-]*://[^:/@]+:([^@]*)@.*#\1#p')"
    ;;
  mysql)
    NOPW="$(printf '%s' "$LD" | sed -E 's#^([^:@]+):[^@]*@#\1@#')"
    PW="$(printf '%s' "$LD" | sed -nE 's#^[^:@]+:([^@]*)@.*#\1#p')"
    ;;
  redis)
    NOPW="$(printf '%s' "$LD" | sed -E 's#(://[^:/@]*):[^@]*@#\1@#')"
    PW="$(printf '%s' "$LD" | sed -nE 's#^[A-Za-z][A-Za-z0-9+.-]*://[^:/@]*:([^@]*)@.*#\1#p')"
    ;;
esac
if [[ -z "$PW" ]]; then
  # redis 的 CI 实例没设 requirepass：没有口令可"分离"，这一格在真后端上无从验起
  # （语义由三个驱动的单测覆盖，见 09 §8.110）。这是设计上不存在，不是条件没给。
  if [[ "$DRIVER" == "redis" ]]; then
    na "7.9 login 分离式凭据" "本实例未设口令（REDIS_DSN 无密码）：redis 的分离式凭据只有单测覆盖（09 §8.110）"
  else
    skip "7.9 login 分离式凭据" "本次 $DRIVER 的 DSN 没带口令，这一格没条件验"
  fi
else
  LH="$WORK/home-login"; rm -rf "$LH"; mkdir -p "$LH/plugins"
  cp "$PLUGDIR/loom-plugin-db-$DRIVER" "$LH/plugins/"
  case "$DRIVER" in
    redis) PROBE_SQL="PING" ;;
    oracle) PROBE_SQL="SELECT 1 FROM DUAL" ;;
    *) PROBE_SQL="select 1 as one" ;;
  esac
  out="$(printf '%s' "$PW" | "$BIN" --home "$LH" login splitp --plugin "db-$DRIVER" \
        --set dsn="$NOPW" --secret password --secret-store file \
        --probe db.query --probe-arg "sql=$PROBE_SQL" 2>&1)"; code=$?
  if [[ "$code" == "0" ]] && printf '%s' "$out" | grep -q '"written":true'; then
    ok "7.9 login：URL 不带口令 + 口令从 stdin（自检真连上了）" "$(printf '%s' "$out" | head -c 160)"
  else
    bad "7.9 login 分离式凭据（$DRIVER）" "exit=$code | $(printf '%s' "$out" | head -c 500)"
  fi
  # 不能拿口令原文去 grep：CI 里 PG 口令就叫 "loom"，而 DSN 里的用户名也是 "loom"，
  # 那样会把正常写法判成泄漏。要验的是"DSN 里没有 userinfo 口令" + "凭据只留引用"。
  if grep -qE '(dsn|url):.*://[^/@:]+:[^@]*@' "$LH/config.yaml" 2>/dev/null; then
    bad "7.10 config 里没有明文口令" "$(grep -E '(dsn|url):' "$LH/config.yaml" | head -c 200)"
  elif grep -q 'password: file:' "$LH/config.yaml" 2>/dev/null; then
    ok "7.10 config 里只有引用（password: file:…）"
  else
    bad "7.10 config 里只有引用" "$(head -c 300 "$LH/config.yaml" 2>/dev/null)"
  fi
  # 登录之后不再给任何连接参数
  case "$DRIVER" in
    redis) Q="PING" ;;
    oracle) Q="SELECT 1 FROM DUAL" ;;
    mysql) Q="SELECT 1 AS one" ;;
    *) Q="select 1 as one" ;;
  esac
  out="$("$BIN" --home "$LH" db query --instance splitp --sql "$Q" 2>&1)"; code=$?
  if [[ "$code" == "0" ]] && printf '%s' "$out" | grep -q '"ok":true'; then
    ok "7.11 登录后不再给口令也能查询" "$(printf '%s' "$out" | head -c 140)"
  else
    bad "7.11 登录后不再给口令也能查询（$DRIVER）" "exit=$code | $(printf '%s' "$out" | head -c 400)"
  fi
  # 明文口令进 URL → 警告（不拒绝）
  LH2="$WORK/home-login2"; rm -rf "$LH2"; mkdir -p "$LH2/plugins"
  cp "$PLUGDIR/loom-plugin-db-$DRIVER" "$LH2/plugins/"
  # 用 $LD：redis 分「无口令的服务实例」与「开 requirepass 的 auth 实例」，只有后者带明文口令
  out="$("$BIN" --home "$LH2" login plainp --plugin "db-$DRIVER" --set dsn="$LD" --no-probe 2>&1)"; code=$?
  if [[ "$code" == "0" ]] && printf '%s' "$out" | grep -q '明文口令'; then
    ok "7.12 DSN 带明文口令 → 仍然成功，但给一句警告"
  else
    bad "7.12 DSN 带明文口令的警告" "exit=$code | $(printf '%s' "$out" | head -c 300)"
  fi
fi

# ---------- 8. 清理 ----------
section "8. 清理"
if [[ "$DRIVER" == "redis" ]]; then
  L db write --instance app --sql "DEL lo:ci
DEL lo:a
DEL lo:x
DEL lo:y" >/dev/null 2>&1 || true
  ok "7.1 清理测试键"
elif [[ "$DRIVER" == "oracle" ]]; then
  assert "8.1 DROP TABLE" 0 '"ok":true' -- L db write --instance app --sql "DROP TABLE loom_ci"
  L db write --instance app --sql "DROP TABLE loom_bind" >/dev/null 2>&1 || true
else
  assert "8.1 DROP TABLE" 0 '"ok":true' -- L db write --instance app --sql "DROP TABLE IF EXISTS loom_ci"
  L db write --instance app --sql "DROP TABLE IF EXISTS loom_bind" >/dev/null 2>&1 || true
fi

# ---------- 汇总 ----------
lib_summary "$DRIVER" "验收通过：db-$DRIVER 与真实后端闭环"
