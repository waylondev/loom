#!/usr/bin/env bash
# ADR-141 的 CI 门禁：`loom login` —— 一次调用接进一个新系统。
#
# 单测（internal/cli/login_test.go、internal/config/write_test.go、internal/credentials/
# credentials_write_test.go）验的是各层语义；这里验的是**真宿主 + 真插件二进制**下的
# 端到端行为，尤其是三件单测覆盖不到的事：
#   1. 登录后**立刻能用**（同一个 home，下一条命令直接跑通，不再给任何参数）；
#   2. 用户手写 config 的注释/顺序不被工具重写（config 是用户的文件）；
#   3. 密钥只从 stdin 来、只落 0600 文件、信封里绝不出现明文。
#
# 驱动用 echo（零外部依赖、无 cgo），所以这条门禁在任何 runner 上都能跑。
# 断言原语只有一份（scripts/lib-assert.sh）。
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "$ROOT/scripts/lib-assert.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
PLUGDIR="$WORK/plugins"
mkdir -p "$PLUGDIR"
BIN="$WORK/loom"
EXT=""; [[ "$(go env GOOS)" == "windows" ]] && EXT=".exe"

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + echo）"
go build -ldflags="-s -w" -o "$BIN" "$ROOT/cmd/loom" || { bad "0.1 宿主构建" ""; lib_summary "login" "构建失败"; exit 1; }
(cd "$ROOT/plugins/echo" && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-echo-echo$EXT" .) \
  || { bad "0.1 echo 构建" ""; lib_summary "login" "构建失败"; exit 1; }
ok "0.1 宿主与 echo 构建" ""

H="$WORK/home1"; mkdir -p "$H"
cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H/" 2>/dev/null
mkdir -p "$H/plugins"; cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H/plugins/"

# ---------- 1. 首次登录：声明 + 自检 + 下一步 ----------
section "1. 首次登录（无密钥）"
assert "1.1 login 成功且 ok:true" 0 '"ok":true' -- "$BIN" --home "$H" login probe1 --plugin echo:echo
H1B="$WORK/home1b"; mkdir -p "$H1B/plugins"; cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H1B/plugins/"
assert "1.2 首次登录报 config_created=true" 0 '"config_created":true' -- "$BIN" --home "$H1B" login p2 --plugin echo:echo
assert "1.3 连接自检真的跑了（connect.ok）" 0 '"connect":{"ok":true' -- "$BIN" --home "$H" login p3 --plugin echo:echo
assert "1.4 next 给出一条能跑的命令" 0 '"next":"loom echo -i p4"' -- "$BIN" --home "$H" login p4 --plugin echo:echo
assert "1.5 登录后的实例立刻可用" 0 '"command":"echo.echo"' -- "$BIN" --home "$H" echo "hi" --instance probe1
assert "1.6 信封的 instance 字段留空（豁免命令）" 0 '"command":"login","instance":""' -- "$BIN" --home "$H" login p5 --plugin echo:echo

# ---------- 2. 密钥：只从 stdin、只落 0600、绝不回显 ----------
section "2. 密钥路径"
SECRET="pw-do-not-leak-$RANDOM"
OUT="$(printf '%s\n' "$SECRET" | "$BIN" --home "$H" login sec1 --plugin echo:echo --secret password --secret-store file)"
grep -q '"written":true' <<<"$OUT" && ok "2.1 密钥写入成功并自报" "" || bad "2.1 密钥写入成功并自报" "$OUT"
grep -q "$SECRET" <<<"$OUT" && bad "2.2 信封不含密钥明文" "leaked" || ok "2.2 信封不含密钥明文" ""
[[ "$(cat "$H/secrets/sec1-password" 2>/dev/null)" == "$SECRET" ]] && ok "2.3 密钥文件内容正确" "" || bad "2.3 密钥文件内容正确" ""
[[ "$(stat -c '%a' "$H/secrets/sec1-password" 2>/dev/null)" == "600" ]] && ok "2.4 密钥文件 0600" "" || bad "2.4 密钥文件 0600" "$(stat -c '%a' "$H/secrets/sec1-password" 2>/dev/null)"
grep -q 'password: file:' "$H/config.yaml" && ok "2.5 config 里只留 ref（不留明文）" "" || bad "2.5 config 里只留 ref（不留明文）" "$(grep -n password "$H/config.yaml")"
grep -q '"bytes":' <<<"$OUT" && ok "2.6 密钥长度自报（贴对了吗的唯一安全信号）" "" || bad "2.6 密钥长度自报" "$OUT"
assert "2.7 config show 里凭据仍是遮蔽的" 0 '"password":"***"' -- "$BIN" --home "$H" config show

# 第二个密钥：stdin 只有一个，从文件来（多密钥系统的真实形态）
printf 'file-secret\n' > "$WORK/pw.txt"
printf 'other-secret\n' > "$WORK/pw2.txt"
assert "2.8 --secret-file 可给多个密钥（stdin 之外的路）" 0 '"name":"passphrase"' -- \
  "$BIN" --home "$H" login sec2 --plugin echo:echo --secret-file password="$WORK/pw.txt" --secret-file passphrase="$WORK/pw2.txt" --secret-store file
[[ "$(cat "$H/secrets/sec2-password" 2>/dev/null)" == "file-secret" && \
   "$(cat "$H/secrets/sec2-passphrase" 2>/dev/null)" == "other-secret" ]] && \
  ok "2.9 两个 secret-file 的值各自到位（没串）" "" || bad "2.9 两个 secret-file 的值各自到位（没串）" ""
assert "2.10 同一个凭据名给两次 → exit 2（写盘前）" 2 '"code":"BAD_ARGUMENT"' -- \
  "$BIN" --home "$H" login sec3 --plugin echo:echo --secret password --secret-file password="$WORK/pw.txt"

# ---------- 3. 幂等与覆盖 ----------
section "3. 已存在实例：默认不动，--force 才覆盖"
assert "3.1 重复登录 exit 2" 2 '"code":"BAD_ARGUMENT"' -- "$BIN" --home "$H" login probe1 --plugin echo:echo --no-probe
assert "3.2 --force 覆盖并报 replaced" 0 '"config_replaced":true' -- "$BIN" --home "$H" login probe1 --plugin echo:echo --no-probe --force
[[ "$(grep -c 'probe1:' "$H/config.yaml")" == "1" ]] && ok "3.3 --force 不产生第二条实例" "" || bad "3.3 --force 不产生第二条实例" "$(grep -c 'probe1:' "$H/config.yaml")"

# ---------- 4. 用户手写的 config 不被重写 ----------
section "4. config 是用户的文件（注释/顺序保留）"
H2="$WORK/home2"; mkdir -p "$H2/plugins"
cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H2/plugins/"
cat > "$H2/config.yaml" <<'EOF'
# 我自己写的配置，注释不许丢
version: 1
instances:
  mine:
    plugin: 'echo:echo'   # 行内注释也要在
EOF
PERM_BEFORE="$(stat -c '%a' "$H2/config.yaml")"
"$BIN" --home "$H2" login added --plugin echo:echo --no-probe >/dev/null
grep -q '# 我自己写的配置，注释不许丢' "$H2/config.yaml" && ok "4.1 头注释保留" "" || bad "4.1 头注释保留" ""
grep -q '# 行内注释也要在' "$H2/config.yaml" && ok "4.2 行内注释保留" "" || bad "4.2 行内注释保留" ""
grep -q 'mine:' "$H2/config.yaml" && grep -q 'added:' "$H2/config.yaml" && ok "4.3 新旧实例都在" "" || bad "4.3 新旧实例都在" "$(cat "$H2/config.yaml")"
[[ "$(stat -c '%a' "$H2/config.yaml")" == "$PERM_BEFORE" ]] && ok "4.4 原文件权限不变（$PERM_BEFORE）" "" || bad "4.4 原文件权限不变" "$PERM_BEFORE → $(stat -c '%a' "$H2/config.yaml")"

# ---------- 5. 数组形态归一 ----------
section "5. 早期数组形态就地归一为映射"
H3="$WORK/home3"; mkdir -p "$H3/plugins"
cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H3/plugins/"
cat > "$H3/config.yaml" <<'EOF'
version: 1
instances:
  - id: old
    plugin: "echo:echo"
EOF
"$BIN" --home "$H3" login newone --plugin echo:echo --no-probe >/dev/null
grep -q -- '- id: old' "$H3/config.yaml" && bad "5.1 数组形态已转映射" "仍是数组" || ok "5.1 数组形态已转映射" ""
assert "5.2 归一后旧实例仍可用" 0 '"instance":"old"' -- "$BIN" --home "$H3" echo "hi" --instance old
assert "5.3 新实例也立即可用" 0 '"instance":"newone"' -- "$BIN" --home "$H3" echo "hi" --instance newone

# ---------- 6. 参数面 fail-closed ----------
section "6. 参数面（都在写盘之前 exit 2）"
assert "6.1 缺实例名" 2 '"code":"BAD_ARGUMENT"' -- "$BIN" --home "$H" login
assert "6.2 缺 --plugin" 2 '"code":"BAD_ARGUMENT"' -- "$BIN" --home "$H" login x1
assert "6.3 plugin 引用坏" 2 '"code":"BAD_ARGUMENT"' -- "$BIN" --home "$H" login x2 --plugin nonsense
assert "6.4 重复 --set 键" 2 '"code":"BAD_ARGUMENT"' -- "$BIN" --home "$H" login x3 --plugin echo:echo --set a=1 --set a=2
assert "6.5 --cred 的 ref 不成源" 2 '"code":"BAD_ARGUMENT"' -- "$BIN" --home "$H" login x4 --plugin echo:echo --cred k=plain
assert "6.6 两次 --secret" 2 '"code":"BAD_ARGUMENT"' -- "$BIN" --home "$H" login x5 --plugin echo:echo --secret a --secret b
[[ -f "$H/config.yaml" ]] && ! grep -q 'x[1-6]:' "$H/config.yaml" && ok "6.7 参数错误没写出半条实例" "" || bad "6.7 参数错误没写出半条实例" ""

# ---------- 7. 自检失败：说清"配置已写" ----------
section "7. 自检失败仍交代落地事实"
H4="$WORK/home4"; mkdir -p "$H4/plugins"
cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H4/plugins/"
assert "7.1 不存在的自检能力 → 失败信封带 written:true" 4 '"written":true' -- \
  "$BIN" --home "$H4" login pf --plugin echo:echo --probe echo.nope
[[ -f "$H4/config.yaml" ]] && ok "7.2 实例确实写进了 config" "" || bad "7.2 实例确实写进了 config" ""
mkdir -p "$WORK/home5/plugins"
assert "7.3 缺插件时 --no-probe 仍写声明并给 warning" 0 '"warnings":["' -- \
  "$BIN" --home "$WORK/home5" login nopl --plugin db:file --set dsn=/tmp/x.db --no-probe

# ---------- 8. spec 派生实例：声明文件 + spec 文件一起接上 ----------
section "8. 一份 spec 接入（--capabilities / --attach）"
H6="$WORK/home6"; mkdir -p "$H6/plugins"
cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H6/plugins/"
cat > "$WORK/caps.yaml" <<'EOF2'
capabilities:
  echo.hi:
    description: 打个招呼
    input:
      properties:
        name: {type: string}
      required: [name]
      type: object
  echo.drop:
    write: true
    input: {properties: {}, type: object}
EOF2
printf 'openapi: 3.0.0\n' > "$WORK/api.yaml"
assert "8.1 声明文件与 spec 一起接上" 0 '"capabilities_file":"caps/spec1.yaml"' -- \
  "$BIN" --home "$H6" login spec1 --plugin echo:echo --set base_url=http://127.0.0.1:1 \
  --attach spec="$WORK/api.yaml" --capabilities "$WORK/caps.yaml" --no-probe
[[ -f "$H6/caps/spec1.yaml" ]] && ok "8.2 声明已拷进 loom 主目录" "" || bad "8.2 声明已拷进 loom 主目录" ""
[[ -f "$H6/files/spec1-spec.yaml" ]] && ok "8.3 attach 文件已拷进 loom 主目录" "" || bad "8.3 attach 文件已拷进 loom 主目录" ""
grep -q 'capabilities_file: caps/spec1.yaml' "$H6/config.yaml" && ok "8.4 capabilities_file 是实例同级键（不是 config 里的键）" "" || bad "8.4 capabilities_file 位置" "$(cat "$H6/config.yaml")"
assert "8.5 next 指向第一条读业务命令（不是兜底命令）" 0 '"next":"loom echo hi -i spec2 --name <name>"' -- \
  "$BIN" --home "$H6" login spec2 --plugin echo:echo --set base_url=http://127.0.0.1:1 \
  --attach spec="$WORK/api.yaml" --capabilities "$WORK/caps.yaml" --no-probe
assert "8.6 派生能力进了命令树" 0 'echo.hi' -- "$BIN" --home "$H6" schema --filter echo.hi
assert "8.7 --set 与 --attach 争同一个键 → exit 2" 2 '"code":"BAD_ARGUMENT"' -- \
  "$BIN" --home "$H6" login bad1 --plugin echo:echo --set spec=/tmp/a --attach spec="$WORK/api.yaml" --no-probe
assert "8.8 不存在的 attach 文件 → exit 2" 2 '"code":"BAD_ARGUMENT"' -- \
  "$BIN" --home "$H6" login bad2 --plugin echo:echo --attach spec=/nope.yaml --no-probe

# ---------- 9. status --check：通不通是数据，不是命令失败（ADR-142） ----------
section "9. status --check（真的连一次）"
H9="$WORK/home9"; mkdir -p "$H9/plugins"; cp "$PLUGDIR/loom-plugin-echo-echo$EXT" "$H9/plugins/"
"$BIN" --home "$H9" login c1 --plugin echo:echo >/dev/null 2>&1
"$BIN" --home "$H9" login c2 --plugin echo:echo >/dev/null 2>&1
# 静态 status 不该拉起任何进程（没有 check/check_summary）
if "$BIN" --home "$H9" status | grep -q '"check_summary"'; then
  bad "9.1 裸 status 不该有 check_summary" ""
else
  ok "9.1 裸 status 无 check_summary（纯静态自省）" ""
fi
assert "9.2 status --check 全部连通" 0 '"check_summary":{"checked":2,"unhealthy":0}' -- "$BIN" --home "$H9" status --check
assert "9.3 条目上带 check.ok 与 ms" 0 '"check":{"ms":' -- "$BIN" --home "$H9" status --check
assert "9.4 --instance 只查一个" 0 '"checked":1' -- "$BIN" --home "$H9" status --check --instance c2
# 拿掉插件二进制 → 连不上：status 仍 ok:true（连不上是数据），但 unhealthy 计数与 warning 点名
rm -f "$H9/plugins/loom-plugin-echo-echo$EXT"
assert "9.5 连不上不让 status 失败（ok:true）" 0 '"ok":true' -- "$BIN" --home "$H9" status --check
assert "9.6 unhealthy 计数与非零" 0 '"unhealthy":2' -- "$BIN" --home "$H9" status --check
assert "9.5b 拼错 --instance → UNKNOWN_INSTANCE/2" 2 '"code":"UNKNOWN_INSTANCE"' -- "$BIN" --home "$H9" status --check --instance nosuch
if "$BIN" --home "$H9" status --check | grep -q '个实例连不上'; then
  ok "9.7 warning 点名连不上的实例" ""
else
  bad "9.7 warning 点名连不上的实例" ""
fi

lib_summary "login（ADR-141）" ""
[[ $fail -eq 0 ]] || exit 1
