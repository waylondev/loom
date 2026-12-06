#!/usr/bin/env bash
# loom 真实消息后端验收（Kafka / MQTT）——CI 用，也可本机跑。
#
# 与 acceptance-backend.sh（DB）同一套形状：连上、发、收、元数据、错误原文、协议契约。
# 它存在的理由同样是"把代码+单测绿升级成真连真跑"：
# M3 里程碑里 Kafka / MQTT 只有单测，没有真实服务端闭环（09 §8.3 的剩余缺口）。
#
# 用法：
#   KAFKA_BROKERS=127.0.0.1:9092 bash scripts/acceptance-mq.sh kafka
#   MQTT_BROKER=tcp://127.0.0.1:1883 bash scripts/acceptance-mq.sh mqtt
#   # 托管形态（SASL_SSL / 带认证的 broker，09 §8.38）
#   KAFKA_BROKERS=127.0.0.1:9094 KAFKA_CA=/path/ca.crt KAFKA_SASL_PASSWORD=loompass \
#     bash scripts/acceptance-mq.sh kafka-sasl
#   MQTT_BROKER=tcp://127.0.0.1:1883 MQTT_USER=loom MQTT_PASSWORD=loompass \
#     bash scripts/acceptance-mq.sh mqtt-auth
#   # 游标续读（真翻页，09 §8.39；需要一条空 topic，脚本自己发 6 条）
#   KAFKA_BROKERS=127.0.0.1:9092 bash scripts/acceptance-mq.sh kafka-paging
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

MODE="${1:-}"
case "$MODE" in
  kafka|kafka-sasl|kafka-paging) DRIVER=kafka ;;
  mqtt|mqtt-auth)   DRIVER=mqtt ;;
  *) echo "用法: $0 <kafka|kafka-sasl|kafka-paging|mqtt|mqtt-auth>"; exit 2 ;;
esac

if [[ "$DRIVER" == "kafka" ]]; then
  BROKERS="${KAFKA_BROKERS:?需要 KAFKA_BROKERS，如 127.0.0.1:9092}"
else
  BROKER="${MQTT_BROKER:?需要 MQTT_BROKER，如 tcp://127.0.0.1:1883}"
fi
if [[ "$MODE" == "kafka-sasl" ]]; then
  CA="${KAFKA_CA:?需要 KAFKA_CA（broker 证书的 CA PEM 路径）}"
  SASL_USER="${KAFKA_SASL_USER:-loom}"
  SASL_PASS="${KAFKA_SASL_PASSWORD:?需要 KAFKA_SASL_PASSWORD}"
  SCRAM_USER="${KAFKA_SCRAM_USER:-loomscram}"
  # 凭据正确、但 broker 侧没有任何 ACL 的用户：用来验"授权拒绝 → 7"。
  # broker 必须开着授权器（StandardAuthorizer + allow.everyone.if.no.acl.found=false），
  # 否则这个用户会被默认放行，断言就变成在验"没有授权器"。
  NOACL_USER="${KAFKA_NOACL_USER:-loomnoacl}"
  NOACL_PASS="${KAFKA_NOACL_PASSWORD:-$SASL_PASS}"
fi
if [[ "$MODE" == "mqtt-auth" ]]; then
  MQTT_USER="${MQTT_USER:?需要 MQTT_USER}"
  MQTT_PASS="${MQTT_PASSWORD:?需要 MQTT_PASSWORD}"
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://proxy.golang.org,direct}"
export CGO_ENABLED=0

WORK="$ROOT/dist/acceptance-mq-$MODE"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

# Windows 上 Go 产出的插件必须带 .exe：宿主的 registry.Find 按 <binary>.exe 找，
# 没有扩展名的文件会被当成非二进制跳过（症状是 `unknown command "mq"`）。CI 是 Linux，
# 本机跑要照顾这一条——脚本头部写着"也可本机跑"，那就得真能跑。
PLUG_EXT=""
[[ "${OS:-}" == "Windows_NT" ]] && PLUG_EXT=".exe"
TOPIC="loom-ci-$MODE"
# 翻页验收要一条"只有自己发的 6 条"的 topic：混进别步发的消息，offset 0 就不再是第一条，
# 断言会变成在验别的步骤有没有污染（首跑就是这样红的）。topic 由 CI 预建。
[[ "$MODE" == "kafka-paging" ]] && TOPIC="loom-ci-kafka-paging"

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  \033[32mPASS\033[0m %-46s %s\n' "$1" "${2:-}"; }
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
  local out code lines diag
  out="$("$@" 2>"$WORK/last.err")"; code=$?
  diag="$(tr '\n' ' ' < "$WORK/last.err" 2>/dev/null | head -c 300)"
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 600) | stderr: $diag"; return
  fi
  if [[ -n "$want" && "$out" != *"$want"* ]]; then
    bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 600) | stderr: $diag"; return
  fi
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 70)"
}

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + mq-$DRIVER）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
(cd "plugins/mq-$DRIVER" && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-mq-$DRIVER$PLUG_EXT" .) \
  || { echo "mq-$DRIVER 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "$DRIVER"

# ---------- 1. 配置（授权归 broker 侧 ACL，这里只有"连哪儿 + 怎么认证"） ----------
case "$MODE" in
  kafka)
    cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      partition: "0"
  dead:
    plugin: mq-kafka
    config:
      brokers: "127.0.0.1:1"
EOF
    ;;
  kafka-paging)
    # 不带 group：位置完全由入参 offset 决定，才能验"next_offset 就是下一批的起点"。
    cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      partition: "0"
  dead:
    plugin: mq-kafka
    config:
      brokers: "127.0.0.1:1"
EOF
    ;;
  kafka-sasl)
    # 五个实例就是五条结论：SASL_SSL 通、SCRAM 通、不校验证书必须通不了、
    # 错密码必须通不了、只存在于 SCRAM 的用户走 PLAIN 必须通不了。
    cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      partition: "0"
      tls: "true"
      tls_ca: "$CA"
      sasl_mechanism: "plain"
      sasl_user: "$SASL_USER"
      sasl_password: "$SASL_PASS"
  scram:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      partition: "0"
      tls: "true"
      tls_ca: "$CA"
      sasl_mechanism: "scram-sha-256"
      sasl_user: "$SCRAM_USER"
      sasl_password: "$SASL_PASS"
  no-ca:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      tls: "true"
      sasl_mechanism: "plain"
      sasl_user: "$SASL_USER"
      sasl_password: "$SASL_PASS"
  bad-pass:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      tls: "true"
      tls_ca: "$CA"
      sasl_mechanism: "plain"
      sasl_user: "$SASL_USER"
      sasl_password: "definitely-wrong"
  plain-as-scram:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      tls: "true"
      tls_ca: "$CA"
      sasl_mechanism: "plain"
      sasl_user: "$SCRAM_USER"
      sasl_password: "$SASL_PASS"
  noacl:
    plugin: mq-kafka
    config:
      brokers: "$BROKERS"
      tls: "true"
      tls_ca: "$CA"
      sasl_mechanism: "plain"
      sasl_user: "$NOACL_USER"
      sasl_password: "$NOACL_PASS"
EOF
    ;;
  mqtt)
    cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: mq-mqtt
    config:
      broker: "$BROKER"
      qos: "1"
  dead:
    plugin: mq-mqtt
    config:
      broker: "tcp://127.0.0.1:1"
EOF
    ;;
  mqtt-auth)
    cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: mq-mqtt
    config:
      broker: "$BROKER"
      qos: "1"
      username: "$MQTT_USER"
      password: "$MQTT_PASS"
  bad-pass:
    plugin: mq-mqtt
    config:
      broker: "$BROKER"
      qos: "1"
      username: "$MQTT_USER"
      password: "definitely-wrong"
  anon:
    plugin: mq-mqtt
    config:
      broker: "$BROKER"
      qos: "1"
EOF
    ;;
esac
L() { "$BIN" --home "$WORK" "$@"; }

# matrix-backends: kafka mqtt
# 标签 [E<码>:$BACKEND] 的后端名由 MODE 决定；只在某个 MODE 里跑的断言用显式名字
# （如 [E1:mqtt]），免得对账时替另一个后端"认领"一条它根本没跑的断言。
case "$MODE" in
  kafka*) BACKEND=kafka ;;
  mqtt*)  BACKEND=mqtt ;;
esac

# ---------- 2. 发 ----------
section "2. 发送通道"
if [[ "$MODE" != "kafka-paging" ]]; then
  assert "[E0:$BACKEND] 2.1 publish 成功（回真实 partition/offset）" 0 '"offset":' -- \
    L mq publish --instance app --topic "$TOPIC" --value "hello-$MODE"
fi
case "$MODE" in
  kafka|kafka-sasl)
    assert "2.2 publish 落在配置的 partition 0" 0 '"partition":0' -- \
      L mq publish --instance app --topic "$TOPIC" --value "hello2"
    ;;
  mqtt|mqtt-auth)
    assert "2.2 retained 发布（订阅者上线即收到）" 0 '"retain":true' -- \
      L mq publish --instance app --topic "$TOPIC" --value "hello-$MODE" --retain
    ;;
esac
if [[ "$MODE" == "kafka-paging" ]]; then
  # 六条独立载荷：下一节的翻页对账就靠"每条恰好出现一次"。
  paging_ok=1
  for n in 0 1 2 3 4 5; do
    out="$(L mq publish --instance app --topic "$TOPIC" --value "paging-$n" 2>/dev/null)"; code=$?
    if [[ "$code" != 0 ]]; then
      bad "2.4 顺序发布第 $n 条" "exit=$code | $(printf '%s' "$out" | head -c 600)"; paging_ok=0; break
    fi
  done
  [[ "$paging_ok" == 1 ]] && ok "2.4 顺序发布 6 条（paging-0 … paging-5）"
fi
if [[ "$MODE" == "kafka-sasl" ]]; then
  # SCRAM-SHA-256 + TLS：凭据只存在于 broker 的 SCRAM 存储里（不在 PLAIN 用户表），
  # 所以这条通过就等于"机制真的协商到了 SCRAM"。
  assert "2.3 SCRAM-SHA-256 over TLS 发布成功" 0 '"offset":' -- \
    L mq publish --instance scram --topic "$TOPIC-scram" --value "hello-scram"
  # 2.4 授权拒绝（7）：凭据对、ACL 没有。broker 回 `[29] Topic Authorization Failed`
  # （kafka-go 侧叫 TOPIC_AUTHORIZATION_FAILED，但 message 是**驱动的原文**，不是 Go 常量名——
  # 断言写常量名会红在一次"分类完全正确、只是我在猜文案"上，首跑就是这么红的）。
  # 插件把它归成 AUTHORIZATION_FAILED(7) 且 message 原样保留（I4）。
  # 这条的前置是 broker 开着授权器——见 ci.yml 里 StandardAuthorizer 那段注释。
  assert "[E7:kafka] 2.4 无 ACL 用户发布 → exit 7 + 原文" 7 "Topic Authorization Failed" -- \
    L mq publish --instance noacl --topic "$TOPIC" --value "denied"
fi

# ---------- 3. 收（真实回环，base64 载荷逐字对账） ----------
section "3. 接收通道（一次性有界）"
b64() { printf '%s' "$1" | base64 | tr -d '\n'; }
case "$MODE" in
  kafka|kafka-sasl)
    assert "3.1 consume(offset=0) 取回首条载荷" 0 "\"value\":\"$(b64 "hello-$MODE")\"" -- \
      L mq consume --instance app --topic "$TOPIC" --offset 0 --max-messages 1 --wait 5s
    ;;
esac
case "$MODE" in
  mqtt|mqtt-auth)
    assert "3.1 consume 取回 retained 载荷" 0 "\"value\":\"$(b64 "hello-$MODE")\"" -- \
      L mq consume --instance app --topic "$TOPIC" --max-messages 1 --wait 3s
    ;;
esac
if [[ "$MODE" == "kafka-paging" ]]; then
  # 真翻页：3 批 × 2 条 + 1 次空批。断言四件事——
  #   每批条数与载荷顺序、next_offset 恰好等于"本批最后一条 +1"、
  #   六条各出现一次（无重读）、空批把游标原样回显（不倒退也不跳）。
  section "3.2 游标续读（next_offset 真翻页）"
  nmsg() { printf '%s' "$1" | grep -o '"partition":' | wc -l | tr -d ' '; }
  nc()   { printf '%s' "$1" | grep -o '"next_offset":[-0-9]*' | head -1 | cut -d: -f2; }
  pgfrom=0; pgtotal=0; pgok=1
  for round in 0 1 2; do
    out="$(L mq consume --instance app --topic "$TOPIC" --offset "$pgfrom" --max-messages 2 --wait 5s 2>/dev/null)"; code=$?
    if [[ "$code" != 0 ]]; then
      bad "3.2.${round} 第 $((round+1)) 批（offset=$pgfrom）" "exit=$code | $(printf '%s' "$out" | head -c 600)"; pgok=0; break
    fi
    got="$(nmsg "$out")"; next="$(nc "$out")"
    v0="$(b64 "paging-$((round*2))")"; v1="$(b64 "paging-$((round*2+1))")"
    if [[ "$got" != "2" || "$out" != *"\"value\":\"$v0\""* || "$out" != *"\"value\":\"$v1\""* ]]; then
      bad "3.2.${round} 第 $((round+1)) 批载荷/条数" "got=$got | $(printf '%s' "$out" | head -c 600)"; pgok=0; break
    fi
    if [[ "$next" != "$((pgfrom+2))" ]]; then
      bad "3.2.${round} next_offset = 本批末条+1" "next=$next want=$((pgfrom+2))"; pgok=0; break
    fi
    ok "3.2.${round} 第 $((round+1)) 批：2 条、next_offset=$next"
    pgfrom="$next"; pgtotal=$((pgtotal+got))
  done
  if [[ "$pgok" == 1 ]]; then
    [[ "$pgtotal" == "6" ]] && ok "3.2.5 三轮共读回 6 条（每条一次）" || bad "3.2.5 总条数" "total=$pgtotal want=6"
    out="$(L mq consume --instance app --topic "$TOPIC" --offset "$pgfrom" --max-messages 2 --wait 1s 2>/dev/null)"; code=$?
    next="$(nc "$out")"
    if [[ "$code" == 0 && "$out" == *'"messages":[]'* && "$next" == "$pgfrom" ]]; then
      ok "3.2.6 空批：游标原样回显（$next）"
    else
      bad "3.2.6 空批游标" "exit=$code next=$next want=$pgfrom | $(printf '%s' "$out" | head -c 600)"
    fi
    assert "3.2.7 不给 offset 的起点语义是分区最早一条" 0 "\"value\":\"$(b64 paging-0)\"" -- \
      L mq consume --instance app --topic "$TOPIC" --max-messages 1 --wait 5s
  fi
fi
if [[ "$MODE" == "kafka-sasl" ]]; then
  assert "3.3 SCRAM 实例读回自己发出的消息（独立 topic）" 0 "\"value\":\"$(b64 "hello-scram")\"" -- \
    L mq consume --instance scram --topic "$TOPIC-scram" --max-messages 1 --wait 5s
fi

# ---------- 4. 元数据（Kafka 专属：分区与首末 offset） ----------
if [[ "$DRIVER" == "kafka" ]]; then
  section "4. 元数据（分区 / offsets）"
  assert "4.1 partitions 至少一个分区" 0 '"count":1' -- L mq partitions --instance app --topic "$TOPIC"
  assert "4.2 offsets 可读条数 ≥1" 0 '"available":' -- L mq offsets --instance app --topic "$TOPIC"
  out="$(L mq offsets --instance app --topic "$TOPIC" 2>/dev/null)"
  if [[ "$out" == *'"available":0'* ]]; then
    bad "4.3 offsets 可用条数非零" "$(printf '%s' "$out" | head -c 600)"
  else
    ok "4.3 offsets 可用条数非零"
  fi
  # 4.4 组面：不带 --group 走 ListGroups，不碰组协调者，因此不会引入上一条注释里
  # 说的 `[15] Group Coordinator Not Available` 时序。
  assert "[E0:kafka] 4.4 groups 列组可达（ListGroups）" 0 '"groups":' -- \
    L mq groups --instance app
  # 4.4b 组**详情**（--group）：走 DescribeGroups + ListOffsets + OffsetFetch → 逐分区 lag。
  # 组名固定，但**先真消费一批**：组消费会 JoinGroup 并在返回后提交位点，之后这个组
  # 一定存在、协调者也已选好，不必赌"新组名立刻可见"（v0.4.7 时正是因此在 CI 里跳过）。
  if [[ "$MODE" == "kafka" ]]; then
    # 组消费要 JoinGroup，而组协调者依赖内部 topic __consumer_offsets——它由**第一次组操作**
    # 懒创建，在那之前 broker 回 `[16] Not Coordinator For Group`（插件如实映射成
    # CONNECT_FAILED(5)，这是分类正确、不是断言失败）。实测：刚建好的 broker 上第一轮
    # 3 次×2s 重试仍不够，broker 热了之后一次就过。所以窗口放到 8 次×5s（≤40s），
    # 并且在重试里打印失败码，避免"偶尔红"变成"不知道为什么红"。
    for attempt in 1 2 3 4 5 6 7 8; do
      pre="$(L mq consume --instance app --topic "$TOPIC" --group loom-ci-g --max-messages 1 --wait 5s 2>&1)"; precode=$?
      [[ "$precode" == 0 ]] && break
      echo "  （4.4b 预热第 $attempt 次：exit=$precode $(printf '%s' "$pre" | grep -o '"message":"[^"]*"' | head -c 120)）"
      sleep 5
    done
    if [[ "$precode" == 0 ]]; then
      out="$(L mq groups --instance app --group loom-ci-g 2>/dev/null)"; code=$?
      if [[ "$code" == 0 && "$out" == *'"member_count":'* && "$out" == *'"offsets":'* &&
            "$out" == *'"lag":'* && "$out" == *'"total_lag":'* ]]; then
        ok "[E0:kafka] 4.4b groups --group 详情：成员/逐分区 committed/lag/total_lag 都在"
      else
        bad "4.4b 组详情字段" "exit=$code | $(printf '%s' "$out" | head -c 600)"
      fi
    else
      bad "4.4b 前置组消费" "exit=$precode | $(printf '%s' "$pre" | head -c 600)"
    fi
  fi
  # 4.5 未知 topic：`[3]` 是**服务端语义**，插件只做原样透传 → GENERIC(1)。
  # 前提是 broker 关掉 `auto.create.topics.enable`：开着的话元数据请求会顺手把 topic
  # 建出来，这条路径永远走不到（实测 consume 会退回"窗口内没有消息"，ok:true）。
  # 用 `partitions` 而不是 `consume` 断言，是因为元数据命令不做窗口等待，失败即报。
  assert "[E1:kafka] 4.5 未知 topic → exit 1 + [3] 原文" 1 "Unknown Topic Or Partition" -- \
    L mq partitions --instance app --topic loom-no-such-topic
fi

# ---------- 5. 错误原文保真（N16） ----------
section "5. 目标系统错误原文（不改写、不加前缀）"
case "$MODE" in
  kafka|kafka-paging|mqtt)
    out="$(L mq consume --instance dead --topic "$TOPIC" --wait 2s 2>/dev/null)"; code=$?
    if [[ "$code" == "5" && "$out" == *'"ok":false'* && "$out" == *"refused"* ]]; then
      ok "[E5:$BACKEND] 5.1 连不上 → exit 5 + 原文含 refused"
    else
      bad "5.1 连接失败原文" "exit=$code | $(printf '%s' "$out" | head -c 600)"
    fi
    # 线协议是 `<CODE>: <message>`，但信封 message 只能是原文——前缀漏出即 N16 违例。
    if [[ "$out" == *'"message":"CONNECT_FAILED: '* ]]; then
      bad "5.2 message 不带 code 前缀" "$(printf '%s' "$out" | head -c 600)"
    else
      ok "5.2 message 不带 code 前缀"
    fi
    # 5.3 我方 --timeout 先到 → 6：`--wait 5s` 远大于 `--timeout 1s`，只有"我们的时钟到了"
    # 这一种可能。插件侧不许把它报成"窗口里没有消息"（ADR-078 的同一原则在 MQ 上的形态）。
    # 不给 --group：本 topic 单分区（4.1 断言 count:1），无组消费合法；新组名会先撞
    # `[15] Group Coordinator Not Available`（`__consumer_offsets` 尚未建好），那是 5 不是 6。
    assert "[E6:$BACKEND] 5.3 --wait 5s + --timeout 1s → exit 6 TIMEOUT" 6 '"code":"TIMEOUT"' -- \
      L mq consume --instance app --topic "$TOPIC" --wait 5s --timeout 1s
    ;;
  kafka-sasl)
    # 不给 tls_ca：真 TLS 握手必须因为证书链不可信而失败（证明 tls_ca 不是摆设）。
    assert "[E5:kafka] 5.1 tls_ca 缺失 → exit 5 + x509 证书错误原文" 5 "certificate" -- \
      L mq publish --instance no-ca --topic "$TOPIC" --value probe
    assert "[E5:kafka] 5.2 错密码 → exit 5 + 原文含认证失败" 5 "uthenticat" -- \
      L mq publish --instance bad-pass --topic "$TOPIC" --value probe
    assert "[E5:kafka] 5.3 SCRAM 用户走 PLAIN → exit 5（机制差异真实存在）" 5 "uthenticat" -- \
      L mq publish --instance plain-as-scram --topic "$TOPIC" --value probe
    ;;
  mqtt-auth)
    # 通配符出现在**发布**主题里是 MQTT 协议违规：broker 直接断连。
    # 它既不是"连不上"也不是"没权限"，所以必须是 GENERIC(1) + paho 原文——
    # 也证明宿主没有替 broker 判协议（没有把协议违规改写成参数错误）。
    assert "[E1:mqtt] 5.0 通配符主题发布 → exit 1 GENERIC（broker 拒绝）" 1 '"code":"GENERIC"' -- \
      L mq publish --instance app --topic "$TOPIC/#" --value probe
    assert "[E5:mqtt] 5.1 错密码 → exit 5 + 原文含 not authorized" 5 "uthoriz" -- \
      L mq publish --instance bad-pass --topic "$TOPIC" --value probe
    assert "[E5:mqtt] 5.2 匿名被拒（allow_anonymous=false 真实生效）" 5 "uthoriz" -- \
      L mq publish --instance anon --topic "$TOPIC" --value probe
    ;;
esac

# ---------- 6. 协议契约 ----------
section "6. Agent 协议契约"
out="$(L mq publish --instance app --topic "$TOPIC" --value "probe" 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "6.1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "6.1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == '{"envelope_version":1,'* ]]; then ok "6.2 信封首键 envelope_version"; else bad "6.2 envelope_version" "$(printf '%s' "$out" | head -c 120)"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *"\"plugin\":\"mq-$DRIVER\""* ]]; then ok "6.3 instance/plugin 定位"; else bad "6.3 定位字段" "$(printf '%s' "$out" | head -c 600)"; fi

# ---------- 汇总 ----------
printf '\n\033[1m====== 结果（%s）======\033[0m\n' "$MODE"
printf '  PASS: %d\n  FAIL: %d\n' "$pass" "$fail"
if [[ "$fail" -gt 0 ]]; then printf '\n\033[31m验收未通过\033[0m\n'; exit 1; fi
printf '\n\033[32m验收通过：mq-%s 与真实后端闭环（%s）\033[0m\n' "$DRIVER" "$MODE"
