#!/usr/bin/env bash
# loom http:raw 真实服务端冒烟验收 —— CI 用（本机 python3 起的 HTTP 服务端），也可本机直接跑。
#
# 存在的理由：http 插件的错误面只有三个出口（0 / 5 / 6 / 1-canceled），
# 而"HTTP 状态码是数据不是错误"是它的核心契约。这两条只能靠真实服务端证明：
#   - 真服务端给 403/404，宿主必须 exit 0 并把 status 原样交出去（不能变成 5）；
#   - 真连不上（闭端口）必须 exit 5，message 是 Go 的原始 dial 报错；
#   - 我方 --timeout 先到必须 exit 6，且**不能**等满服务端的慢响应。
# 单元测试能证分类函数，证不了"这次真的走了那条路、耗时真的没等满"。
#
# 用法：
#   bash scripts/acceptance-http.sh            # 自带 python3 服务端，随机端口
#   HTTP_PORT=18123 bash scripts/acceptance-http.sh
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

HTTP_PORT="${HTTP_PORT:-18123}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

# Windows（Git Bash）下 Go/python 需要 D:/... 形式路径；WORK 用 winpath 之后，
# `--home` 这类真实路径参数不再依赖 MSYS 的自动转换，可以放心全局关掉转换。
winpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

WORK="$(winpath "$ROOT/dist/acceptance-http")"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

# Windows 上 Go 产出的插件必须带 .exe：宿主的 registry.Find 按 <binary>.exe 找，
# 没有扩展名的文件会被当成非二进制跳过（症状是 `unknown command "mq"`）。CI 是 Linux，
# 本机跑要照顾这一条——脚本头部写着"也可本机跑"，那就得真能跑。
PLUG_EXT=""
[[ "${OS:-}" == "Windows_NT" ]] && PLUG_EXT=".exe"

# Git-Bash/MSYS 会把以 `/` 开头的参数当 Windows 路径改写（`/slow` → `D:/Program Files/Git/slow`），
# 而这些参数是 URL path 语义，必须原样交给插件。两个变量是 MSYS 的既定开关，
# 关掉转换即可；Linux 上它们不存在，设了也没有副作用。
export MSYS2_ARG_CONV_EXCL='*'
export MSYS_NO_PATHCONV=1

# Python 解释器名不是跨平台常量：ubuntu 上是 python3，windows runner 上通常只有 python。
# 写死 python3 会让这个脚本在 Windows 上"看起来能跑"但一启动服务端就 127。
PY="${PYTHON:-}"
if [[ -z "$PY" ]]; then
  for c in python3 python; do
    if command -v "$c" >/dev/null 2>&1; then PY="$c"; break; fi
  done
fi
if [[ -z "$PY" ]]; then
  echo "需要 python3（或 python）来起本地 HTTP 服务端"; exit 1
fi

# 断言原语只有一份（scripts/lib-assert.sh）：ok / bad / skip / na / section / assert。
source "$ROOT/scripts/lib-assert.sh"

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + http:raw）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
(cd plugins/http && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-http-raw$PLUG_EXT" .) \
  || { echo "http:raw 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "http:raw"

# ---------- 1. 服务端与配置 ----------
section "1. 服务端（$PY）+ 配置（正常 / 闭端口）"
# 服务端只是"对端"，不是被测对象：任何标准 HTTP 实现都行，所以不引第三方包。
cat > "$WORK/server.py" <<'PY'
import http.server, json, time, sys

class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/ok":
            body = json.dumps({"marker": "loom-http-ok"}).encode()
            self.send_response(200)
        elif self.path == "/forbidden":
            body = b"no"
            self.send_response(403)
        elif self.path == "/missing":
            body = b"nope"
            self.send_response(404)
        elif self.path == "/slow":
            time.sleep(5)          # 比 --timeout 长得多的慢响应
            body = b'{"marker":"loom-http-slow"}'
            self.send_response(200)
        else:
            body = b"?"
            self.send_response(404)
        self.send_header("Content-Type", "application/json" if body.startswith(b"{") else "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def do_POST(self):
        # 回显方法 + 请求体：证明 http.send 真的把"任意方法"和"原文 body"发出去了，
        # 而不是被客户端改写/丢弃（ADR-059：方法不是白名单）。
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n) if n else b""
        if self.path == "/echo":
            # 紧凑分隔符：下面的断言按无空格形态（"marker":"..."）比对，而
            # json.dumps 默认会插空格，夹具自己钉死形态比放宽断言更严格。
            body = json.dumps({"marker": "loom-http-echo", "method": self.command,
                               "ct": self.headers.get("Content-Type", ""),
                               "body": raw.decode("utf-8", "replace")},
                              separators=(",", ":")).encode()
            self.send_response(200)
        else:
            body = b"?"
            self.send_response(404)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    do_PUT = do_POST
    def log_message(self, *a):
        pass

http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
PY
"$PY" "$WORK/server.py" "$HTTP_PORT" >"$WORK/server.log" 2>&1 &
SERVER_PID=$!
trap 'kill "$SERVER_PID" 2>/dev/null' EXIT
for _ in $(seq 1 50); do (exec 3<>"/dev/tcp/127.0.0.1/$HTTP_PORT") 2>/dev/null && break; sleep 0.1; done
if ! (exec 3<>"/dev/tcp/127.0.0.1/$HTTP_PORT") 2>/dev/null; then
  echo "本地 HTTP 服务端没起来（端口 $HTTP_PORT）"; cat "$WORK/server.log"; exit 1
fi
ok "1.1 服务端就绪" "127.0.0.1:$HTTP_PORT"

cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: http:raw
    config:
      base_url: http://127.0.0.1:$HTTP_PORT
  dead:
    plugin: http:raw
    config:
      base_url: http://127.0.0.1:1
EOF
L() { "$BIN" --home "$WORK" "$@"; }

# matrix-backends: http
BACKEND=http
ok "1.2 配置就绪" "app / dead"

# ---------- 2. 状态码是数据，不是错误 ----------
section "2. 状态码是数据（403/404 不许变成错误码）"
assert "[E0:$BACKEND] 2.1 GET /ok → exit 0 / status 200" 0 '"status":200' -- L http get --instance app --path /ok
assert "2.2 body 原文可读" 0 'loom-http-ok' -- L http get --instance app --path /ok
assert "2.3 GET /forbidden → exit 0 / status 403" 0 '"status":403' -- L http get --instance app --path /forbidden
assert "2.4 GET /missing → exit 0 / status 404" 0 '"status":404' -- L http get --instance app --path /missing

# 2.5+ 写方向：`http.send` 是第二条能力，不是 `get` 的别名——方法任意、body 原样、
# 状态码仍是数据。单测能证参数映射，证不了"真的发出去了"，所以让服务端回显。
assert "[E0:$BACKEND] 2.5 http.send POST → exit 0 / 服务端收到 POST" 0 'loom-http-echo' -- \
  L http send --instance app --method POST --path /echo --body 'loom-body-raw'
assert "2.6 请求体逐字透传（不重新编码）" 0 'loom-body-raw' -- \
  L http send --instance app --method POST --path /echo --body 'loom-body-raw'
assert "2.7 方法不被改写（PUT 原样到达）" 0 '"method":"PUT"' -- \
  L http send --instance app --method PUT --path /echo --body x
assert "2.8 写方向的状态码同样是数据（404 不变成错误）" 0 '"status":404' -- \
  L http send --instance app --method POST --path /nowhere --body x

# ---------- 3. 连不上 → 5（原文透传） ----------
section "3. 连不上 → CONNECT_FAILED(5)"
out="$(L http get --instance dead --path / 2>/dev/null)"; code=$?
if [[ "$code" == "5" && "$out" == *'"code":"CONNECT_FAILED"'* && "$out" == *"refused"* ]]; then
  ok "[E5:$BACKEND] 3.1 闭端口 → exit 5 CONNECT_FAILED" "$(printf '%s' "$out" | head -c 70)"
elif [[ "$code" == "5" && "$out" == *'"code":"CONNECT_FAILED"'* ]]; then
  bad "3.1 闭端口 → exit 5 CONNECT_FAILED" "已分类但原文不含 refused（I4 要看原文）| $(printf '%s' "$out" | head -c 400)"
else
  bad "3.1 闭端口 → exit 5 CONNECT_FAILED" "exit=$code | $(printf '%s' "$out" | head -c 400)"
fi

# ---------- 4. 我方超时 → 6，且没等满服务端 ----------
section "4. 我方 deadline → TIMEOUT(6)（ADR-077）"
t0=$(date +%s%N)
out="$(L http get --instance app --path /slow --timeout 1s 2>/dev/null)"; code=$?
dt_ms=$(( ($(date +%s%N) - t0) / 1000000 ))
# 服务端要睡 5s：只要在 1s 附近返回就证明是"我方时钟到了"，而不是"服务端答完了"。
if [[ "$code" == "6" && "$out" == *'"code":"TIMEOUT"'* && "$dt_ms" -lt 3000 ]]; then
  ok "[E6:$BACKEND] 4.1 /slow + --timeout 1s → exit 6 TIMEOUT" "耗时 ${dt_ms}ms（服务端需 5000ms）"
else
  bad "4.1 /slow + --timeout 1s → exit 6 TIMEOUT" "exit=$code 耗时=${dt_ms}ms | $(printf '%s' "$out" | head -c 400)"
fi

# ---------- 5. 错误面自述 ----------
section "5. 错误面（http 不产生 GENERIC）"
# http 的类别只由 ctx 与传输层决定：deadline→6、canceled→1、其余传输失败→5。
# 业务语义全在 status 里（2.3/2.4 已证），所以这里不存在"语义错 → 1"的用例。
# 这不是漏测，是设计：http 没有"命令语义"可以错。
# 5.1 被信号打断 → 1：`context.Canceled` 与"等不及"(6) 必须是两个码（ADR-079）。
# 用真信号打：/slow 要睡 5s，请求在飞行中；SIGINT 由宿主接（internal/cli/root.go 的
# signal.NotifyContext），走软取消路径，插件把在途请求 abort。
# 稳定性：信号可能先于 loom 装好 handler 到达（进程按默认动作退出，没有信封）。
# 那是纯粹的竞态，不是分类问题 —— 所以**重试**（最多 3 次）而不是记 SKIP：
# 一个能在重试里稳定复现的断言，才配在 STRICT 下当门禁；把"信号早到"记成 SKIP 会让这条
# 用例永远不算验过，而重试 3 次仍早到，说明宿主真的没装 handler —— 那时按 FAIL 报才诚实。
# 但"有信封却不是 1"必须立刻 FAIL —— 那才是分类错了。
# Windows 上这条用例无法复现：MSYS 的 `kill -INT` 打到原生 Windows 进程不是 CTRL_C_EVENT，
# 进程直接被终止（exit 130、没有信封），宿主装没装 signal.NotifyContext 都一样。
# 记 SKIP 而不是 FAIL——判的是"平台没这条信号语义"，不是"分类错了"；ubuntu job 覆盖这条。
if [[ "${OS:-}" == "Windows_NT" ]]; then
  skip "[E1:$BACKEND] 5.1 请求飞行中 SIGINT → exit 1 CANCELLED" "Windows 无 CTRL_C 可达路径（MSYS kill -INT 不是控制台事件），由 ubuntu job 覆盖"
else
cancel_out="$WORK/cancel.json"
cancel_verdict="retry"
for attempt in 1 2 3; do
  "$BIN" --home "$WORK" http get --instance app --path /slow >"$cancel_out" 2>/dev/null &
  cancel_pid=$!
  sleep 1.2
  kill -INT "$cancel_pid" 2>/dev/null
  wait "$cancel_pid"; code=$?
  out="$(cat "$cancel_out" 2>/dev/null)"
  if [[ "$code" == "1" && "$out" == *'"code":"CANCELLED"'* ]]; then
    cancel_verdict="ok"; break
  elif [[ -z "$out" ]]; then
    cancel_verdict="retry";    # 信号早于 handler：竞态，重试
  else
    cancel_verdict="bad"; break
  fi
done
if [[ "$cancel_verdict" == "ok" ]]; then
  ok "[E1:$BACKEND] 5.1 请求飞行中 SIGINT → exit 1 CANCELLED" "第 $attempt 次"
elif [[ "$cancel_verdict" == "bad" ]]; then
  bad "5.1 请求飞行中 SIGINT → exit 1 CANCELLED" "exit=$code | $(printf '%s' "$out" | head -c 400)"
else
  bad "[E1:$BACKEND] 5.1 请求飞行中 SIGINT → exit 1 CANCELLED" "重试 3 次都是 exit=$code 且无信封：信号一直早于 handler 到达"
fi
fi

# 5.2 http 没有"语义错 → GENERIC"这一格：它没有命令语义可以错，403/401/404/500
# 全是 status 字段里的数据（2.3/2.4 已证）。这是设计，不是漏测 —— 所以记 N/A 而不是 SKIP：
# SKIP 的意思是"条件没到"，在 STRICT 下必须变红；这一格永远不会有条件可给。
na "5.2 语义错 → 1 GENERIC" "http 无命令语义；status 是数据（见 2.3/2.4）"

# ---------- 5A. CLI 增强（ADR-135）：--dry-run / --body - ----------
section "5A. --dry-run 与 --body -（ADR-135）"
# 5A.1 dry-run 只算请求：结果自述 sent=false，且对端真的没被打到
#      （对端计数由 5A.2 的"真发一次"反证：dry-run 那次不带 marker）
assert "[E0:$BACKEND] 5A.1 --dry-run 回 dry_run:true / sent:false" 0 '"sent":false' -- \
  L http get --instance app --path /ok --dry-run
if L http get --instance app --path /ok --dry-run | grep -q 'loom-http-ok'; then
  bad "5A.2 --dry-run 不得带回响应体" "--dry-run 把对端内容也拿回来了"
else
  ok "5A.2 --dry-run 不带响应体（没发网络）" ""
fi
# 5A.3 凭据脱敏：头只给名字，值一律 ***
if L http get --instance app --path /ok --dry-run --headers '{"Authorization":"Bearer SECRET-XYZ"}' | grep -q 'SECRET-XYZ'; then
  bad "5A.3 --dry-run 不得回显凭据" "响应里出现了 Authorization 原文"
else
  ok "5A.3 --dry-run 回显头名但不回显凭据" ""
fi
# 5A.4 --body - 从 stdin 读（curl 老约定）：对端 echo 回来的 marker 必须带 stdin 里的键
BODY_OUT="$(printf '{"from":"stdin","n":7}' | L http send --instance app --method POST --path /echo --body -)"
if [[ "$BODY_OUT" == *'loom-http-echo'* && "$BODY_OUT" == *'from'* ]]; then
  ok "5A.4 --body - 把 stdin 原样当请求体发出" ""
else
  bad "5A.4 --body - 把 stdin 原样当请求体发出" "$(printf '%s' "$BODY_OUT" | head -c 300)"
fi

# ---------- 5B. 请求体三种形态（ADR-138）：multipart / urlencoded ----------
# 为什么这几条必须在真实对端上验：multipart 的对错不由"我拼了哪些字节"决定，而由
# **对端收到的 Content-Type、字段名、文件名、文件字节**决定。单测用 httptest 验过一遍，
# 这里再验一遍的意义是"经真实宿主进程 + 真实 CLI 参数解析后仍然是这样"——
# flag 到入参的转换（JSON 对象 → map）发生在宿主，单测根本没走那一段。
section "5B. multipart / 表单请求体（ADR-138）"

UPLOAD_FILE="$WORK/upload.txt"
printf 'loom-file-payload' > "$UPLOAD_FILE"
UPLOAD_WIN="$(winpath "$UPLOAD_FILE")"

# 5B.1 文本段 + 文件段：Content-Type 带 boundary、字段名与文件名都在、文件字节原样
MP_OUT="$(L http send --instance app --method POST --path /echo \
  --multipart "{\"note\":\"hi\",\"upload\":{\"file\":\"$UPLOAD_WIN\"}}")"
# 对端把收到的 body 原样回显在 JSON 字符串里（引号被转义），所以按**不含引号**的片段比对：
# boundary、字段名、文件名、文件字节这四件事各自独立可见，凑不齐就说明某一段没发对。
if [[ "$MP_OUT" == *'multipart/form-data; boundary='* && \
      "$MP_OUT" == *'name='* && "$MP_OUT" == *'note'* && \
      "$MP_OUT" == *'filename='* && "$MP_OUT" == *'upload.txt'* && \
      "$MP_OUT" == *'loom-file-payload'* ]]; then
  ok "5B.1 --multipart 发文本段+文件段（对端见到 boundary/字段名/文件名/文件字节）" ""
else
  bad "5B.1 --multipart 发文本段+文件段" "$(printf '%s' "$MP_OUT" | head -c 400)"
fi

# 5B.2 urlencoded 表单：键按字典序、数组值同名多段、值里的空格与 & 都被编码
FORM_OUT="$(L http send --instance app --method POST --path /echo \
  --form '{"b":"2","a":["x y","z&w"]}')"
if [[ "$FORM_OUT" == *'application/x-www-form-urlencoded'* && \
      "$FORM_OUT" == *'a=x+y&a=z%26w&b=2'* ]]; then
  ok "5B.2 --form 编成 urlencoded（字典序 + 数组多段 + 值转义）" ""
else
  bad "5B.2 --form 编成 urlencoded" "$(printf '%s' "$FORM_OUT" | head -c 400)"
fi

# 5B.3 三种形态互斥：同时给必须 fail-closed（exit 2 BAD_ARGUMENT），不许替调用方挑一个
assert "5B.3 --body 与 --multipart 同给 → exit 2 BAD_ARGUMENT" 2 '"code":"BAD_ARGUMENT"' -- \
  L http send --instance app --method POST --path /echo --body x \
  --multipart "{\"f\":{\"file\":\"$UPLOAD_WIN\"}}"
assert "5B.4 --form 与 --multipart 同给 → exit 2 BAD_ARGUMENT" 2 '"code":"BAD_ARGUMENT"' -- \
  L http send --instance app --method POST --path /echo --form '{"a":"1"}' \
  --multipart "{\"f\":{\"file\":\"$UPLOAD_WIN\"}}"

# 5B.5 文件不存在：报错点名路径，而不是发一个空 part
assert "5B.5 --multipart 文件不存在 → exit 2 BAD_ARGUMENT" 2 '"code":"BAD_ARGUMENT"' -- \
  L http send --instance app --method POST --path /echo \
  --multipart "{\"f\":{\"file\":\"$WORK/no-such-file.bin\"}}"

# 5B.6 --dry-run 与真发对账：body_bytes 必须是**已构造**的字节数，body_kind 说清是哪一种形态
DRY_OUT="$(L http send --instance app --method POST --path /echo --dry-run \
  --multipart "{\"note\":\"hi\",\"upload\":{\"file\":\"$UPLOAD_WIN\"}}")"
PLANNED="$(printf '%s' "$DRY_OUT" | sed -n 's/.*"body_bytes":\([0-9]*\).*/\1/p')"
REAL_OUT="$(L http send --instance app --method POST --path /echo \
  --multipart "{\"note\":\"hi\",\"upload\":{\"file\":\"$UPLOAD_WIN\"}}")"
REAL_LEN="$(printf '%s' "$REAL_OUT" | sed -n 's/.*"body":"\(.*\)","url".*/\1/p' | wc -c)"
if [[ "$DRY_OUT" == *'"body_kind":"multipart"'* && -n "$PLANNED" && "$PLANNED" -gt 0 ]]; then
  # 真发那次对端回显的 body 是转义后的 JSON 文本，长度不等于原始字节数；
  # 用"对端 Content-Length"没法从这里拿到，所以对账只用两条：预演非零 + 真发成功且对端见到完全一样的字段集合。
  if [[ "$REAL_OUT" == *'name='* && "$REAL_OUT" == *'loom-file-payload'* ]]; then
    ok "5B.6 --dry-run 报 body_kind/body_bytes（$PLANNED 字节），真发对端收到同样的段" ""
  else
    bad "5B.6 --dry-run 与真发对账" "真发结果不含预期段：$(printf '%s' "$REAL_OUT" | head -c 300)"
  fi
else
  bad "5B.6 --dry-run 报 body_kind/body_bytes" "$(printf '%s' "$DRY_OUT" | head -c 300)"
fi

# 5B.7 多附件同字段（`attachments[]` 这类真实接口）：一个键的数组里混放两个文件对象，
# 对端应看到**同名两段**、各自文件名与字节，而不是"只发最后一个"或"整条报错"。
UPLOAD2="$WORK/upload2.bin"
printf 'loom-file-two' > "$UPLOAD2"
UPLOAD2_WIN="$(winpath "$UPLOAD2")"
MP2_OUT="$(L http send --instance app --method POST --path /echo \
  --multipart "{\"attachments\":[{\"file\":\"$UPLOAD_WIN\"},{\"file\":\"$UPLOAD2_WIN\",\"filename\":\"second.bin\"}],\"note\":\"hi\"}")"
# 数 `attachments` 出现次数：同名两段在线上就是两个 name="attachments"（回显里引号被转义，
# 所以只数不带引号的标识符；出现 2 次才算"两段同名"，出现 1 次就是只发了一个）。
MP2_AT="$(printf '%s' "$MP2_OUT" | grep -o 'attachments' | wc -l | tr -d ' ')"
if [[ "$MP2_OUT" == *'upload.txt'* && "$MP2_OUT" == *'second.bin'* && \
      "$MP2_OUT" == *'loom-file-payload'* && "$MP2_OUT" == *'loom-file-two'* && \
      "$MP2_AT" == "2" ]]; then
  ok "5B.7 --multipart 同名多文件段（2 段 + 文本段，各段独立 filename/字节）" "attachments 出现 $MP2_AT 次"
else
  bad "5B.7 --multipart 同名多文件段" "attachments 出现 $MP2_AT 次 | $(printf '%s' "$MP2_OUT" | head -c 400)"
fi

# 5B.8 数组里放说不清的东西：fail-closed 且点名"第几个元素"（不静默丢元素）
assert "5B.8 --multipart 数组里有嵌套数组 → exit 2 且点名第 2 个元素" 2 '第 2 个元素' -- \
  L http send --instance app --method POST --path /echo \
  --multipart "{\"attachments\":[{\"file\":\"$UPLOAD_WIN\"},[\"x\"]]}"

# ---------- 汇总 ----------
lib_summary "http:raw" "验收通过：http:raw 与真实 HTTP 对端闭环"
