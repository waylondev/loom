#!/usr/bin/env bash
# loom grpc:raw 的 **反射派生能力** 验收（ADR-128）—— CI 用，也可本机直接跑。
#
# 存在的理由：这条链路跨了四层（服务反射 → 描述符集 → 能力声明 → 宿主命令树 → 线上消息），
# 单测各自只能证一段：
#   - 插件单测证"反射能读成描述符集、声明形状对不对"，证不了"宿主真的照着这份声明长出了
#     --name / --count 这些 flag"；
#   - 宿主单测证"声明会进命令树"，证不了"点下去真的发出了 /echo.v1.Echo/Say 这条消息"。
# 所以这里用 testserver（手搓描述符的 echo 服务）把"反射 → 声明 → 命令 → 线上消息"钉成断言链。
#
# 覆盖：
#   1. spec 走反射能拿到描述符集（绝对路径 + 64 位摘要），流式方法如实进 skipped
#   2. spec --file 对同一份描述符集给出**逐字相同**的声明（摘要是判据，不是装饰）
#   3. 声明进命令树 + schema 自省同源
#   4. 具名字段 flag / --request JSON / --metadata 各打一次真调用，服务端回显逐项对账
#   5. 冲突与错参（--request + flag、坏 JSON、未知方法）都是**立刻**的参数错
#   6. gRPC 状态码是数据（NOT_FOUND 走 result），传输失败才是 error（CONNECT_FAILED）
#   7. 描述符集换了、声明没换 → 连接期 fail-closed，message 给出照做的修法
#
# 用法：bash scripts/acceptance-grpc-declarative.sh
# 退出码：0 全通过；1 有失败。
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

winpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

WORK="$(winpath "$ROOT/dist/acceptance-grpc")"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"
HOME_DIR="$WORK/home"

PLUG_EXT=""
[[ "${OS:-}" == "Windows_NT" ]] && PLUG_EXT=".exe"

export MSYS2_ARG_CONV_EXCL='*'
export MSYS_NO_PATHCONV=1

PY="${PYTHON:-}"
if [[ -z "$PY" ]]; then
  for c in python3 python; do
    if command -v "$c" >/dev/null 2>&1; then PY="$c"; break; fi
  done
fi

source "$ROOT/scripts/lib-assert.sh"

if [[ -z "$PY" ]]; then
  skip "0 前置条件" "缺 python3/python（解析信封）"
  lib_summary "grpc:raw/reflection" "跳过：无 python"
  exit 1
fi

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + grpc:raw + 测试服务）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR" "$HOME_DIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
(cd plugins/grpc && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-grpc-raw$PLUG_EXT" .) \
  || { echo "grpc:raw 构建失败"; exit 1; }
(cd plugins/grpc && GOWORK=off go build -o "$WORK/echo-server$PLUG_EXT" ./testserver/cmd) \
  || { echo "测试服务构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "grpc:raw"

# ---------- 1. 起 echo 服务（含反射） ----------
section "1. echo 服务（手搓描述符 + 反射）"
"$WORK/echo-server$PLUG_EXT" -addr 127.0.0.1:0 > "$WORK/srv.out" 2> "$WORK/srv.err" &
SRV_PID=$!
trap 'kill $SRV_PID 2>/dev/null' EXIT

ADDR=""
for _ in $(seq 1 50); do
  ADDR="$(head -n1 "$WORK/srv.out" 2>/dev/null | tr -d '\r')"
  [[ -n "$ADDR" ]] && break
  sleep 0.1
done
if [[ -z "$ADDR" ]]; then
  bad "1.1 服务启动" "读不到监听地址：$(head -c 300 "$WORK/srv.err" 2>/dev/null)"
  lib_summary "grpc:raw/reflection"
  exit 1
fi
ok "1.1 服务启动" "$ADDR"

PLUG="$PLUGDIR/loom-plugin-grpc-raw$PLUG_EXT"

# ---------- 2. spec：反射 → 描述符集 + 声明 ----------
section "2. spec（反射 → 描述符集 → 声明）"
"$PLUG" spec --target "$ADDR" --out "$WORK/echo.pb" > "$WORK/decl.json" 2> "$WORK/decl.err"
DECL_EXIT=$?
if [[ $DECL_EXIT -ne 0 ]]; then
  bad "2.1 spec 反射生成" "exit=$DECL_EXIT | $(head -c 400 "$WORK/decl.err")"
else
  ok "2.1 spec 反射生成" "$(grep -o '"grpc.echo_v1_echo_say"' "$WORK/decl.json" | head -1)"
fi

# decl_field <expr> —— 在声明 JSON 上求值（d 是声明对象）
decl_field() {
  "$PY" -c 'import json,sys
d=json.load(open(sys.argv[1]))
sys.exit(0 if eval(sys.argv[2]) else 1)' "$WORK/decl.json" "$1"
}

if decl_field 'd["spec_file"].startswith("/") and len(d["spec_sha256"])==64'; then
  ok "2.2 spec_file 绝对 + 摘要 64 位" "$("$PY" -c 'import json;d=json.load(open("'"$WORK"'/decl.json"));print(d["spec_sha256"][:12])')"
else
  bad "2.2 spec_file 绝对 + 摘要 64 位" "$(head -c 300 "$WORK/decl.json")"
fi

if decl_field 'sorted(d["capabilities"])==["grpc.echo_v1_echo_fail","grpc.echo_v1_echo_say","grpc.echo_v1_echo_slow","grpc.echo_v1_echo_watch"]'; then
  ok "2.3 能力面 = 三个一元方法 + 一个服务端流" "say/fail/slow/watch"
else
  bad "2.3 能力面形状" "$(head -c 300 "$WORK/decl.json")"
fi

if decl_field 'not d.get("skipped")'; then
  ok "2.4 没有客户端流 → skipped 为空（有的话必须出现在这里）" "empty"
else
  bad "2.4 skipped 应为空" "$(head -c 300 "$WORK/decl.json")"
fi

if decl_field '"request" in d["capabilities"]["grpc.echo_v1_echo_say"]["input"]["properties"] and "tags" not in d["capabilities"]["grpc.echo_v1_echo_say"]["input"]["properties"]'; then
  ok "2.5 标量展开成 flag、repeated 只走 --request" "name/count/ratio/debug"
else
  bad "2.5 入参形状" "$(head -c 400 "$WORK/decl.json")"
fi

SHA="$(grep -o '"spec_sha256": "[a-f0-9]*"' "$WORK/decl.json" | head -1 | cut -d'"' -f4)"

# 2.6 同一份描述符集回读 → 声明逐字相同
"$PLUG" spec --file "$WORK/echo.pb" > "$WORK/decl2.json" 2>/dev/null
if "$PY" - "$WORK/decl.json" "$WORK/decl2.json" <<'PY'
import json,sys
a=json.load(open(sys.argv[1])); b=json.load(open(sys.argv[2]))
sys.exit(0 if a==b else 1)
PY
then
  ok "2.6 反射与 --file 生成逐字相同" "sha=$SHA"
else
  bad "2.6 反射与 --file 生成逐字相同" "两份声明不一致（摘要不稳定会让漂移检测变成假警报）"
fi

# 2.7 --yaml 只出 capabilities 段
"$PLUG" spec --file "$WORK/echo.pb" --yaml > "$WORK/caps.yaml" 2>/dev/null
if head -n1 "$WORK/caps.yaml" | grep -qx 'capabilities:'; then
  ok "2.7 --yaml 出可落盘的 capabilities 段" "$(wc -l < "$WORK/caps.yaml" | tr -d ' ') 行"
else
  bad "2.7 --yaml" "$(head -c 200 "$WORK/caps.yaml")"
fi

# 2.8 目标端口没人监听 → spec 立刻失败（不是静默空声明）
"$PLUG" spec --target 127.0.0.1:1 --out "$WORK/none.pb" > /dev/null 2> "$WORK/none.err"
if [[ $? -eq 2 ]] && grep -q "v1 的错误" "$WORK/none.err"; then
  ok "2.8 反射连不上 → exit 2，且两代协议的错误都在 message 里" "$(head -c 60 "$WORK/none.err")"
else
  bad "2.8 反射连不上 → exit 2" "$(head -c 300 "$WORK/none.err")"
fi

# ---------- 3. 声明进命令树 ----------
section "3. 声明 → 命令树"
# 插件不放 <home>/plugins 也行，但放这儿最省事：宿主按 --home 找插件目录，manifest 由二进制握手给出，
# 不需要 `plugin install`（那一步要 index.json，且会把"装得上"混进"声明对不对"这条链）。
mkdir -p "$HOME_DIR/plugins"
cp "$PLUG" "$HOME_DIR/plugins/$(basename "$PLUG")"
cat > "$HOME_DIR/config.yaml" <<EOF
instances:
  - id: echo
    plugin: grpc:raw
    capabilities_file: $WORK/caps.yaml
    config:
      url: $ADDR
      spec: $WORK/echo.pb
      spec_sha256: $SHA
EOF
LOOM() { "$BIN" --home "$HOME_DIR" "$@"; }
LOOMI() { "$BIN" --home "$HOME_DIR" "$@" -i echo; }

# --help 走 stderr（不是 stdout：帮助是人读的旁白，不是能力结果），所以单独一条断言原语。
assert_help() {
  local desc="$1" want="$2"; shift 2; [[ "${1:-}" == "--" ]] && shift
  local out
  out="$("$@" 2>&1)"
  if [[ "$out" == *"$want"* ]]; then ok "$desc" "$want"; else bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 300)"; fi
}
assert_help "3.1 命令树长出派生命令" "echo-v1-echo-say" -- LOOM grpc --help
assert_help "3.2 内建 grpc.call 仍在" "grpc.call" -- LOOM grpc --help
assert "3.3 schema 自省与命令面同源" 0 "grpc.echo_v1_echo_say" -- LOOM schema

# ---------- 4. 真调用 ----------
section "4. 真调用（服务端回显对账）"
# assert_resp <desc> <py-expr> -- <cmd...>   r 是 protojson 解析后的 response
assert_resp() {
  local desc="$1" expr="$2"; shift 2; [[ "${1:-}" == "--" ]] && shift
  local out code
  out="$("$@" 2>"$LIB_ERR")"; code=$?
  if [[ "$code" != "0" ]]; then
    bad "$desc" "exit=$code | $(printf '%s' "$out" | head -c 400)"; return
  fi
  if printf '%s' "$out" | "$PY" -c 'import json,sys
e=json.load(sys.stdin)
assert e["ok"] is True, e.get("error")
r=json.loads(e["result"]["response"])
sys.exit(0 if eval(sys.argv[1]) else 1)' "$expr" 2>"$LIB_ERR"; then
    ok "$desc" "$expr"
  else
    bad "$desc" "$expr 不成立 | $(head -c 200 "$LIB_ERR")"
  fi
}

assert_resp "4.1 标量 flag 进消息（string/int/float/bool）" \
  'r["text"]=="hi 王怡彤|||0.5|true||0|0|0||0"' -- LOOMI grpc echo-v1-echo-say --name 王怡彤 --count 3 --ratio 0.5 --debug
assert_resp "4.2 --request 还原嵌套与 repeated" \
  'r["text"]=="hi n|a,b|t|0|false||0|0|0||0"' -- LOOMI grpc echo-v1-echo-say --request '{"name":"n","tags":["a","b"],"nested":{"tag":"t"}}'
assert_resp "4.3 --metadata 真的到了线上" \
  '"|cli-1|" in r["text"]' -- LOOMI grpc echo-v1-echo-say --request '{"name":"m"}' --metadata '{"x-cli":"cli-1"}'
assert "4.4 header 回显到 result.metadata" 0 '"x-server":"loom-test"' -- LOOMI grpc echo-v1-echo-say --name x
assert "4.5 grpc.call 走原始方法名" 0 '"status_code":0' -- LOOMI grpc call --method echo.v1.Echo/Say --request '{"name":"c"}'
assert_resp "4.6 枚举名 / bytes(base64) / 类型边界值都按 proto 语义发出" \
  '"2147483647|9223372036854775807|2|000102|" in r["text"]' -- \
  LOOMI grpc echo-v1-echo-say --state PAUSED --blob AAEC --small 2147483647 --big 9223372036854775807

# ---------- 5. 错参（全部立刻失败，不碰网络） ----------
section "5. 错参"
assert "5.1 --request 与字段 flag 互斥" 2 "不能同时给" -- LOOMI grpc echo-v1-echo-say --request '{"name":"n"}' --name o
assert "5.2 坏 JSON → BAD_ARGUMENT" 2 "不是合法的请求 JSON" -- LOOMI grpc echo-v1-echo-say --request '{oops}'
assert "5.3 未知方法 → SERVICE_NOT_AVAILABLE" 4 "没有方法" -- LOOMI grpc call --method echo.v1.Echo/Nope
assert "5.4 未声明的能力不存在命令" 2 "unknown command" -- LOOMI grpc echo-v1-nope
# 类型边界：这些命令若被静默接受，对端收到的就是另一个数（int32 环绕、uint64 变负数、float32 变 Inf）。
assert "5.5 int32 越界 → BAD_ARGUMENT（不环绕）" 2 "超出 int32 范围" -- LOOMI grpc echo-v1-echo-say --small 5000000000
assert "5.6 uint64 负数 → BAD_ARGUMENT" 2 "不能为负" -- LOOMI grpc echo-v1-echo-say --big -1
assert "5.7 float32 越界 → BAD_ARGUMENT（不变 Inf）" 2 "超出 float32 范围" -- LOOMI grpc echo-v1-echo-say --small-ratio 1e300
assert "5.8 非法枚举值 → BAD_ARGUMENT" 2 "不是枚举值" -- LOOMI grpc echo-v1-echo-say --state NOPE
assert "5.9 非法 base64 → BAD_ARGUMENT" 2 "不是合法的 base64" -- LOOMI grpc echo-v1-echo-say --blob '!!'

# ---------- 6. 状态码是数据 ----------
section "6. gRPC 状态是数据"
OUT="$(LOOMI grpc echo-v1-echo-fail --name x 2>/dev/null)"; CODE=$?
if [[ "$CODE" == "0" ]] && printf '%s' "$OUT" | grep -q '"status_code":5'; then
  ok "6.1 NOT_FOUND 走 result（ok=true / exit 0）" "status_code=5"
else
  bad "6.1 NOT_FOUND 走 result" "exit=$CODE | $(printf '%s' "$OUT" | head -c 300)"
fi
# 超时归因：服务端睡 5s，宿主 --timeout 1s 先到 → TIMEOUT(6)，且不静默重试。
assert "6.3 服务端不回应 → TIMEOUT(6)（不是 CONNECT_FAILED）" 6 "TIMEOUT" -- \
  "$BIN" --home "$HOME_DIR" grpc echo-v1-echo-slow --name s --timeout 1s -i echo
if printf '%s' "$OUT" | grep -q 'no such echo: x'; then
  ok "6.2 status_message 原文透传" "no such echo: x"
else
  bad "6.2 status_message 原文透传" "$(printf '%s' "$OUT" | head -c 300)"
fi

# ---------- 6.5 服务端流（有界采集） ----------
section "6.5 服务端流"
OUT="$(LOOMI grpc echo-v1-echo-watch --name w --count 3 2>/dev/null)"; CODE=$?
if [[ "$CODE" == "0" ]] && printf '%s' "$OUT" | grep -q '"count":3' && printf '%s' "$OUT" | grep -q '"complete":true'; then
  ok "6.5.1 自然结束 → 收全 3 条 / complete=true" "count=3"
else
  bad "6.5.1 自然结束收 3 条" "exit=$CODE | $(printf '%s' "$OUT" | head -c 300)"
fi
OUT="$(LOOMI grpc echo-v1-echo-watch --name w --count 10 --max-messages 2 2>/dev/null)"; CODE=$?
if [[ "$CODE" == "0" ]] && printf '%s' "$OUT" | grep -q '"count":2' && printf '%s' "$OUT" | grep -q '"truncated":true'; then
  ok "6.5.2 收满上限就关流 → truncated=true（不挂死）" "count=2"
else
  bad "6.5.2 收满上限关流" "exit=$CODE | $(printf '%s' "$OUT" | head -c 300)"
fi
if printf '%s' "$OUT" | grep -q 'tick 1/10 w'; then
  ok "6.5.3 流内消息原文透传" "tick 1/10 w"
else
  bad "6.5.3 流内消息原文透传" "$(printf '%s' "$OUT" | head -c 300)"
fi
assert "6.5.4 --max-messages 0 → BAD_ARGUMENT" 2 "必须 >= 1" -- LOOMI grpc echo-v1-echo-watch --name w --max-messages 0

# ---------- 7. fail-closed ----------
section "7. fail-closed"
"$PY" - "$HOME_DIR/config.yaml" <<'PY'
import sys,re
p=sys.argv[1]; s=open(p).read()
open(p,'w').write(s.replace('spec_sha256: ','spec_sha256: dead',1))
PY
assert "7.1 描述符集换过、声明没换 → 连接期报错" 5 "不是同一份" -- LOOMI grpc echo-v1-echo-say --name x
"$PY" - "$HOME_DIR/config.yaml" <<'PY'
import sys
p=sys.argv[1]; s=open(p).read()
open(p,'w').write(s.replace('spec_sha256: dead','spec_sha256: ',1))
PY

kill $SRV_PID 2>/dev/null
wait $SRV_PID 2>/dev/null
assert "7.2 服务停了 → CONNECT_FAILED（不是空 result）" 5 "CONNECT_FAILED" -- LOOMI grpc echo-v1-echo-say --name x

lib_summary "grpc:raw/reflection" "验收通过：服务反射 → 声明 → 命令树 → 线上消息闭环"
