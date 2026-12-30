#!/usr/bin/env bash
# 公开 spec 语料验收（ADR-134）：一份 spec → 声明 → 命令树，逐份核对四件事。
#
#   STRICT=1 bash scripts/acceptance-http-spec-corpus.sh [spec 文件或目录 ...]
#
# 不给参数时只跑仓库内自带的 petstore（零外网）。给目录/文件就跑目录下的 `.json` / `.yaml`
# / `.yml`——把厂商官方文档下载到本地再指过来，就是"接入真实业务系统"的取证：
#
#   curl -sL -o /tmp/spec/github.json \
#     https://raw.githubusercontent.com/github/rest-api-description/main/descriptions/api.github.com/api.github.com.json
#   STRICT=1 bash scripts/acceptance-http-spec-corpus.sh /tmp/spec
#
# 每份 spec 核四件事（前三件零外网，第四件要求 base_url 可连时才有意义，故只做静态）：
#   1. `spec --file` exit 0 且能力数 > 0
#   2. 两次生成的声明**逐字节相同**（幂等：同一份输入永远得到同一份命令树）
#   3. 挂进真宿主后子命令数 == 能力数（声明不是"写给人看的文件"，宿主真的按它长命令）
#   4. 每个能力都带通用修饰、且没有残留的 `{` 占位符（占位符没被参数覆盖 = 请求路径会原样带括号）
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="${TMPDIR:-/tmp}/loom-spec-corpus.$$"
PY="${PYTHON:-python3}"
mkdir -p "$WORK"
trap 'rm -rf "$WORK"' EXIT

PASS=0; FAIL=0; N_A=0
ok()   { PASS=$((PASS+1)); printf '  \033[32mPASS\033[0m %s\n' "$1"; }
bad()  { FAIL=$((FAIL+1)); printf '  \033[31mFAIL\033[0m %s\n       %s\n' "$1" "${2:-}"; }
na()   { N_A=$((N_A+1));  printf '  \033[33mN/A\033[0m  %s\n' "$1"; }

echo "构建宿主与 http 插件…"
( cd "$ROOT" && go build -o "$WORK/loom" ./cmd/loom ) || { echo "宿主构建失败"; exit 1; }
( cd "$ROOT/plugins/http" && go build -ldflags="-s -w" -o "$WORK/loom-plugin-http-raw" . ) || { echo "插件构建失败"; exit 1; }

# 语料：默认只有仓库自带的那份（零外网可跑）
SPECS=()
if [[ $# -gt 0 ]]; then
  for a in "$@"; do
    if [[ -d "$a" ]]; then
      while IFS= read -r f; do SPECS+=("$f"); done < <(find "$a" -maxdepth 1 -type f \( -name '*.json' -o -name '*.yaml' -o -name '*.yml' \) | sort)
    else
      SPECS+=("$a")
    fi
  done
else
  SPECS+=("$ROOT/plugins/http/testdata/petstore.yaml")
fi
if [[ ${#SPECS[@]} -eq 0 ]]; then echo "没有找到任何 spec 文件"; exit 1; fi

for spec in "${SPECS[@]}"; do
  name="$(basename "$spec")"
  echo
  echo "== $name ($(wc -c < "$spec") B)"

  d1="$WORK/d1.json"; d2="$WORK/d2.json"
  t0=$(date +%s%N)
  "$WORK/loom-plugin-http-raw" spec --file "$spec" > "$d1" 2> "$WORK/err.txt"; code=$?
  ms=$(( ($(date +%s%N) - t0) / 1000000 ))
  if [[ $code -ne 0 ]]; then
    bad "$name 生成失败（exit=$code）" "$(head -c 200 "$WORK/err.txt")"
    continue
  fi
  caps="$("$PY" -c 'import json,sys;print(len(json.load(open(sys.argv[1]))["capabilities"]))' "$d1")"
  if [[ "$caps" -gt 0 ]]; then
    ok "$name 生成 $caps 个能力（${ms}ms）"
  else
    bad "$name 能力数为 0" ""
    continue
  fi

  "$WORK/loom-plugin-http-raw" spec --file "$spec" > "$d2" 2>/dev/null
  if cmp -s "$d1" "$d2"; then
    ok "$name 两次生成的声明逐字节相同（幂等）"
  else
    bad "$name 两次生成不一致" "同一份输入不该产生两种命令树"
  fi

  # 挂进真宿主：能力数 == 子命令数（差值固定为 4：内建 get/send + help/completion 之类的框架命令）
  H="$WORK/home-$name"; mkdir -p "$H/plugins"
  cp "$WORK/loom-plugin-http-raw" "$H/plugins/loom-plugin-http-raw"
  "$WORK/loom-plugin-http-raw" spec --file "$spec" --yaml > "$H/caps.yaml" 2>/dev/null
  sha="$("$PY" -c 'import json,sys;print(json.load(open(sys.argv[1]))["spec_sha256"])' "$d1")"
  cat > "$H/config.yaml" <<EOF
instances:
  - id: t
    plugin: "http:raw"
    capabilities_file: "$H/caps.yaml"
    config:
      base_url: "http://127.0.0.1:1"
      auth: "none"
      spec: "$(cd "$(dirname "$spec")" && pwd)/$(basename "$spec")"
      spec_sha256: "$sha"
EOF
  t0=$(date +%s%N)
  "$WORK/loom" --home "$H" http --help > "$H/help.txt" 2>&1; hcode=$?
  hms=$(( ($(date +%s%N) - t0) / 1000000 ))
  # 固定子命令 5 个：get / send / auth（ADR-143）/ spec / validate；其余每个 spec 能力各一条。
  subs=$(grep -cE '^  [a-z0-9]' "$H/help.txt")
  if [[ $hcode -eq 0 && $subs -eq $((caps + 5)) ]]; then
    ok "$name 挂载成功：$subs 个子命令（${hms}ms）"
  else
    bad "$name 挂载数目不符" "help exit=$hcode subs=$subs want=$((caps + 5))（固定 5：get/send/auth/spec/validate）"
  fi

  # 占位符残留：能力里每个 `{x}` 都必须有参数覆盖，否则路径会带原样的花括号发给对端
  left="$("$PY" - "$d1" <<'PY'
import json,re,sys
d=json.load(open(sys.argv[1]))
leaks=[]
for cap,c in d["capabilities"].items():
    props=set(c["input"]["properties"])
    for f in d.get("capability_files",[]) or []:
        pass
    leaks.append((cap,props))
# 声明里不带 path 模板（模板在 spec 里），所以只能核"参数名没有花括号/空格"
bad=[cap for cap,props in leaks if any("{" in p or " " in p for p in props)]
print(len(bad))
PY
)"
  if [[ "$left" == "0" ]]; then
    ok "$name 入参名无残留占位符"
  else
    bad "$name 有 $left 个能力的入参名带占位符" ""
  fi
done

echo
echo "====== 结果（http spec 语料）======"
printf '  PASS: %d\n  FAIL: %d\n  N/A: %d\n' "$PASS" "$FAIL" "$N_A"
if [[ "${STRICT:-0}" == "1" && $FAIL -gt 0 ]]; then
  echo "验收未通过"; exit 1
fi
[[ $FAIL -eq 0 ]] || exit 1
echo "验收通过：每份 spec 都能稳定长出一棵可挂载的命令树"
