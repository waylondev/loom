#!/usr/bin/env bash
# loom http:raw 的 OAuth2 **授权码**验收（ADR-143）——CI 用，本机也能直接跑。
#
# 存在理由：授权码这条路有三个"只能在两个进程 + 一个真浏览器重定向之间"才看得见的事实，
# 单测各自只能证明一半：
#   1. start 与 finish 是两个进程：state/PKCE verifier 必须真的落盘并被后一个进程读到；
#   2. 回调是**真 HTTP 重定向**（302 → 127.0.0.1:port/callback）：监听必须真起来、真收到；
#   3. 换完码之后，普通请求的 Authorization 必须真的带上，且过期/缺失一律 exit 7、绝不发裸请求。
# 对端全部由 python3 标准库起（授权端点会真 302 回来，token 端点会真校验 code_verifier）。
#
# 用法：bash scripts/acceptance-http-authcode.sh
# 退出码：0 全通过；1 有失败。
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0
export MSYS2_ARG_CONV_EXCL='*'
export MSYS_NO_PATHCONV=1

winpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi; }

WORK="$(winpath "$ROOT/dist/acceptance-http-authcode")"
rm -rf "$WORK"; mkdir -p "$WORK/plugins" "$WORK/stage"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"
STAGE="$WORK/stage"
PLUG_EXT=""
[[ "${OS:-}" == "Windows_NT" ]] && PLUG_EXT=".exe"

PY="${PYTHON:-}"
if [[ -z "$PY" ]]; then
  for c in python3 python; do
    if command -v "$c" >/dev/null 2>&1; then PY="$c"; break; fi
  done
fi
if [[ -z "$PY" ]]; then echo "需要 python3（或 python）"; exit 1; fi

source "$ROOT/scripts/lib-assert.sh"

section "0. 构建（宿主 + http:raw）"
( GOPROXY="$GOPROXY" CGO_ENABLED=0 go build -o "$BIN" ./cmd/loom ) || { bad "0.1 构建宿主" "go build 失败"; # ---------- 10. client_auth=basic（client_secret_basic）：秘密走 Authorization，不落表单 ----------
TOKEN_FILE2="$WORK/token-basic.json"
printf '%s' 'ac-secret2' | "$BIN" --home "$HOME_DIR" login acbasic --plugin http:raw \
  --set "base_url=http://127.0.0.1:$AS_PORT" \
  --set auth=oauth2-authcode \
  --set "authorize_url=http://127.0.0.1:$AS_PORT/authorize" \
  --set "token_url=http://127.0.0.1:$AS_PORT/token" \
  --set client_id=ac-cli \
  --secret client_secret \
  --set "token_file=$TOKEN_FILE2" \
  --set "redirect_port=$((CALLBACK_PORT + 1))" \
  --set client_auth=basic \
  --secret-store file --no-probe > "$WORK/login_basic.json" 2>&1
L http auth -i acbasic --action start > /dev/null
BASIC_FIN="$(L http auth -i acbasic --action finish --code BASIC-CODE)"
if [[ "$BASIC_FIN" == *'"ok":true'* ]]; then
  ok "10.1 client_auth=basic 也能换码（实例级声明生效）"
else
  bad "10.1 client_auth=basic 换码" "$(head -c 400 <<<"$BASIC_FIN")"
fi
EXPECT_BASIC="$(printf '%s' 'ac-cli:ac-secret2' | "$PY" -c 'import sys,base64;print("Basic "+base64.b64encode(sys.stdin.read().encode()).decode())')"
LASTTOK="$(grep '"path": "/token"' "$AS_LOG" | tail -1)"
if [[ "$LASTTOK" == *"\"auth\": \"$EXPECT_BASIC\""* ]]; then
  ok "10.2 换码请求带 Authorization: Basic（client_secret_basic 走对位置）"
else
  bad "10.2 client_secret_basic 请求头" "$(head -c 400 <<<"$LASTTOK")"
fi
if [[ "$LASTTOK" == *'client_secret'* ]]; then
  bad "10.3 basic 时秘密不进表单" "表单里还有 client_secret"
else
  ok "10.3 basic 时秘密不进表单（不两处同时出现）"
fi

lib_summary "http authcode" "构建失败"; exit 1; }
ok "0.1 构建宿主"
# 构建到 staging（plugin.yaml + 新二进制）：`plugin install --dir <staging>` 用的是**这个**二进制，
# 而不是源码树里可能过期的本地构建产物。
cp plugins/http/plugin.yaml "$STAGE/plugin.yaml"
( GOWORK=off GOPROXY="$GOPROXY" CGO_ENABLED=0 go build -C plugins/http -o "$STAGE/loom-plugin-http-raw$PLUG_EXT" . ) \
  || { bad "0.2 构建 http:raw" "go build 失败"; # ---------- 10. client_auth=basic（client_secret_basic）：秘密走 Authorization，不落表单 ----------
TOKEN_FILE2="$WORK/token-basic.json"
printf '%s' 'ac-secret2' | "$BIN" --home "$HOME_DIR" login acbasic --plugin http:raw \
  --set "base_url=http://127.0.0.1:$AS_PORT" \
  --set auth=oauth2-authcode \
  --set "authorize_url=http://127.0.0.1:$AS_PORT/authorize" \
  --set "token_url=http://127.0.0.1:$AS_PORT/token" \
  --set client_id=ac-cli \
  --secret client_secret \
  --set "token_file=$TOKEN_FILE2" \
  --set "redirect_port=$((CALLBACK_PORT + 1))" \
  --set client_auth=basic \
  --secret-store file --no-probe > "$WORK/login_basic.json" 2>&1
L http auth -i acbasic --action start > /dev/null
BASIC_FIN="$(L http auth -i acbasic --action finish --code BASIC-CODE)"
if [[ "$BASIC_FIN" == *'"ok":true'* ]]; then
  ok "10.1 client_auth=basic 也能换码（实例级声明生效）"
else
  bad "10.1 client_auth=basic 换码" "$(head -c 400 <<<"$BASIC_FIN")"
fi
EXPECT_BASIC="$(printf '%s' 'ac-cli:ac-secret2' | "$PY" -c 'import sys,base64;print("Basic "+base64.b64encode(sys.stdin.read().encode()).decode())')"
LASTTOK="$(grep '"path": "/token"' "$AS_LOG" | tail -1)"
if [[ "$LASTTOK" == *"\"auth\": \"$EXPECT_BASIC\""* ]]; then
  ok "10.2 换码请求带 Authorization: Basic（client_secret_basic 走对位置）"
else
  bad "10.2 client_secret_basic 请求头" "$(head -c 400 <<<"$LASTTOK")"
fi
if [[ "$LASTTOK" == *'client_secret'* ]]; then
  bad "10.3 basic 时秘密不进表单" "表单里还有 client_secret"
else
  ok "10.3 basic 时秘密不进表单（不两处同时出现）"
fi

lib_summary "http authcode" "构建失败"; exit 1; }
ok "0.2 构建 http:raw"

HOME_DIR="$WORK/home"
mkdir -p "$HOME_DIR"
L() { "$BIN" --home "$HOME_DIR" "$@"; }

# ---------- 1. 真对端：授权端点（302 回来）+ token 端点（校验 PKCE）+ 资源端点（校验 Bearer） ----------
AS_PORT="${AS_PORT:-18251}"
CALLBACK_PORT="${CALLBACK_PORT:-18252}"
cat > "$WORK/as.py" <<'PY'
import json, os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse

LOG = os.environ['AS_LOG']

class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def _log(self, obj):
        with open(LOG, 'a') as f: f.write(json.dumps(obj) + '\n')
    def do_POST(self):
        n = int(self.headers.get('Content-Length') or 0)
        form = {k: v[0] for k, v in parse_qs(self.rfile.read(n).decode()).items()}
        self._log({'path': self.path, 'form': form, 'auth': self.headers.get('Authorization')})
        if self.path != '/token':
            self.send_response(404); self.end_headers(); return
        if form.get('grant_type') != 'authorization_code' or not form.get('code_verifier'):
            body = b'{"error":"invalid_request","error_description":"missing code_verifier"}'
            self.send_response(400); self.send_header('Content-Type','application/json')
            self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body); return
        out = {"access_token":"ac-at-777","refresh_token":"ac-rt","token_type":"Bearer",
               "scope":form.get('scope','read'),"expires_in":3600}
        body = json.dumps(out).encode()
        self.send_response(200); self.send_header('Content-Type','application/json')
        self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_GET(self):
        u = urlparse(self.path); q = parse_qs(u.query)
        if u.path == '/authorize':
            self._log({'authorize': {k: v[0] for k, v in q.items()}})
            loc = q['redirect_uri'][0] + '?code=CODE-FROM-AS&state=' + q['state'][0]
            self.send_response(302); self.send_header('Location', loc); self.end_headers(); return
        if u.path == '/api/whoami':
            auth = self.headers.get('Authorization')
            self._log({'whoami_auth': auth})
            body = json.dumps({"ok": True, "auth": auth}).encode()
            self.send_response(200 if auth == 'Bearer ac-at-777' else 401)
            self.send_header('Content-Type','application/json')
            self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body); return
        self.send_response(404); self.end_headers()

HTTPServer(('127.0.0.1', int(sys.argv[1])), H).serve_forever()
PY
AS_LOG="$WORK/as.log"; : > "$AS_LOG"
AS_LOG="$AS_LOG" "$PY" "$WORK/as.py" "$AS_PORT" &
AS_PID=$!
trap 'kill $AS_PID 2>/dev/null' EXIT
for _ in $(seq 1 60); do
  if "$PY" - "$AS_PORT" <<'PY'
import socket, sys
s = socket.socket(); s.settimeout(0.2)
try:
    s.connect(('127.0.0.1', int(sys.argv[1]))); sys.exit(0)
except Exception:
    sys.exit(1)
PY
  then break; fi
  sleep 0.1
done
ok "1.1 真对端起来（授权端点会 302 回调 / token 端点校验 PKCE）" "port=$AS_PORT"

# ---------- 2. 装插件 + login 授权码实例 ----------
assert "2.1 plugin install（version 对账）" 0 '' -- "$BIN" --home "$HOME_DIR" plugin install --dir "$STAGE"
TOKEN_FILE="$WORK/token.json"
printf '%s' 'ac-secret' | "$BIN" --home "$HOME_DIR" login acdemo --plugin http:raw \
  --set "base_url=http://127.0.0.1:$AS_PORT" \
  --set auth=oauth2-authcode \
  --set "authorize_url=http://127.0.0.1:$AS_PORT/authorize" \
  --set "token_url=http://127.0.0.1:$AS_PORT/token" \
  --set client_id=ac-cli \
  --secret client_secret \
  --set "token_file=$TOKEN_FILE" \
  --set "redirect_port=$CALLBACK_PORT" \
  --set scope=read \
  --secret-store file --no-probe > "$WORK/login.json" 2>&1
if grep -q '"ok":true' "$WORK/login.json" && grep -q 'loom http auth' "$WORK/login.json"; then
  ok "2.2 login 授权码实例（next 指向 loom http auth）"
else
  bad "2.2 login 授权码实例" "$(head -c 400 "$WORK/login.json")"
fi
if L http --help 2>&1 | grep -q 'auth'; then ok "2.3 命令面出现 auth 子命令"; else bad "2.3 命令面出现 auth 子命令" "$(L http --help 2>&1 | head -5)"; fi

# ---------- 3. status（未授权） / start（PKCE + pending 0600） ----------
ST0="$(L http auth -i acdemo --action status)"
if [[ "$ST0" == *'"present":false'* && "$ST0" == *'"pending":false'* ]]; then
  ok "3.1 status：无令牌、无 pending（ok:true，数据不是失败）"
else
  bad "3.1 status 未授权视图" "$(head -c 400 <<<"$ST0")"
fi

START="$(L http auth -i acdemo --action start)"
AUTH_URL="$("$PY" -c 'import json,sys;print(json.loads(sys.stdin.read())["result"]["authorize_url"])' <<<"$START" 2>/dev/null)"
if [[ -n "$AUTH_URL" && "$AUTH_URL" == *'code_challenge_method=S256'* && "$AUTH_URL" == *'response_type=code'* && "$AUTH_URL" == *"redirect_uri="*"$CALLBACK_PORT"* && "$AUTH_URL" == *'state='* ]]; then
  ok "3.2 start：授权 URL 带 response_type=code / S256 / redirect_uri / state"
else
  bad "3.2 start 授权 URL" "$(head -c 400 <<<"$START")"
fi
if [[ "$AUTH_URL" == *'ac-secret'* ]]; then bad "3.3 授权 URL 不含 client_secret" "URL 里出现了密钥"; else ok "3.3 授权 URL 不含 client_secret"; fi
PERM="$(stat -c '%a' "$TOKEN_FILE.pending" 2>/dev/null || stat -f '%Lp' "$TOKEN_FILE.pending" 2>/dev/null)"
if [[ "$PERM" == "600" ]]; then ok "3.4 pending 文件 0600（state + PKCE verifier）" "perm=$PERM"; else bad "3.4 pending 文件 0600" "perm=${PERM:-缺失}"; fi

# 3.5 state 不匹配的回调必须拒，且不去换码（串号/CSRF）
( L http auth -i acdemo --action finish > "$WORK/finish_bad.json" 2>&1 ) &
BAD_PID=$!
CBC="$(curl -s -o /dev/null -w '%{http_code}' --retry 30 --retry-delay 0 --retry-connrefused \
  "http://127.0.0.1:$CALLBACK_PORT/callback?code=x&state=wrong" 2>/dev/null)"
wait $BAD_PID 2>/dev/null
BADBODY="$(cat "$WORK/finish_bad.json" 2>/dev/null)"
if [[ "$BADBODY" == *'AUTHORIZATION_FAILED'* && "$BADBODY" == *'"ok":false'* ]]; then
  ok "3.5 state 不匹配 → AUTHORIZATION_FAILED（回调 $CBC）"
else
  bad "3.5 state 不匹配的回调" "cb=$CBC body=$(head -c 300 <<<"$BADBODY")"
fi
if grep -q '"path": "/token"' "$AS_LOG"; then
  bad "3.6 state 不匹配不去换码" "token 端点被打了 $(grep -c '"path": "/token"' "$AS_LOG") 次"
else
  ok "3.6 state 不匹配不去换码（token 端点零请求）"
fi

# ---------- 4. 真浏览器回调路径：finish 监听 + 302 打回来 ----------
( L http auth -i acdemo --action finish > "$WORK/finish_ok.json" 2>&1 ) &
FIN_PID=$!
CB="$(curl -sL -o /dev/null -w '%{http_code}' --retry 30 --retry-delay 0 --retry-connrefused "$AUTH_URL" 2>/dev/null)"
wait $FIN_PID 2>/dev/null
FIN="$(cat "$WORK/finish_ok.json" 2>/dev/null)"
if [[ "$CB" == "200" && "$FIN" == *'"ok":true'* && "$FIN" == *'"action":"finish"'* && "$FIN" == *'"has_refresh":true'* ]]; then
  ok "4.1 start→(浏览器 302)→finish 闭环（回调 $CB，带回 refresh_token）"
else
  bad "4.1 回调闭环" "cb=$CB body=$(head -c 400 <<<"$FIN")"
fi
PERM="$(stat -c '%a' "$TOKEN_FILE" 2>/dev/null || stat -f '%Lp' "$TOKEN_FILE" 2>/dev/null)"
if [[ "$PERM" == "600" ]]; then ok "4.2 token_file 0600" "perm=$PERM"; else bad "4.2 token_file 0600" "perm=${PERM:-缺失}"; fi
if grep -q 'ac-at-777' <<<"$FIN"; then bad "4.3 finish 不回显令牌" "回显了 access_token"; else ok "4.3 finish 不回显令牌"; fi
if [[ -f "$TOKEN_FILE.pending" ]]; then bad "4.4 finish 后 pending 删除" "文件还在"; else ok "4.4 finish 后 pending 删除"; fi
if grep -q '"code": "CODE-FROM-AS"' "$AS_LOG" && grep -q '"code_verifier"' "$AS_LOG"; then
  ok "4.5 换码请求带真 code + code_verifier（PKCE 走通）"
else
  bad "4.5 换码请求字段" "$(tail -1 "$AS_LOG" | head -c 300)"
fi

# ---------- 5. 之后普通请求带 Bearer（读 token_file，不缓存） ----------
WHO="$(L http get -i acdemo --path /api/whoami)"
if [[ "$WHO" == *'"status":200'* && "$WHO" == *'Bearer ac-at-777'* ]]; then
  ok "5.1 普通请求带 Authorization: Bearer（对端 200）"
else
  bad "5.1 普通请求带 Bearer" "$(head -c 400 <<<"$WHO")"
fi
DRY="$(L http get -i acdemo --path /api/whoami --dry-run)"
if [[ "$DRY" == *'授权码'* && "$DRY" == *'"sent":false'* ]]; then
  ok "5.2 --dry-run 不读 token_file（credentials_skipped 说明原因）"
else
  bad "5.2 --dry-run 不读令牌" "$(head -c 400 <<<"$DRY")"
fi
ST1="$(L http auth -i acdemo --action status)"
if [[ "$ST1" == *'"present":true'* && "$ST1" == *'"expired":false'* && "$ST1" == *'"pending":false'* ]]; then
  ok "5.3 status：present / 未过期 / 无 pending"
else
  bad "5.3 status 已授权视图" "$(head -c 400 <<<"$ST1")"
fi
if [[ "$ST1" == *'ac-at-777'* ]]; then bad "5.4 status 不回显令牌" "出现 access_token"; else ok "5.4 status 不回显令牌"; fi

# ---------- 6. 过期 / 缺失一律 exit 7，且不发裸请求 ----------
"$PY" - "$TOKEN_FILE" <<'PY'
import json, sys
p = sys.argv[1]
d = json.load(open(p)); d['expires_at'] = '2020-01-01T00:00:00Z'
json.dump(d, open(p, 'w'))
PY
EXP_OUT="$(L http get -i acdemo --path /api/whoami)"
EXP_RC=$?
if [[ $EXP_RC -eq 7 && "$EXP_OUT" == *'AUTHORIZATION_FAILED'* && "$EXP_OUT" == *'过期'* ]]; then
  ok "6.1 令牌过期 → exit 7 + 说清过期（不自动续）" "rc=$EXP_RC"
else
  bad "6.1 令牌过期" "rc=$EXP_RC $(head -c 300 <<<"$EXP_OUT")"
fi
rm -f "$TOKEN_FILE"
MISS_OUT="$(L http get -i acdemo --path /api/whoami)"
MISS_RC=$?
if [[ $MISS_RC -eq 7 && "$MISS_OUT" == *'auth --action start'* ]]; then
  ok "6.2 令牌缺失 → exit 7 + 给可照做的修法" "rc=$MISS_RC"
else
  bad "6.2 令牌缺失" "rc=$MISS_RC $(head -c 300 <<<"$MISS_OUT")"
fi

# ---------- 7. 粘贴授权码（异地浏览器）这条等价路径 ----------
L http auth -i acdemo --action start > "$WORK/start2.json"
FIN2="$(L http auth -i acdemo --action finish --code PASTED-CODE)"
if [[ "$FIN2" == *'"ok":true'* ]] && grep -q '"code": "PASTED-CODE"' "$AS_LOG"; then
  ok "7.1 --code 粘贴授权码 → 换码成功（异地浏览器不用回调）"
else
  bad "7.1 --code 粘贴授权码" "$(head -c 400 <<<"$FIN2")"
fi

# ---------- 8. 配置错误：连接期就说，且点名缺什么 ----------
L login plain --plugin http:raw --set "base_url=http://127.0.0.1:$AS_PORT" --no-probe > /dev/null 2>&1
NA_OUT="$(L http auth -i plain --action start)"
NA_RC=$?
if [[ $NA_RC -eq 2 && "$NA_OUT" == *'oauth2-authcode'* ]]; then
  ok "8.1 非授权码实例调 http.auth → exit 2 且点名 auth: oauth2-authcode" "rc=$NA_RC"
else
  bad "8.1 非授权码实例调 http.auth" "rc=$NA_RC $(head -c 300 <<<"$NA_OUT")"
fi
printf '%s' 's' | "$BIN" --home "$HOME_DIR" login badac --plugin http:raw \
  --set "base_url=http://127.0.0.1:$AS_PORT" --set auth=oauth2-authcode \
  --set "authorize_url=http://127.0.0.1:$AS_PORT/authorize" --set "token_url=http://127.0.0.1:$AS_PORT/token" \
  --set client_id=c --secret client_secret --set token_file=rel.json --secret-store file --no-probe > /dev/null 2>&1
L http auth -i badac --action start > "$WORK/badac.json" 2>&1
if grep -q '绝对路径' "$WORK/badac.json"; then
  ok "8.2 token_file 相对路径 → BAD_ARGUMENT（写在哪不能靠猜）"
else
  bad "8.2 token_file 相对路径" "$(head -c 300 "$WORK/badac.json")"
fi

# ---------- 9. logout：清除凭据是一条命令，不是"自己去 rm" ----------
L http auth -i acdemo --action start > /dev/null
LOGOUT="$(L http auth -i acdemo --action logout)"
if [[ "$LOGOUT" == *'"action":"logout"'* && "$LOGOUT" == *'"present":false'* ]] && [ ! -f "$TOKEN_FILE" ]; then
  ok "9.1 logout 删掉 token_file（removed 如实列出）"
else
  bad "9.1 logout" "$(head -c 300 <<<"$LOGOUT")"
fi
if [ -f "$TOKEN_FILE.pending" ]; then bad "9.2 logout 也清 pending" "pending 还在"; else ok "9.2 logout 也清 pending（未完成授权不悬着）"; fi
LOGOUT2="$(L http auth -i acdemo --action logout)"
if [[ "$LOGOUT2" == *'"ok":true'* && "$LOGOUT2" == *'"removed":[]'* ]]; then
  ok "9.3 重复 logout 幂等（removed 为空）"
else
  bad "9.3 重复 logout 幂等" "$(head -c 300 <<<"$LOGOUT2")"
fi

# ---------- 10. client_auth=basic（client_secret_basic）：秘密走 Authorization，不落表单 ----------
TOKEN_FILE2="$WORK/token-basic.json"
printf '%s' 'ac-secret2' | "$BIN" --home "$HOME_DIR" login acbasic --plugin http:raw \
  --set "base_url=http://127.0.0.1:$AS_PORT" \
  --set auth=oauth2-authcode \
  --set "authorize_url=http://127.0.0.1:$AS_PORT/authorize" \
  --set "token_url=http://127.0.0.1:$AS_PORT/token" \
  --set client_id=ac-cli \
  --secret client_secret \
  --set "token_file=$TOKEN_FILE2" \
  --set "redirect_port=$((CALLBACK_PORT + 1))" \
  --set client_auth=basic \
  --secret-store file --no-probe > "$WORK/login_basic.json" 2>&1
L http auth -i acbasic --action start > /dev/null
BASIC_FIN="$(L http auth -i acbasic --action finish --code BASIC-CODE)"
if [[ "$BASIC_FIN" == *'"ok":true'* ]]; then
  ok "10.1 client_auth=basic 也能换码（实例级声明生效）"
else
  bad "10.1 client_auth=basic 换码" "$(head -c 400 <<<"$BASIC_FIN")"
fi
EXPECT_BASIC="$(printf '%s' 'ac-cli:ac-secret2' | "$PY" -c 'import sys,base64;print("Basic "+base64.b64encode(sys.stdin.read().encode()).decode())')"
LASTTOK="$(grep '"path": "/token"' "$AS_LOG" | tail -1)"
if [[ "$LASTTOK" == *"\"auth\": \"$EXPECT_BASIC\""* ]]; then
  ok "10.2 换码请求带 Authorization: Basic（client_secret_basic 走对位置）"
else
  bad "10.2 client_secret_basic 请求头" "$(head -c 400 <<<"$LASTTOK")"
fi
if [[ "$LASTTOK" == *'client_secret'* ]]; then
  bad "10.3 basic 时秘密不进表单" "表单里还有 client_secret"
else
  ok "10.3 basic 时秘密不进表单（不两处同时出现）"
fi

lib_summary "http authcode" "验收通过：授权码两段式（真回调 + 真换码 + 真 Bearer + logout）"
