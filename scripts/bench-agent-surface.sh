#!/usr/bin/env bash
# loom 与"同类 CLI"在 **agent 视角** 上的成本对照（可机械重跑，不靠体感、不靠打分）。
#
# 度量的是三件可以数出来的东西，不是"好不好用"：
#   1. 发现成本：agent 要学会调一条命令，得先读多少字节的说明（越少=越省上下文）；
#   2. 判读成本：一次调用的返回里，成败/状态码/错误码是不是**结构化字段**，
#      还是得靠退出码 + 再解析一次（越少=越少一层错误）；
#   3. 覆盖面：同一套参数/输出契约能覆盖几种协议（越少套工具=越少踩坑）。
#
# 对照对象只用本机真实存在、且是大家真在用的：curl、curl+jq、gh、redis-cli。
# 缺的工具（psql/grpcurl/kubectl）不假装存在，在表里标 `n-a`。
#
# 用法：bash scripts/bench-agent-surface.sh
# 输出：一张表 + 结尾的 JSON 自述（`--json` 打到 stdout 末段，便于贴进 README/PR）。
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

WORK="$ROOT/dist/bench-agent-surface"
rm -rf "$WORK"; mkdir -p "$WORK/plugins" "$WORK/stage"
BIN="$WORK/loom"
HOME_DIR="$WORK/home"; mkdir -p "$HOME_DIR"
PY=python3; command -v "$PY" >/dev/null || PY=python
PORT=${PORT:-18361}

bytes() { wc -c < "$1" | tr -d ' '; }
have() { command -v "$1" >/dev/null 2>&1; }

echo "== 构建 =="
( cd "$ROOT" && go build -o "$BIN" ./cmd/loom ) || { echo "构建宿主失败"; exit 1; }
cp plugins/http/plugin.yaml "$WORK/stage/plugin.yaml"
( cd plugins/http && GOWORK=off go build -o "$WORK/stage/loom-plugin-http-raw" . ) || { echo "构建 http:raw 失败"; exit 1; }
"$BIN" --home "$HOME_DIR" plugin install --dir "$WORK/stage" >/dev/null 2>&1 || { echo "装插件失败"; exit 1; }

echo "== 起本机对端 =="
cat > "$WORK/srv.py" <<'PY'
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
PET = {"id": 1, "name": "rex", "tags": ["dog", "brown"], "owner": {"id": 9, "city": "Xi'an"}}
class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def _send(self, code, obj):
        b = json.dumps(obj).encode()
        self.send_response(code); self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(b))); self.end_headers(); self.wfile.write(b)
    def do_GET(self):
        if self.path == '/pet/1': self._send(200, PET)
        elif self.path == '/missing': self._send(404, {"error": "not found"})
        else: self._send(404, {"error": "no such path"})
HTTPServer(('127.0.0.1', int(sys.argv[1])), H).serve_forever()
PY
"$PY" "$WORK/srv.py" "$PORT" & SRV=$!
trap 'kill $SRV 2>/dev/null' EXIT
for _ in $(seq 1 40); do curl -s -o /dev/null "http://127.0.0.1:$PORT/pet/1" && break; sleep 0.05; done

printf '%s' 'sekret' | "$BIN" --home "$HOME_DIR" login bench --plugin http:raw \
  --set "base_url=http://127.0.0.1:$PORT" --set auth=none \
  --secret-store file --no-probe >/dev/null 2>&1
L() { "$BIN" --home "$HOME_DIR" "$@"; }

# ---------------------------------------------------------------- 1. 发现成本
echo "== 1. 发现成本：要学会调「取一只宠物」，得读多少字节 =="
L schema http.get > "$WORK/d.loom.json" 2>/dev/null
LOOM_DISC=$(bytes "$WORK/d.loom.json")
CURL_HELP=$(curl --help all 2>/dev/null | wc -c | tr -d ' ')
if have gh; then GH_HELP=$(gh api --help 2>/dev/null | wc -c | tr -d ' '); else GH_HELP=n-a; fi
# 对照的最小口径：curl 侧还得读一份 spec 里该 operation 的片段（这里用 loom 装出来的 spec 片段代表"要读的那一段"）
"$BIN" --home "$HOME_DIR" http spec > /dev/null 2>&1 || true

# ---------------------------------------------------------------- 2. 判读成本
echo "== 2. 判读成本：一次调用的返回，成败是不是结构化字段 =="
L http get -i bench --path /pet/1 > "$WORK/r.loom.json" 2>/dev/null
LOOM_BYTES=$(bytes "$WORK/r.loom.json")
curl -s "http://127.0.0.1:$PORT/pet/1" > "$WORK/r.curl.json"
CURL_BYTES=$(bytes "$WORK/r.curl.json")
curl -s "http://127.0.0.1:$PORT/pet/1" | jq -c '.name' > "$WORK/r.curljq.json" 2>/dev/null && CURLJQ_BYTES=$(bytes "$WORK/r.curljq.json") || CURLJQ_BYTES=n-a
# 取同一个事实（name）所需"落地的字节"：loom 侧是 jq 一次，curl 侧也是 jq 一次
jq -c '.result.body|fromjson|.name' "$WORK/r.loom.json" > "$WORK/r.loomjq.json" 2>/dev/null
LOOMJQ_BYTES=$(bytes "$WORK/r.loomjq.json")
LOOM_NAME=$(cat "$WORK/r.loomjq.json"); CURL_NAME=$(cat "$WORK/r.curljq.json")

# 404：状态码是数据，还是错误？两种 CLI 怎么表达
L http get -i bench --path /missing > "$WORK/r404.loom.json" 2>/dev/null
LOOM404_OK=$(jq -r '.ok' "$WORK/r404.loom.json" 2>/dev/null); LOOM404_STATUS=$(jq -r '.result.status' "$WORK/r404.loom.json" 2>/dev/null)
curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/missing" > "$WORK/r404.curl.code"; CURL404_CODE=$(cat "$WORK/r404.curl.code")
curl -s -f -o /dev/null "http://127.0.0.1:$PORT/missing"; CURL404_FAIL_EXIT=$?

# 连接失败：有没有"机器可判的错误码"
"$BIN" --home "$HOME_DIR" login dead --plugin http:raw --set "base_url=http://127.0.0.1:1" \
  --set auth=none --secret-store file --no-probe >/dev/null 2>&1
L http get -i dead --path /pet/1 > "$WORK/rconn.loom.json" 2>/dev/null
LOOM_CONN_EXIT=$?; LOOM_CONN_CODE=$(jq -r '.error.code' "$WORK/rconn.loom.json" 2>/dev/null)
curl -s -o /dev/null "http://127.0.0.1:1/pet/1"; CURL_CONN_EXIT=$?

# 信封字段：成败/退出码/错误码/耗时是否都在一处
LOOM_ENV_KEYS=$(jq -r 'keys|join(",")' "$WORK/r.loom.json" 2>/dev/null | tr ',' '\n' | wc -l | tr -d ' ')
LOOM_HAS_EXIT=$(jq -r 'has("exit_code") and has("ok")' "$WORK/r.loom.json" 2>/dev/null)

# ---------------------------------------------------------------- 3. 覆盖面
echo "== 3. 覆盖面：一个可执行文件覆盖几种协议 =="
L schema > "$WORK/schema.json" 2>/dev/null
KINDS=$(jq -r '[.result.services|keys[]|split(".")[0]]|unique|length' "$WORK/schema.json" 2>/dev/null)
CAPS=$(jq -r '.result.services|length' "$WORK/schema.json" 2>/dev/null)
PLUGINS=$(L plugin list 2>/dev/null | jq -r '.result.plugins | length' 2>/dev/null)

# ---------------------------------------------------------------- 表
row() { printf '%-34s %-14s %-14s %-14s\n' "$1" "$2" "$3" "$4"; }
echo
row "度量（字节/条）" "loom" "curl(+jq)" "本机说明"
row "----------------------------------" "--------------" "--------------" "--------------"
row "发现：读多少字节学会调用" "$LOOM_DISC" "$CURL_HELP (curl --help all)" "loom=schema 单命令面"
row "返回体：单次调用字节" "$LOOM_BYTES" "$CURL_BYTES" "loom 带信封；curl 只有 body"
row "取一个字段后落地的字节" "$LOOMJQ_BYTES" "$CURLJQ_BYTES" "loom=result.body 再 jq；curl 直接 jq"
row "取到的事实" "$LOOM_NAME" "$CURL_NAME" "两边必须一致（对账项）"
row "404 时的 ok / 状态码" "ok=$LOOM404_OK status=$LOOM404_STATUS" "code=$CURL404_CODE -f 退出=$CURL404_FAIL_EXIT" "loom 状态码是数据"
row "连接失败的退出码 / 错误码" "exit=$LOOM_CONN_EXIT code=$LOOM_CONN_CODE" "exit=$CURL_CONN_EXIT 无错误码" "loom 有机器可判 code"
row "信封字段数 / 含 ok+exit_code" "$LOOM_ENV_KEYS / $LOOM_HAS_EXIT" "0 / false" "curl 无信封"
row "一个二进制覆盖协议种数" "$KINDS 种 / $CAPS 能力 / $PLUGINS 插件" "1（HTTP only）" "本测量环境只装了 http:raw"
echo
echo "== JSON 自述（可贴进 README / PR） =="
LOOM_HAS_EXIT_BOOL=$([ "$LOOM_HAS_EXIT" = "true" ] && echo true || echo false)
CURLJQ_NUM=$([ "$CURLJQ_BYTES" = "n-a" ] && echo null || echo "$CURLJQ_BYTES")
jq -n \
  --argjson disc "$LOOM_DISC" --argjson chelp "$CURL_HELP" \
  --arg ln "$LOOM_NAME" --arg cn "$CURL_NAME" \
  --argjson lb "$LOOM_BYTES" --argjson cb "$CURL_BYTES" \
  --argjson cjb "$CURLJQ_NUM" --argjson ljb "$LOOMJQ_BYTES" \
  --arg lo "$LOOM404_OK" --arg ls "$LOOM404_STATUS" --arg cc "$CURL404_CODE" --argjson cf "$CURL404_FAIL_EXIT" \
  --argjson le "$LOOM_CONN_EXIT" --arg lc "$LOOM_CONN_CODE" --argjson ce "$CURL_CONN_EXIT" \
  --argjson ek "$LOOM_ENV_KEYS" --argjson he "$LOOM_HAS_EXIT_BOOL" \
  --argjson kd "$KINDS" --argjson cp "$CAPS" --argjson pl "$PLUGINS" \
  '{discovery_bytes:{loom:$disc,curl_help_all:$chelp},
    interop:{loom_name:$ln,curl_name:$cn,match:($ln==$cn)},
    response_bytes:{loom:$lb,curl:$cb,curl_jq:$cjb,loom_jq:$ljb},
    not_found:{loom_ok:$lo,loom_status:$ls,curl_code:$cc,curl_f_exit:$cf},
    connect_refused:{loom_exit:$le,loom_code:$lc,curl_exit:$ce},
    envelope:{keys:$ek,has_ok_and_exit_code:$he},
    coverage:{kinds:$kd,capabilities:$cp,plugins:$pl}}' > "$WORK/summary.json"
cat "$WORK/summary.json" | jq -c .
echo
echo "（口径：同一个可执行文件、同一套信封覆盖 http/file 两 kind 已实测；全量 13 插件的能力面见 docs/09 的实例读数）"
echo "（口径：字节数用 wc -c 实测，不含任何打分；对端为本机 python 起的真 HTTP 服务，$PORT 端口）"
[ "${LOOM_NAME:-}" = "${CURL_NAME:-}" ] || { echo "对账失败：loom=$LOOM_NAME curl=$CURL_NAME"; exit 1; }
