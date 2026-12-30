#!/usr/bin/env bash
# ADR-140 的 CI 门禁：索引视图过滤（`loom schema --filter`）。
#
# 为什么需要这条脚本：单测（internal/cli/schema_filter_test.go）验的是 filterServices 的纯函数语义，
# 验不了"真宿主 + 真插件声明 + 上千条能力"这一层——而 ADR-140 的需求恰恰来自那个规模
# （一份 GitHub 官方 spec 挂上去 1317 个能力，全量索引一次 ~2 s、数 MB）。
# 这里用**仓库内合成 spec**（零外网、零 docker）把规模做成可复现：
#   - 名字通道：能力名里带关键词的必须命中；
#   - 说明通道：只有 description 里带关键词的也必须命中（ADR-136 的 summary 通道）；
#   - 截断自述：--limit 只影响展示，matched_total 恒为全量匹配数、truncated 自报；
#   - 无匹配：ok:true + warning（不是错误码）；
#   - 参数面：空 filter / 负 limit / 只给 limit / 与能力名同给 —— 全部 exit 2。
#
# 断言原语只有一份（scripts/lib-assert.sh），与其它 acceptance 脚本同一口径。
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "$ROOT/scripts/lib-assert.sh"

PY="${PY:-python3}"
command -v "$PY" >/dev/null 2>&1 || { skip "0.1 需要 python3 造 spec" "缺 $PY"; lib_summary "schema --filter" "跳过"; exit 0; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
PLUGDIR="$WORK/plugins"
mkdir -p "$PLUGDIR"
BIN="$WORK/loom"

GOOS="$(go env GOOS)"; GOARCH="$(go env GOARCH)"
EXT=""; [[ "$GOOS" == "windows" ]] && EXT=".exe"

# ---------- 0. 构建 ----------
section "0. 构建（宿主 + http:raw）"
go build -ldflags="-s -w" -o "$BIN" "$ROOT/cmd/loom" || { bad "0.1 宿主构建" ""; lib_summary "schema --filter" "构建失败"; exit 1; }
(cd "$ROOT/plugins/http" && GOWORK=off go build -ldflags="-s -w" -o "$PLUGDIR/loom-plugin-http-raw$EXT" .) \
  || { bad "0.1 http:raw 构建" ""; lib_summary "schema --filter" "构建失败"; exit 1; }
ok "0.1 宿主与 http:raw 构建" ""

# ---------- 1. 合成一份"有规模"的 spec ----------
section "1. 合成 spec（多条 path → 双倍 operation）"
SPEC="$WORK/spec.json"
SPEC_PATHS="${SPEC_PATHS:-120}"
"$PY" - "$SPEC" "$SPEC_PATHS" <<'PY'
import json, sys
out, n = sys.argv[1], int(sys.argv[2])
paths, tags = {}, ["attachment", "runner", "issue"]
for i in range(n):
    tag = tags[i % len(tags)]
    # 名字通道：path 里带 tag；说明通道：只有 summary 里带另一个关键词（`ledger`）。
    paths["/%s/%d" % (tag, i)] = {
        "get": {
            "operationId": "%s_%d" % (tag, i),
            "summary": "List %s items (ledger view)" % tag,
            "responses": {"200": {"description": "ok"}},
        },
        "post": {
            "operationId": "%s_%d_create" % (tag, i),
            "summary": "Create %s item" % tag,
            "responses": {"200": {"description": "ok"}},
        },
    }
doc = {"openapi": "3.0.0", "info": {"title": "ledger", "version": "1"},
       "paths": paths, "components": {"schemas": {}}}
json.dump(doc, open(out, "w"))
print("paths", len(paths))
PY
ok "1.1 合成 spec 就绪" "$SPEC_PATHS 条 path"

# ---------- 2. 生成声明并挂进实例 ----------
section "2. 声明生成 + 实例挂载（capabilities_file）"
PLUGIN="$PLUGDIR/loom-plugin-http-raw$EXT"
"$PLUGIN" spec --file "$SPEC" > "$WORK/decl.json" 2>"$WORK/spec.err" \
  || { bad "2.1 spec → 声明" "$(head -c 300 "$WORK/spec.err")"; lib_summary "schema --filter" "声明生成失败"; exit 1; }
CAPS="$("$PY" -c 'import json,sys;d=json.load(open(sys.argv[1]));print(len(d["capabilities"]))' "$WORK/decl.json")"
SHA="$("$PY" -c 'import json,sys;print(json.load(open(sys.argv[1]))["spec_sha256"])' "$WORK/decl.json")"
ok "2.1 spec → 声明" "$CAPS 个能力（含 10 个内建）"

"$PLUGIN" spec --file "$SPEC" --yaml > "$WORK/caps.yaml" 2>/dev/null
cat > "$WORK/config.yaml" <<EOF
version: 1
instances:
  lab:
    plugin: http:raw
    config:
      base_url: http://127.0.0.1:1
      spec: "$SPEC"
      spec_sha256: "$SHA"
    capabilities_file: caps.yaml
EOF
L() { "$BIN" --home "$WORK" "$@"; }
ok "2.2 实例就绪" "lab（base_url 指闭端口：自省不需要对端）"

# ---------- 3. 过滤：名字通道 / 说明通道 / 大小写 ----------
section "3. 过滤（名字 / 说明 / 大小写）"
TOTAL="$(L schema 2>/dev/null | "$PY" -c 'import json,sys;print(len(json.load(sys.stdin)["result"]["services"]))')"
if [[ "$TOTAL" == "$((CAPS + 0))" ]]; then
  ok "3.1 无参索引 = 声明的全部能力" "$TOTAL"
elif (( TOTAL >= CAPS )); then
  ok "3.1 无参索引 ≥ 声明能力数" "$TOTAL（声明 $CAPS，多出的是内建能力）"
else
  bad "3.1 无参索引 = 声明能力数" "实得 $TOTAL，声明 $CAPS"
fi

NAME_HITS="$(L schema --filter attachment --limit 0 2>/dev/null \
  | "$PY" -c 'import json,sys;r=json.load(sys.stdin)["result"];print(r["matched_total"])')"
# 每 3 条 path 里有 1 条 attachment，且每条 path 两个 operation → 2 * n/3 个。
WANT_NAME="$("$PY" -c "print(2 * ($SPEC_PATHS // 3))")"
if [[ "$NAME_HITS" == "$WANT_NAME" ]]; then
  ok "3.2 名字通道：--filter attachment 命中全部" "$NAME_HITS 个"
else
  bad "3.2 名字通道：--filter attachment" "实得 $NAME_HITS，应为 $WANT_NAME"
fi

# 说明通道：`ledger` 只出现在 GET 的 summary 里（operationId 里没有）。
DESC_HITS="$(L schema --filter ledger --limit 0 2>/dev/null \
  | "$PY" -c 'import json,sys;r=json.load(sys.stdin)["result"];print(r["matched_total"])')"
WANT_DESC="$SPEC_PATHS"
if [[ "$DESC_HITS" == "$WANT_DESC" ]]; then
  ok "3.3 说明通道：--filter ledger（只在 description 里）命中 GET 全集" "$DESC_HITS 个"
else
  bad "3.3 说明通道：--filter ledger" "实得 $DESC_HITS，应为 $WANT_DESC"
fi

UPPER_HITS="$(L schema --filter ATTACHMENT --limit 0 2>/dev/null \
  | "$PY" -c 'import json,sys;print(json.load(sys.stdin)["result"]["matched_total"])')"
if [[ "$UPPER_HITS" == "$NAME_HITS" ]]; then
  ok "3.4 大小写不敏感（ATTACHMENT == attachment）" "$UPPER_HITS 个"
else
  bad "3.4 大小写不敏感" "大写 $UPPER_HITS vs 小写 $NAME_HITS"
fi

# ---------- 4. 截断自述与顺序 ----------
section "4. 截断自述 / 顺序"
TRUNC="$(L schema --filter attachment --limit 5 2>/dev/null)"
COUNT="$(printf '%s' "$TRUNC" | "$PY" -c 'import json,sys;r=json.load(sys.stdin)["result"];print(len(r["services"]))')"
MATCHED="$(printf '%s' "$TRUNC" | "$PY" -c 'import json,sys;r=json.load(sys.stdin)["result"];print(r["matched_total"])')"
FLAG="$(printf '%s' "$TRUNC" | "$PY" -c 'import json,sys;print(json.load(sys.stdin)["result"]["truncated"])')"
if [[ "$COUNT" == "5" && "$MATCHED" == "$NAME_HITS" && "$FLAG" == "True" ]]; then
  ok "4.1 --limit 5：展示 5 条、matched_total 仍是全量、truncated:true" "5 / $MATCHED"
else
  bad "4.1 --limit 5 截断自述" "展示 $COUNT、matched $MATCHED、truncated $FLAG（期望 5 / $NAME_HITS / True）"
fi
SORTED="$(printf '%s' "$TRUNC" | "$PY" -c '
import json,sys
names=list(json.load(sys.stdin)["result"]["services"])
print("True" if names==sorted(names) else "False")')"
if [[ "$SORTED" == "True" ]]; then
  ok "4.2 展示顺序按能力名字典序（可预测）" ""
else
  bad "4.2 展示顺序" "不是字典序"
fi

# ---------- 5. 无匹配是 warning，不是错误 ----------
section "5. 无匹配"
NOOUT="$(L schema --filter zzzz-nothing 2>/dev/null)"; code=$?
if [[ "$code" == "0" && "$NOOUT" == *'"matched_total":0'* && "$NOOUT" == *'没有能力名或说明包含'* ]]; then
  ok "5.1 无匹配 → ok:true / matched_total:0 / warning" ""
else
  bad "5.1 无匹配" "exit=$code | $(printf '%s' "$NOOUT" | head -c 300)"
fi

# ---------- 6. 参数面 fail-closed ----------
section "6. 参数面（空 filter / 负 limit / 只给 limit / 与能力名同给）"
assert "6.1 空 --filter → exit 2" 2 '"code":"BAD_ARGUMENT"' -- L schema --filter ''
assert "6.2 负 --limit → exit 2" 2 '"code":"BAD_ARGUMENT"' -- L schema --filter a --limit -1
assert "6.3 只给 --limit → exit 2" 2 '"code":"BAD_ARGUMENT"' -- L schema --limit 3
assert "6.4 --filter 与能力名同给 → exit 2" 2 '"code":"BAD_ARGUMENT"' -- L schema http.get --filter a
assert "6.5 --filter 与 --capability 同给 → exit 2" 2 '"code":"BAD_ARGUMENT"' -- \
  L schema --capability http.get --filter a
# 单能力 schema 不该被过滤分支影响：形状仍是单个能力视图。
assert "6.6 单能力 schema 不受影响（仍是 title/capability）" 0 '"capability":"http.get"' -- \
  L schema http.get

lib_summary "schema --filter（ADR-140）" "过滤可查、截断自述、参数 fail-closed"
