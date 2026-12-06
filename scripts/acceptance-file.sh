#!/usr/bin/env bash
# loom file-sftp 真实服务端冒烟验收 —— CI 用（atmoz/sftp 容器），也可本机对任意 sshd 跑。
#
# 存在的理由：file 插件的 8 个能力里，stat/rename/mkdir/chmod 是 v0.1.2 新增的，
# 单元测试只能证明"参数校验对"，不能证明"服务端真的接受了这两个调用、边界真的挡住了越界"。
# 本脚本用一个真实 sshd 走一遍：写 → 读 → 元数据 → 结构变更 → 边界 → 错误原文 → 协议契约。
#
# 用法：
#   SFTP_PORT=2222 SFTP_USER=loom SFTP_PASS=loompass SFTP_ROOT=/upload \
#     bash scripts/acceptance-file.sh
# 默认值：host=127.0.0.1 port=2222 user=loom pass=loompass root=/upload
# root 是 ChrootDirectory 之内看到的路径：atmoz/sftp 把用户 jail 到 /home/loom，
# 所以会话里的 "/" 就是宿主机的 /home/loom，root 写作 /upload。
#
# 退出码：0 全通过；1 有失败。
set -uo pipefail

SFTP_HOST="${SFTP_HOST:-127.0.0.1}"
SFTP_PORT="${SFTP_PORT:-2222}"
SFTP_USER="${SFTP_USER:-loom}"
SFTP_PASS="${SFTP_PASS:-loompass}"
SFTP_ROOT="${SFTP_ROOT:-/upload}"
# 5.5 用的 stalling 端口：本机/CI 都可覆盖（默认 2222 + 1000）。
STALL_PORT="${STALL_PORT:-3222}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

WORK="$ROOT/dist/acceptance-file"
BIN="$WORK/loom"
PLUGDIR="$WORK/plugins"

# Windows 上 Go 产出的插件必须带 .exe：宿主的 registry.Find 按 <binary>.exe 找，
# 没有扩展名的文件会被当成非二进制跳过（症状是 `unknown command "mq"`）。CI 是 Linux，
# 本机跑要照顾这一条——脚本头部写着"也可本机跑"，那就得真能跑。
PLUG_EXT=""
[[ "${OS:-}" == "Windows_NT" ]] && PLUG_EXT=".exe"

pass=0; fail=0
ok()  { pass=$((pass+1)); printf '  \033[32mPASS\033[0m %-46s %s\n' "$1" "${2:-}"; }
# bad 同时在 Actions 上发 annotation：失败原因不必翻日志就能看见（job 日志需要登录）。
bad() {
  fail=$((fail+1)); printf '  \033[31mFAIL\033[0m %-46s %s\n' "$1" "$2"
  if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
    printf '::error title=%s::%s\n' "$1" "$(printf '%s' "${2:-}" | tr '\n' ' ' | head -c 1000)"
  fi
}
section() { printf '\n\033[1m%s\033[0m\n' "$1"; }
# skip：没有条件验的项，与 PASS/FAIL 分开计数——"没验"不许冒充"验过"。
skipped=0
skip() { skipped=$((skipped+1)); printf '  \033[33mSKIP\033[0m %-46s %s\n' "$1" "${2:-}"; }

# assert <desc> <want_exit> <want_substr> [<want_stderr_substr>] -- <cmd...>
# 失败时把 stderr 一起带进 annotation —— 真后端失败的原因几乎总是写在 stderr。
assert() {
  local desc="$1" want_exit="$2" want="$3"; shift 3
  local wantserr=""
  if [[ "${1:-}" != "--" ]]; then wantserr="$1"; shift; fi
  [[ "${1:-}" == "--" ]] && shift
  local out code lines err
  out="$("$@" 2>"$WORK/last.err")"; code=$?
  err="$(head -c 400 "$WORK/last.err" 2>/dev/null)"
  lines="$(printf '%s' "$out" | wc -l | tr -d ' ')"
  if [[ "$code" != "$want_exit" ]]; then
    bad "$desc" "exit=$code want=$want_exit | $(printf '%s' "$out" | head -c 600) | stderr: $err"; return
  fi
  if [[ -n "$want" && "$out" != *"$want"* ]]; then
    bad "$desc" "missing '$want' | $(printf '%s' "$out" | head -c 600)"; return
  fi
  if [[ -n "$wantserr" && "$err" != *"$wantserr"* ]]; then
    bad "$desc" "stderr 缺少 '$wantserr' | stderr: $err"; return
  fi
  if [[ "$lines" != "0" ]]; then
    bad "$desc" "stdout 非单行（$lines 行）"; return
  fi
  ok "$desc" "$(printf '%s' "$out" | head -c 70)"
}

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + file-sftp）"
rm -rf "$WORK"; mkdir -p "$PLUGDIR"
go build -ldflags="-s -w" -o "$BIN" ./cmd/loom || { echo "宿主构建失败"; exit 1; }
(cd plugins/file-sftp && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-file-sftp$PLUG_EXT" .) \
  || { echo "file-sftp 构建失败"; exit 1; }
ok "0.1 宿主与插件构建" "file-sftp"

# ---------- 1. 配置（三个实例：正常 / 连不上 / 密码错） ----------
cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  app:
    plugin: file-sftp
    config:
      host: "$SFTP_HOST"
      port: $SFTP_PORT
      user: "$SFTP_USER"
      password: "$SFTP_PASS"
      root: "$SFTP_ROOT"
  dead:
    plugin: file-sftp
    config:
      host: 127.0.0.1
      port: 1
      user: "$SFTP_USER"
      password: "$SFTP_PASS"
      root: "$SFTP_ROOT"
  authfail:
    plugin: file-sftp
    config:
      host: "$SFTP_HOST"
      port: $SFTP_PORT
      user: "$SFTP_USER"
      password: "definitely-not-the-password"
      root: "$SFTP_ROOT"
  stall:
    plugin: file-sftp
    config:
      host: 127.0.0.1
      port: ${STALL_PORT:-3222}
      user: "$SFTP_USER"
      password: "$SFTP_PASS"
      root: "$SFTP_ROOT"
EOF
L() { "$BIN" --home "$WORK" "$@"; }

# matrix-backends: sftp
BACKEND=sftp
ok "1.1 配置就绪" "app / dead / authfail"

# ---------- 2. 写 → 读 → 元数据 ----------
section "2. 写 / 读 / 元数据"
assert "[E0:$BACKEND] 2.1 file.write → affected=10" 0 '"affected":10' -- \
  L file write --instance app --path sub/hello.txt --data "hello-sftp"
assert "2.2 file.list 认出条目" 0 '"name":"hello.txt"' -- \
  L file list --instance app --path sub
assert "2.3 file.stat size=10 is_dir=false" 0 '"size":10' -- \
  L file stat --instance app --path sub/hello.txt
assert "2.4 file.open 读回 base64" 0 '"data":"aGVsbG8tc2Z0cA=="' -- \
  L file open --instance app --path sub/hello.txt
# 2.5/2.6 分块读：max-bytes=4 拿到 4 字节且 trunc=true；offset=4 续读剩余且 trunc=false。
# 这两条一起证明"大文件靠 offset 翻页读完"（ADR-033）在真服务端成立，而不是靠默认 1MB 一次读全。
assert "2.5 open max-bytes=4 → trunc=true" 0 '"trunc":true' -- \
  L file open --instance app --path sub/hello.txt --max-bytes 4
assert "2.6 open offset=4 续读尾巴 → trunc=false" 0 '"data":"by1zZnRw"' -- \
  L file open --instance app --path sub/hello.txt --offset 4 --max-bytes 100

# ---------- 3. 结构变更（mkdir / chmod / rename） ----------
section "3. 结构变更（v0.1.2 新增能力）"
assert "3.1 file.mkdir 建目录" 0 '' -- \
  L file mkdir --instance app --path box
assert "3.2 stat 该目录 is_dir=true" 0 '"is_dir":true' -- \
  L file stat --instance app --path box
assert "3.3 file.chmod 0644（十进制 420）" 0 '' -- \
  L file chmod --instance app --path sub/hello.txt --mode 420
assert "3.4 stat 权限位真的变了" 0 '"mode":420' -- \
  L file stat --instance app --path sub/hello.txt
assert "3.5 file.rename → 旧名换新名" 0 '' -- \
  L file rename --instance app --from sub/hello.txt --to sub/renamed.txt
assert "3.5b stat 新路径 name=renamed.txt" 0 '"name":"renamed.txt"' -- \
  L file stat --instance app --path sub/renamed.txt
out="$(L file list --instance app --path sub 2>/dev/null)"
if [[ "$out" == *"renamed.txt"* && "$out" != *'"name":"hello.txt"'* ]]; then
  ok "3.6 旧路径已不存在"
else
  bad "3.6 旧路径已不存在" "$(printf '%s' "$out" | head -c 600)"
fi

# ---------- 4. 声明式边界（root 之外一律 PATH_VIOLATION） ----------
section "4. root 边界（声明式，不是启发式）"
assert "4.1 读越界 ../ → exit 3" 3 'PATH_VIOLATION' -- \
  L file list --instance app --path ../
assert "4.2 写越界 → exit 3" 3 'PATH_VIOLATION' -- \
  L file write --instance app --path ../escaped.txt --data "nope"
assert "4.3 rename 目标越界（to 也受检）" 3 'PATH_VIOLATION' -- \
  L file rename --instance app --from sub/renamed.txt --to ../escaped.txt
assert "4.4 chmod mode 越界 → 参数错误" 2 'mode' -- \
  L file chmod --instance app --path sub/renamed.txt --mode 512
out="$(L file stat --instance app --path sub/renamed.txt 2>/dev/null)"
if [[ "$out" == *'"ok":true'* ]]; then
  ok "4.5 越界尝试没有真的动到文件"
else
  bad "4.5 越界尝试没有真的动到文件" "$(printf '%s' "$out" | head -c 600)"
fi

# ---------- 5. 连接失败：错误原文 + 分类 ----------
section "5. 连接失败（原文保真，不吞原因）"
out="$("$BIN" --home "$WORK" file list --instance dead --path . 2>"$WORK/last.err")"; code=$?
err="$(cat "$WORK/last.err")"
if [[ "$code" == "5" && "$out" == *'"ok":false'* && ( "$err" == *"refused"* || "$out" == *"refused"* ) ]]; then
  ok "[E5:$BACKEND] 5.1 端口不通 → exit 5 + 含 refused"
else
  bad "5.1 端口不通" "exit=$code | $(printf '%s' "$out" | head -c 400) | stderr: $(printf '%s' "$err" | head -c 400)"
fi
out="$("$BIN" --home "$WORK" file list --instance authfail --path . 2>"$WORK/last.err")"; code=$?
err="$(cat "$WORK/last.err")"
if [[ "$code" == "5" && ( "$err" == *"authenticate"* || "$out" == *"authenticate"* ) ]]; then
  ok "5.2 密码错 → exit 5 + 含 authenticate"
else
  bad "5.2 密码错" "exit=$code | $(printf '%s' "$out" | head -c 400) | stderr: $(printf '%s' "$err" | head -c 400)"
fi

# 5.3 权限拒绝 → 7：目录由**自己**建（不依赖外部 fixture），再用 chmod 000 让它读不了。
# 为什么不用"root 属主 700 的目录"：CI 里那等于在容器 entrypoint 之前 mkdir，
# 会把 /upload 一起建成 root 属主（首跑实测：drwxr-xr-x root root，后面全挂）。
if [[ -n "${SFTP_DENIED_DIR:-}" ]]; then
  L file mkdir --instance app --path "$SFTP_DENIED_DIR" >/dev/null 2>&1 || true
  L file chmod --instance app --path "$SFTP_DENIED_DIR" --mode 0 >/dev/null 2>&1 || true
  assert "[E7:$BACKEND] 5.3 目录 mode 000（STATUS permission denied）→ exit 7" 7 'AUTHORIZATION_FAILED' -- \
    L file list --instance app --path "$SFTP_DENIED_DIR"
  L file chmod --instance app --path "$SFTP_DENIED_DIR" --mode 448 >/dev/null 2>&1 || true   # 0700 收尾
else
  skip "5.3 目录无权 → exit 7" "未提供 SFTP_DENIED_DIR"
fi
if [[ "$out" != *"CONNECT_FAILED: "* ]]; then
  ok "5.3 message 不带错误码前缀"
else
  bad "5.3 message 不带错误码前缀" "$(printf '%s' "$out" | head -c 600)"
fi

# 5.4 目标系统的语义错 → 1：路径本身合法（过得了 root 边界检查），是服务端说
# "没有这个目录"。同一条通道上的两种答案：5.3 是"这个身份不许"，这里是"这件事
# 不成立"。断言时同时看原文，证明 message 没被换成我们的话（I4）。
assert "[E1:$BACKEND] 5.4 服务端报 no such file → exit 1 GENERIC" 1 '"code":"GENERIC"' -- \
  L file list --instance app --path no_such_dir_loom

# 5.5 命令超时 → 6：起一个"只 accept、一个字节都不发"的 TCP 端口，SSH banner 永远不到来。
#
# 这一格此前一直留着，理由是"pkg/sftp / x/crypto/ssh 的握手不吃 ctx，插件侧没有可断言的行为"。
# 那句话是对的，但它只说明**插件**没得可断言——`--timeout` 到点必须给 6 是**宿主契约**
# （03 §5），由 SDK 的 2s 宽限期兜底。所以这里断言的是宿主那条兜底路径，不是插件的取消语义：
# message 里的 "plugin did not return in grace window" 正好把这件事写在了信封上，读的人不会
# 误以为插件被打断了。
STALL_PORT="${STALL_PORT:-3222}"
PY="${PYTHON:-}"
if [[ -z "$PY" ]]; then
  for c in python3 python; do command -v "$c" >/dev/null 2>&1 && PY="$c" && break; done
fi
STALL_PID=""
if [[ -n "$PY" ]]; then
  cat > "$WORK/stall.py" <<'PYEOF'
import socket, sys, time
port = int(sys.argv[1])
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(('127.0.0.1', port))
s.listen(8)
print('ready', flush=True)
end = time.time() + 180
conns = []
while time.time() < end:
    s.settimeout(1)
    try:
        c, _ = s.accept()
        conns.append(c)   # 收下连接但什么都不发：永不送 SSH banner
    except socket.timeout:
        pass
PYEOF
  "$PY" "$WORK/stall.py" "$STALL_PORT" >/dev/null 2>&1 &
  STALL_PID=$!
  for _ in $(seq 1 50); do
    (exec 3<>"/dev/tcp/127.0.0.1/$STALL_PORT") 2>/dev/null && { exec 3>&-; break; }
    sleep 0.1
  done
fi
if [[ -n "$STALL_PID" ]]; then
  assert "[E6:$BACKEND] 5.5 握手不到点 + --timeout 2s → exit 6" 6 '"code":"TIMEOUT"' -- \
    L file list --instance stall --path . --timeout 2s
  out="$("$BIN" --home "$WORK" file list --instance stall --path . --timeout 2s 2>/dev/null)"
  if [[ "$out" == *"did not return in grace window"* ]]; then
    ok "5.5b 6 的出处写在信封上（宽限期兜底，不是插件被打断）"
  else
    bad "5.5b 6 的出处写在信封上" "$(printf '%s' "$out" | head -c 400)"
  fi
else
  skip "[E6:$BACKEND] 5.5 握手不到点 → exit 6" "没有 python3（需要起 stalling TCP 端口）"
fi

# ---------- 6. 协议契约 ----------
section "6. Agent 协议契约"
out="$(L file list --instance app --path sub 2>/dev/null)"; code=$?
env_exit="$(printf '%s' "$out" | grep -o '"exit_code":[0-9]*' | head -1 | cut -d: -f2)"
if [[ "$code" == "$env_exit" ]]; then ok "6.1 exit_code 恒等（进程 $code == 信封 $env_exit）"; else bad "6.1 exit_code 恒等" "进程=$code 信封=$env_exit"; fi
if [[ "$out" == '{"envelope_version":1,'* ]]; then ok "6.2 信封首键 envelope_version"; else bad "6.2 envelope_version" "$(printf '%s' "$out" | head -c 120)"; fi
if [[ "$out" == *'"instance":"app"'* && "$out" == *'"plugin":"file-sftp"'* ]]; then ok "6.3 instance/plugin 定位"; else bad "6.3 定位字段" "$(printf '%s' "$out" | head -c 600)"; fi
out="$(L file stat --instance app --path sub/nosuch.txt 2>/dev/null)"; code=$?
if [[ "$code" == "0" && "$out" == *'"ok":false'* ]]; then
  bad "6.4 目标系统错误应是非 0 退出码" "exit=$code"
elif [[ "$code" != "0" && "$out" == *'"exit_code":'"$code"* ]]; then
  ok "6.4 失败信封带同一 exit_code"
else
  bad "6.4 失败信封带同一 exit_code" "exit=$code | $(printf '%s' "$out" | head -c 600)"
fi

# ---------- 7. 清理 ----------
section "7. 清理"
[[ -n "$STALL_PID" ]] && kill "$STALL_PID" 2>/dev/null
assert "7.1 删文件" 0 '' -- L file delete --instance app --path sub/renamed.txt
out="$(L file list --instance app --path sub 2>/dev/null)"
if [[ "$out" == *'"entries":[]'* ]]; then ok "7.2 目录已空"; else bad "7.2 目录已空" "$(printf '%s' "$out" | head -c 400)"; fi

# ---------- 汇总 ----------
printf '\n\033[1m====== 结果（file-sftp）======\033[0m\n'
printf '  PASS: %d\n  FAIL: %d\n  SKIP: %d\n' "$pass" "$fail" "$skipped"
if [[ "$fail" -gt 0 ]]; then printf '\n\033[31m验收未通过\033[0m\n'; exit 1; fi
printf '\n\033[32m验收通过：file-sftp 与真实 sshd 闭环\033[0m\n'
