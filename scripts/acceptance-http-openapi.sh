#!/usr/bin/env bash
# loom http:raw 的 **OpenAPI/Swagger 派生能力** 验收（ADR-125）—— CI 用，也可本机直接跑。
#
# 存在的理由：这条链路跨了三个层（spec 文本 → 插件产出的能力声明 → 宿主命令树 → 真实请求），
# 单测各自只能证一段：
#   - 插件单测证"spec 能读成索引、声明形状对不对"，证不了"宿主真的照着这份声明长出了
#     --limit / --pet-id 这些 flag"；
#   - 宿主单测证"声明会进命令树"，证不了"点下去真的发出 /pets/7 而不是 /pets/{petId}"。
# 所以这里用一份 spec + 一个只回显请求的服务端，把"声明 → 命令 → 线上字节"钉成一条断言链。
#
# 覆盖：
#   1. spec 子命令是幂等的（同一份 spec 两次生成的声明逐字相同）
#   2. 声明进命令树（--help 里能看到 spec 派生的 flag）
#   3. schema 自省把实例列出来（自省视图与命令面同源）
#   4. 四个 operation 各打一次真请求，服务端回显 method/path/headers/body 逐项对账
#   5. 参数冲突 / 缺必填 / 未声明的能力 —— 都必须是**立刻**的参数错，不是静默放过
#   6. spec 改了但声明没重生成 → 连接期 fail-closed，且 message 给出照做的修法
#
# 用法：
#   bash scripts/acceptance-http-openapi.sh          # 随机固定端口 18231
#   OPENAPI_PORT=18239 bash scripts/acceptance-http-openapi.sh
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

OPENAPI_PORT="${OPENAPI_PORT:-18231}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

winpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

WORK="$(winpath "$ROOT/dist/acceptance-http-openapi")"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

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
  skip "0 前置条件" "缺 python3/python（起本地 HTTP 对端）"
  lib_summary "http:raw/openapi" "跳过：无 python"
  exit 1
fi

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + http:raw）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
(cd plugins/http && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" .) \
  || { echo "http:raw 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "http:raw"

# ---------- 1. 对端：只回显收到的请求 ----------
section "1. 回显式服务端（$PY :$OPENAPI_PORT）"
cat > "$WORK/server.py" <<'PY'
import http.server, json, sys

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, *a):
        pass
    def _reply(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n) if n else b""
        body = json.dumps({
            "method": self.command,
            "path": self.path,
            "trace": self.headers.get("X-Trace", ""),
            "cookie": self.headers.get("Cookie", ""),
            "ctype": self.headers.get("Content-Type", ""),
            "payload": raw.decode("utf-8", "replace"),
        }, separators=(",", ":")).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    do_GET = do_POST = do_DELETE = do_PUT = _reply

http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
PY
"$PY" "$WORK/server.py" "$OPENAPI_PORT" >"$WORK/server.log" 2>&1 &
SERVER_PID=$!
trap 'kill "$SERVER_PID" 2>/dev/null' EXIT
for _ in $(seq 1 50); do (exec 3<>"/dev/tcp/127.0.0.1/$OPENAPI_PORT") 2>/dev/null && break; sleep 0.1; done
if ! (exec 3<>"/dev/tcp/127.0.0.1/$OPENAPI_PORT") 2>/dev/null; then
  echo "本地服务端没起来（端口 $OPENAPI_PORT）"; cat "$WORK/server.log"; exit 1
fi
ok "1.1 服务端就绪" "127.0.0.1:$OPENAPI_PORT"

cp plugins/http/testdata/petstore.yaml "$WORK/petstore.yaml"
SPEC="$WORK/petstore.yaml"

# ---------- 2. spec 子命令：幂等、可机读 ----------
section "2. spec → 能力声明（插件侧生成物）"
"$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" spec --file "$SPEC" > "$WORK/decl1.json" 2>"$WORK/decl.err"
d1=$?
"$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" spec --file "$SPEC" > "$WORK/decl2.json" 2>/dev/null
if [[ "$d1" == "0" ]] && cmp -s "$WORK/decl1.json" "$WORK/decl2.json"; then
  ok "2.1 spec 子命令幂等" "两次输出逐字节相同"
else
  bad "2.1 spec 子命令幂等" "exit=$d1 | $(head -c 200 "$WORK/decl.err")"
fi

for cap in http.list_pets http.create_pet http.get_pets_by_pet_id http.delete_pet http.get_label; do
  if grep -q "\"$cap\"" "$WORK/decl1.json"; then
    ok "2.2 声明含 $cap" ""
  else
    bad "2.2 声明含 $cap" "生成物里没有：$(head -c 200 "$WORK/decl1.json")"
  fi
done
if "$PY" - "$WORK/decl1.json" <<'PY'
import json, sys
caps = json.load(open(sys.argv[1]))["capabilities"]
writes = sorted(k for k, v in caps.items() if v.get("write"))
sys.exit(0 if writes == ["http.create_pet", "http.delete_pet"] else 1)
PY
then
  ok "2.3 写分类按 method（只有 POST/DELETE 是写）" ""
else
  bad "2.3 写分类按 method（只有 POST/DELETE 是写）" "write 标记不对"
fi

# ---------- 3. 配置：capabilities_file（生成物不重写用户 config） ----------
section "3. 配置（capabilities_file + spec 摘要）"
"$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" spec --file "$SPEC" --yaml > "$WORK/caps.yaml" 2>/dev/null
SHA="$("$PY" -c 'import json,sys;print(json.load(open(sys.argv[1]))["spec_sha256"])' "$WORK/decl1.json")"
cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  pets:
    plugin: http:raw
    config:
      base_url: http://127.0.0.1:$OPENAPI_PORT
      spec: "$SPEC"
      spec_sha256: "$SHA"
    capabilities_file: caps.yaml
EOF
L() { "$BIN" --home "$WORK" "$@"; }
# 每次调用都显式带实例：loom 从不猜实例（哪怕本 kind 只有一个），所以脚本也不许省。
LP() { "$BIN" --home "$WORK" "$@" --instance pets; }

# 3.0a 展示元数据（ADR-136）：help 的一列说明来自 spec 的 summary，而不是能力名复读
if L http --help 2>&1 | grep -q '列出宠物'; then
  ok "3.0a 命令 Short 带 spec 的 summary（ADR-136）" "列出宠物"
else
  bad "3.0a 命令 Short 带 spec 的 summary（ADR-136）" "help 里没有 summary"
fi
if L schema http.list_pets 2>&1 | grep -q '"description":"列出宠物"'; then
  ok "3.0b loom schema 也带 description" ""
else
  bad "3.0b loom schema 也带 description" "schema 里没有 description"
fi

if L http list-pets --help 2>&1 | grep -q -- '--limit'; then
  ok "3.1 命令树含 spec 派生的 flag" "--limit"
else
  bad "3.1 命令树含 spec 派生的 flag" "help 里没有 --limit"
fi
assert "3.2 schema 自省列出实例" 0 '"id":"pets"' -- L schema http.list_pets

# assert_body <desc> <py-expr> -- <cmd...>
#   响应体是**原文数据**（信封里它是一段被 JSON 转义的字符串）。断言跑在"解析后的
#   服务端回显"上，表达式里 `b` 就是那份 dict——这样 false 只有一种含义：请求真的不对，
#   而不是转义层数没数对。
assert_body() {
  local desc="$1" expr="$2"; shift 2; [[ "${1:-}" == "--" ]] && shift
  local out code
  out="$("$@" 2>"$LIB_ERR")"; code=$?
  if [[ "$code" != "0" ]]; then
    bad "$desc" "exit=$code | $(printf '%s' "$out" | head -c 400)"; return
  fi
  if printf '%s' "$out" | "$PY" -c 'import json,sys
b = json.loads(json.load(sys.stdin)["result"]["body"])
sys.exit(0 if eval(sys.argv[1]) else 1)' "$expr" 2>"$LIB_ERR"; then
    ok "$desc" "$expr"
  else
    bad "$desc" "$expr 不成立 | $(head -c 200 "$LIB_ERR")"
  fi
}

# ---------- 4. 四个 operation 各打一次真请求 ----------
section "4. 真请求（服务端回显对账）"
assert_body "4.1 list-pets：query 具名参数上线" 'b["path"] == "/pets?limit=3"' -- \
  LP http list-pets --limit 3
assert_body "4.2 list-pets：header 具名参数上线" 'b["trace"] == "T1"' -- \
  LP http list-pets --limit 1 --x-trace T1
assert_body "4.3 get-pets-by-pet-id：路径占位符被替换" 'b["path"] == "/pets/7"' -- \
  LP http get-pets-by-pet-id --pet-id 7
assert_body "4.4 delete-pet：方法原样（DELETE 没被改成 POST/GET）" 'b["method"] == "DELETE"' -- \
  LP http delete-pet --pet-id 7 --session S1
assert_body "4.5 delete-pet：cookie 参数变成 Cookie 头" 'b["cookie"] == "session=S1"' -- \
  LP http delete-pet --pet-id 7 --session S1
assert_body "4.6 create-pet：body 原文透传（未被重新编码）" 'b["payload"] == "{\"name\":\"milo\"}"' -- \
  LP http create-pet --body '{"name":"milo"}'
assert_body "4.7 create-pet：content-type 缺省按 spec" 'b["ctype"] == "application/json"' -- \
  LP http create-pet --body '{"name":"milo"}'
# ADR-126 回归：路径参数曾被插件先转义一次、传输层再编码一次（双重编码）。
# 对端回显的是**原始 request-target**（`self.path` 不解码），所以这里断的是线上形态：
# 空格只能是 %20（双重编码会是 %2520）、% 只能是 %25（双重编码会是 %2525）。
assert_body "4.8 路径参数带空格只编码一次（%20 而非 %2520）" 'b["path"] == "/labels/a%20b"' -- \
  LP http get-label --label-id "a b"
assert_body "4.9 路径参数带 % 只编码一次（%25 而非 %2525）" 'b["path"] == "/labels/100%25"' -- \
  LP http get-label --label-id "100%"

# ---------- 5. 参数错：立刻、可分类、不静默 ----------
section "5. 参数面（全部 BAD_ARGUMENT/2，且不碰网络）"
assert "5.1 缺 spec 必填的路径参数" 2 '--pet-id 必须提供' -- LP http get-pets-by-pet-id
assert "5.2 具名 query 与 --query 冲突" 2 '只写一处' -- \
  LP http list-pets --limit 1 --query '{"limit":2}'
# 读 operation 的入参声明里没有 body，宿主连 flag 都不生成 —— 比"运行时再拒"更早。
assert "5.3 读 operation 没有 --body 这个 flag" 2 'unknown flag: --body' -- \
  LP http list-pets --body x
assert "5.4 未声明的能力不虚增命令" 2 'unknown command' -- LP http nope
# 会改变 URL 结构的字符必须拒绝，而不是"猜一个编码"（ADR-126）：转义等于让调用方
# 以为发出去的是 A、实际落到 B。
assert "5.5 路径参数含 / 被拒（会多切一段）" 2 '不能包含' -- \
  LP http get-label --label-id "a/b"
assert "5.6 路径参数含 ? 被拒（会被当成查询串）" 2 '不能包含' -- \
  LP http get-label --label-id "x?y=1"
assert "5.7 cookie 参数含 ; 被拒（会切开另一条 cookie）" 2 '不能包含' -- \
  LP http delete-pet --pet-id 7 --session "a;b=c"

# ---------- 5b. 声明生成期的硬边界（不许静默） ----------
section "5b. 声明生成期（顶替内建 / 丢参 / basePath）"
# operationId 顶替内建能力：实测会让 `loom http get --path` 失效（--path 被划给"兄弟插件"）。
cat > "$WORK/shadow.yaml" <<'SHADOW'
openapi: 3.0.3
info: {title: shadow, version: "1"}
paths:
  /a:
    get:
      operationId: get
SHADOW
out=$("$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" spec --file "$WORK/shadow.yaml" 2>&1); code=$?
if [[ "$code" == "2" ]] && printf '%s' "$out" | grep -q '内建能力同名'; then
  ok "5b.1 operationId 顶替内建能力被拒" "exit=2"
else
  bad "5b.1 operationId 顶替内建能力被拒" "exit=$code | $(printf '%s' "$out" | head -c 200)"
fi

# 两个参数归一后同名：此前后者静默覆盖前者，命令面上少一个 flag。
cat > "$WORK/dup.yaml" <<'DUP'
openapi: 3.0.3
info: {title: dup, version: "1"}
paths:
  /d/{id}:
    get:
      operationId: dualId
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
        - {name: id, in: query, schema: {type: string}}
DUP
out=$("$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" spec --file "$WORK/dup.yaml" 2>&1); code=$?
# ADR-134 后：path 的 id 与 query 的 id 是**不同位置**的同名 → 消歧（id + query_id），不再报错；
# 报错只留给"同一位置内的真歧义"。
if [[ "$code" == "0" ]] && printf '%s' "$out" | grep -q '"query_id"'; then
  ok "5b.2 同名不同位置 → 消歧不报错" "exit=0, id/query_id"
else
  bad "5b.2 同名不同位置应消歧" "exit=$code | $(printf '%s' "$out" | head -c 200)"
fi

# Swagger 2.0 的 basePath 是路径的一部分：不拼上去，整份 spec 少一层前缀，
# 请求打到 404 上还以为是权限问题。这里用同一份回显对端断"服务端收到的路径"。
cat > "$WORK/sw2.json" <<'SW2'
{"swagger":"2.0","info":{"title":"sw2","version":"1"},"basePath":"/api/v1",
 "paths":{"/things/{id}":{"get":{"operationId":"getThing",
   "parameters":[{"name":"id","in":"path","required":true,"type":"string"}]}}}}
SW2
SW2SHA="$("$PY" -c 'import hashlib,sys;print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$WORK/sw2.json")"
"$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" spec --file "$WORK/sw2.json" > "$WORK/sw2.decl.json" 2>/dev/null
# capabilities 文件只认 `capabilities:` 段：由生成物转写一份，保证两条事实同源。
"$PY" - "$WORK/sw2.decl.json" "$WORK/sw2.caps.yaml" <<'TOYAML'
import json, sys, yaml
d = json.load(open(sys.argv[1]))["capabilities"]
out = {}
for name, cap in d.items():
    item = {"input": cap["input"]}
    if cap.get("write"):
        item["write"] = True
    out[name] = item
open(sys.argv[2], "w").write(yaml.safe_dump({"capabilities": out}, sort_keys=True, allow_unicode=True))
TOYAML
cat > "$WORK/config-sw2.yaml" <<EOF
version: 1
instances:
  sw:
    plugin: http:raw
    config:
      base_url: http://127.0.0.1:$OPENAPI_PORT
      spec: "$WORK/sw2.json"
      spec_sha256: "$SW2SHA"
    capabilities_file: "$WORK/sw2.caps.yaml"
EOF
assert_body "5b.3 Swagger2 basePath 拼进真实请求" 'b["path"] == "/api/v1/things/7"' -- \
  "$BIN" --home "$WORK" --config "$WORK/config-sw2.yaml" http get-thing --id 7 --instance sw

# ---------- 6. 声明与 spec 漂移 → 连接期 fail-closed ----------
section "6. 漂移检测（spec 换了、声明没换）"
printf '\n# touched\n' >> "$SPEC"
assert "6.1 摘要不符 → CONNECT_FAILED(5)" 5 'spec 与能力声明不是同一份' -- LP http list-pets --limit 1
assert "6.2 message 给出重新生成的命令" 5 'spec --file' -- LP http list-pets --limit 1

# ---------- 汇总 ----------
lib_summary "http:raw/openapi" "验收通过：一份 spec → 命令树 → 真实请求闭环"
