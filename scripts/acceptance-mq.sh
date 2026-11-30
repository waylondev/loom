#!/usr/bin/env bash
# loom 真实消息后端冒烟验收（Kafka / MQTT）——CI 用，也可本机跑。
#
# 与 acceptance-backend.sh（DB）同一套形状：连上、发、收、元数据、错误原文、协议契约。
# 它存在的理由同样是"把代码+单测绿升级成真连真跑"：
# M3 里程碑里 Kafka / MQTT 只有单测，没有真实服务端闭环（09 §8.3 的剩余缺口）。
#
# 用法：
#   KAFKA_BROKERS=127.0.0.1:9092 bash scripts/acceptance-mq.sh kafka
#   MQTT_BROKER=tcp://127.0.0.1:1883 bash scripts/acceptance-mq.sh mqtt
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

DRIVER="${1:-}"
case "$DRIVER" in
  kafka) BROKERS="${KAFKA_BROKERS:?需要 KAFKA_BROKERS，如 127.0.0.1:9092}" ;;
  mqtt)  BROKER="${MQTT_BROKER:?需要 MQTT_BROKER，如 tcp://127.0.0.1:1883}" ;;
  *) echo "用法: $0 <kafka|mqtt>"; exit 2 ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://proxy.golang.org,direct}"
export CGO_ENABLED=0

WORK="$ROOT/dist/acceptance-mq-$DRIVER"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"
TOPIC="loom-ci-$DRIVER"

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
(cd "plugins/mq-$DRIVER" && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-mq-$DRIVER" .) \
  || { echo "mq-$DRIVER 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "$DRIVER"

# ---------- 1. 配置（授权归 broker 侧 ACL，这里只有"连哪儿"） ----------
if [[ "$DRIVER" == "kafka" ]]; then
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
else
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
fi
L() { "$BIN" --home "$WORK" "$@"; }

# ---------- 2. 发 ----------
section "2. 发送通道"
assert "2.1 publish 成功（回真实 partition/offset）" 0 '"offset":' -- \
  L mq publish --instance app --topic "$TOPIC" --value "hello-$DRIVER"
if [[ "$DRIVER" == "kafka" ]]; then
  assert "2.2 publish 落在配置的 partition 0" 0 '"partition":0' -- \
    L mq publish --instance app --topic "$TOPIC" --value "hello2"
else
  assert "2.2 retained 发布（订阅者上线即收到）" 0 '"retain":true' -- \
    L mq publish --instance app --topic "$TOPIC" --value "hello-$DRIVER" --retain
fi

# ---------- 3. 收（真实回环，base64 载荷逐字对账） ----------
section "3. 接收通道（一次性有界）"
if [[ "$DRIVER" == "kafka" ]]; then
  assert "3.1 consume(offset=0) 取回首条载荷" 0 '"value":"aGVsbG8ta2Fma2E="' -- \
    L mq consume --instance app --topic "$TOPIC" --offset 0 --max-messages 1 --wait 5s
else
  assert "3.1 consume 取回 retained 载荷" 0 '"value":"aGVsbG8tbXF0dA=="' -- \
    L mq consume --instance app --topic "$TOPIC" --max-messages 1 --wait 3s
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
fi

# ---------- 5. 错误原文保真（N16） ----------
section "5. 目标系统错误原文（不改写、不加前缀）"
out="$(L mq consume --instance dead --topic "$TOPIC" --wait 2s 2>/dev/null)"; code=$?
if [[ "$code" == "5" && "$out" == *'"ok":false'* && "$out" == *"refused"* ]]; then
  ok "5.1 连不上 → exit 5 + 原文含 refused"
else
  bad "5.1 连接失败原文" "exit=$code | $(printf '%s' "$out" | head -c 600)"
fi
# 线协议是 `<CODE>: <message>`，但信封 message 只能是原文——前缀漏出即 N16 违例。
if [[ "$out" == *'"message":"CONNECT_FAILED: '* ]]; then
  bad "5.2 message 不带 code 前缀" "$(printf '%s' "$out" | head -c 600)"
else
  ok "5.2 message 不带 code 前缀"
fi

# ---------- 6. 协议契约 ----------
section "6. Agent 协议契约"
out="$(L mq publish --instance app --topic "$TOPIC" --value "probe" 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "6.1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "6.1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == '{"envelope_version":1,'* ]]; then ok "6.2 信封首键 envelope_version"; else bad "6.2 envelope_version" "$(printf '%s' "$out" | head -c 120)"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *"\"plugin\":\"mq-$DRIVER\""* ]]; then ok "6.3 instance/plugin 定位"; else bad "6.3 定位字段" "$(printf '%s' "$out" | head -c 600)"; fi

# ---------- 汇总 ----------
printf '\n\033[1m====== 结果（%s）======\033[0m\n' "$DRIVER"
printf '  PASS: %d\n  FAIL: %d\n' "$pass" "$fail"
if [[ "$fail" -gt 0 ]]; then printf '\n\033[31m验收未通过\033[0m\n'; exit 1; fi
printf '\n\033[32m验收通过：mq-%s 与真实后端闭环\033[0m\n' "$DRIVER"
