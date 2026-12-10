#!/usr/bin/env bash
# business-scenarios.sh —— 用**业务动作**而不是接口清单来验收 loom（ADR-096）。
#
# 三个场景都按 agent 的真实用法编排：一次调用拿结构化结果、后台自己判断、
# 判断依据只来自信封字段（不靠人肉读 stdout 文本）。
#
#   S1 DB 数据整理：改完顺手校验（多结果集，ADR-095 的直接用处）
#   S2 Redis 排查：SCAN 找 key → TYPE/长度定位"谁在吃内存"
#   S3 Kafka 日志排查：错误日志按组消费 → base64 解码 → 用 partition/offset 定位来源
#   S4 大字段不撑爆上下文：`SELECT *` 撞 500KB 列 → --max-bytes 生效且自述（ADR-097）
#
# 验收记录与判据说明见 docs/09-acceptance.md「业务场景验收」；信封形状见 03 §2.3。
#
# 用法：LOOM_HOME=... bash scripts/business-scenarios.sh
# 实例名可覆盖：LOOM_SCENARIO_MYSQL / _REDIS / _KAFKA；后端不可用则该场景 SKIP。
set -uo pipefail
LOOM=${LOOM:-./loom}
MY=${LOOM_SCENARIO_MYSQL:-my}
RD=${LOOM_SCENARIO_REDIS:-rds}
KF=${LOOM_SCENARIO_KAFKA:-kfk}
PG=${LOOM_SCENARIO_PG:-pg}
PASS=0; FAIL=0; SKIP=0
ok()   { echo "  PASS  $1"; PASS=$((PASS+1)); }
bad()  { echo "  FAIL  $1"; FAIL=$((FAIL+1)); }
skip() { echo "  SKIP  $1"; SKIP=$((SKIP+1)); }

# jq 不一定有，统一走 python3
j() { python3 -c "import json,sys;d=json.load(sys.stdin);print($1)"; }

probe() { # probe <instance>  —— 后端是否可用
  "$LOOM" db query -i "$1" --sql "SELECT 1" >/dev/null 2>&1
}

echo "== S1 DB 数据整理：改完顺手校验（多结果集） =="
if ! probe "$MY"; then
  skip "S1 mysql($MY) 不可用"
else
  "$LOOM" db write -i "$MY" --sql "DROP TABLE IF EXISTS sc_orders; CREATE TABLE sc_orders(id INT, amount INT, status VARCHAR(8))" >/dev/null 2>&1
  "$LOOM" db write -i "$MY" --sql "INSERT INTO sc_orders VALUES (1,300,'paid'),(2,50,'paid'),(3,120,'pending'),(4,900,'paid')" >/dev/null 2>&1
  # 一次调用：改状态 + 校验受影响的两条口径
  OUT=$("$LOOM" db query -i "$MY" --sql "UPDATE sc_orders SET status='archived' WHERE status='pending'; SELECT COUNT(*) AS archived FROM sc_orders WHERE status='archived'; SELECT COUNT(*) AS high FROM sc_orders WHERE amount>100")
  # 声明式字段的证据：语句由服务端执行，插件换了形态
  N=$("$LOOM" db write -i "$MY" --sql "UPDATE sc_orders SET status='paid' WHERE status='archived'" | j 'd["result"]["affected"]')
  [ "$N" = "1" ] && ok "S1 写路径 affected=1（真实变更行数）" || bad "S1 affected=$N，期望 1"

  COUNT=$(echo "$OUT" | j 'd["result"].get("result_set_count")')
  FIRST=$(echo "$OUT"  | j 'd["result"]["row_count"]')
  SUB0=$(echo "$OUT"   | j 'd["result"]["result_sets"][0]["rows"][0][0]')
  SUB1=$(echo "$OUT"   | python3 -c '
import json,sys
d=json.load(sys.stdin)["result"]
sets=d.get("result_sets") or []
print(sets[1]["rows"][0][0] if len(sets)>1 else "")
' 2>/dev/null)
  # mysql CLI 里 UPDATE 不打印结果集（无返回行集），所以两条 SELECT 才有组。
  [ "$COUNT" = "2" ] && ok "S1 信封报出 2 个结果集（UPDATE 无行集，与 mysql CLI 一致）" || bad "S1 result_set_count=$COUNT，期望 2"
  [ "$FIRST" = "1" ] && ok "S1 首组=archived 校验（1 行结果、值为 1）" || bad "S1 首组 row_count=$FIRST，期望 1"
  [ "$SUB0" = "3" ] && ok "S1 第 2 组拿到 high=3（改前只回首组，这组会被静默丢弃）" || bad "S1 第 2 组=$SUB0，期望 3"
  [ "$SUB1" = "" ] && ok "S1 只有两组（末位越界读不到 → 信封形状受控）" || bad "S1 越界读到 $SUB1"
fi

echo "== S2 Redis 排查：谁在吃内存 =="
if ! "$LOOM" db query -i "$RD" --sql "PING" >/dev/null 2>&1; then
  skip "S2 redis($RD) 不可用"
else
  "$LOOM" db query -i "$RD" --sql "DEL sc:big sc:small" >/dev/null 2>&1
  # 造两个不同量级的 key（一个 200 元素集合、一个 3 元素哈希）
  MEMBERS=""; for i in $(seq 1 200); do MEMBERS="$MEMBERS m$i"; done
  "$LOOM" db query -i "$RD" --sql "SADD sc:big$MEMBERS" >/dev/null 2>&1
  "$LOOM" db query -i "$RD" --sql "HSET sc:small a 1 b 2 c 3" >/dev/null 2>&1

  # SCAN 是按 COUNT 分块的**无保证**枚举：单次调用可能一个都没匹配到（首跑就这样红过）。
  # 真实的 agent 用法也是"拿着游标循环到 0"——所以这里照那个用法写，而不是调大 COUNT 蒙过去。
  KEYS=""; CUR="0"
  for _ in $(seq 1 40); do
    OUT=$("$LOOM" db query -i "$RD" --sql "SCAN $CUR MATCH sc:* COUNT 100") || break
    # 信封形状（实测）：rows[0] = [游标]，rows[1] = [key...]；列名是 value/value2。
    BATCH=$(printf '%s' "$OUT" | j '"%s|%s" % (d["result"]["rows"][0][0] if d["result"]["rows"] else 0, " ".join(str(k) for k in (d["result"]["rows"][1] if len(d["result"]["rows"]) > 1 else []) if str(k).startswith("sc:")))')
    CUR=${BATCH%%|*}; KEYS="$KEYS ${BATCH#*|}"
    [ "$CUR" = "0" ] && break
  done
  echo "  keys=$KEYS"
  BIG=$("$LOOM" db query -i "$RD" --sql "SCARD sc:big" | j 'd["result"]["rows"][0][0]')
  SMALL=$("$LOOM" db query -i "$RD" --sql "HLEN sc:small" | j 'd["result"]["rows"][0][0]')
  [ "$BIG" = "200" ] && ok "S2 SCARD sc:big=200（候选集用信封列名 rows 读，不解析文本）" || bad "S2 sc:big=$BIG，期望 200"
  [ "$SMALL" = "3" ] && ok "S2 HLEN sc:small=3" || bad "S2 sc:small=$SMALL，期望 3"
  # 结论必须只说一遍的那种断言：大 key 就是 sc:big
  echo "$KEYS" | grep -qw "sc:big" && ok "S2 SCAN 枚举到 sc:big（游标 0 起步）" || bad "S2 SCAN 未枚举到 sc:big"
fi

echo "== S3 Kafka 日志排查：错误日志从哪来 =="
"$LOOM" mq partitions -i "$KF" --topic "sc-probe" >/dev/null 2>&1; KRC=$?
if [ "$KRC" -eq 2 ] || [ "$KRC" -eq 5 ]; then
  skip "S3 kafka($KF) 不可用"
else
  TOPIC="sc-logs-$(date +%s)"
  for m in '{"level":"info","svc":"api","msg":"ready"}' '{"level":"error","svc":"api","msg":"db timeout"}' '{"level":"error","svc":"worker","msg":"OOM killed"}'; do
    "$LOOM" mq publish -i "$KF" --topic "$TOPIC" --key "$(date +%s%N)" --value "$m" >/dev/null 2>&1
  done
  COUT=$("$LOOM" mq consume -i "$KF" --topic "$TOPIC" --group "sc-g-$(date +%s)" --max-messages 3 --timeout 10s)
  ERRS=$(echo "$COUT" | python3 -c '
import json,sys,base64
d=json.load(sys.stdin)
msgs=d["result"]["messages"]
out=[json.loads(base64.b64decode(m["value"]).decode()) for m in msgs]
print(sum(1 for x in out if x["level"]=="error"))
')
  [ "$ERRS" = "2" ] && ok "S3 3 条日志里 2 条 error（base64 解码后按结构判定）" || bad "S3 error 条数=$ERRS，期望 2"
  PARTS=$(echo "$COUT" | python3 -c '
import json,sys
d=json.load(sys.stdin)
print(len({m["partition"] for m in d["result"]["messages"]}))
')
  # 分区数由 broker 配置决定，不作判定项：只记录事实，避免"环境不同就假红"。
  echo "  NOTE  S3 三条消息分布在 $PARTS 个分区（key 不同 → 分区不同属正常；同 key 才定点）"
  NEXT=$(echo "$COUT" | j 'd["result"]["next_offset"]')
  [ -n "$NEXT" ] && ok "S3 next_offset=$NEXT（可续读的游标在信封里）" || bad "S3 缺 next_offset"
fi

echo
echo "== S4 大字段不撑爆上下文（ADR-097 的字节上限） =="
# 真实场景：`SELECT *` 撞上一个 500 KB 的 JSON/日志列。行数上限（1000）挡不住体积，
# agent 拿到的信封会涨到 MB 级，上下文直接爆掉。判据只看信封字段，不看人肉目测。
if ! probe "$PG"; then
  skip "S4 postgres($PG) 不可用"
else
  BIG=$("$LOOM" db query -i "$PG" --sql "SELECT repeat('x',500000) AS big")
  B1=$(printf '%s' "$BIG" | j 'len(json.dumps(d))' 2>/dev/null || true)
  if [ -z "$B1" ]; then
    bad "S4 取大字段失败"
  else
    # 未加预算时信封确实是大到危险——这是缺陷的证据，不是通过项。
    [ "$B1" -gt 400000 ] && ok "S4 无上限时信封 ${B1}B（复现：500KB 单格）" || bad "S4 无上限信封只 ${B1}B，复现失败"
    CUT=$("$LOOM" db query -i "$PG" --sql "SELECT repeat('x',500000) AS big" --max-bytes 20000)
    CSIZE=$(printf '%s' "$CUT" | j 'len(json.dumps(d))')
    TR=$(printf '%s' "$CUT" | j 'd["result"]["truncated"]')
    NW=$(printf '%s' "$CUT" | j 'len(d["warnings"])')
    # 一行都放不下时返回 0 行，但必须**说出来**：truncated=true + warnings≥1。
    [ "$CSIZE" -lt 30000 ] && ok "S4 --max-bytes=20000 → 信封 ${CSIZE}B（不再是 MB 级）" || bad "S4 加了预算信封仍 ${CSIZE}B"
    [ "$TR" = "True" ] && ok "S4 truncated=true（不静默截断）" || bad "S4 truncated=$TR"
    [ "$NW" -ge 1 ] && ok "S4 warnings 自述原因（条数 $NW）" || bad "S4 缺 warnings"
  fi
  # 大字段 + 多行：能装下的行要留下，装不下的行要停住（不是全部丢掉）。
  PART=$("$LOOM" db query -i "$PG" --sql "SELECT g, repeat('y',100) AS v FROM generate_series(1,5) g" --max-bytes 400)
  RC=$(printf '%s' "$PART" | j 'd["result"]["row_count"]')
  PT=$(printf '%s' "$PART" | j 'd["result"]["truncated"]')
  if [ "$RC" -ge 1 ] && [ "$RC" -lt 5 ] && [ "$PT" = "True" ]; then
    ok "S4 部分行保留（$RC/5 行，truncated=true）"
  else
    bad "S4 部分保留失败 row_count=$RC truncated=$PT"
  fi
fi

echo
echo "汇总：PASS=$PASS FAIL=$FAIL SKIP=$SKIP"
[ "$FAIL" -eq 0 ] || exit 1
