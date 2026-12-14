package cli

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/waylondev/loom/internal/registry"
)

// TestArrayValuesItemTypes 断言 array 入参的一等公民语义（ADR-043）：
// 元素按 items.type 还原，类型不符必须报错（§2.1 不静默降级）。
func TestArrayValuesItemTypes(t *testing.T) {
	prop := func(itemType string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": itemType}}
	}

	ints, err := arrayValues([]string{"1", " 2 "}, prop("integer"))
	if err != nil {
		t.Fatalf("integer: %v", err)
	}
	if len(ints) != 2 || ints[0].(int64) != 1 || ints[1].(int64) != 2 {
		t.Fatalf("integer 还原错: %#v", ints)
	}

	if _, err := arrayValues([]string{"abc"}, prop("integer")); err == nil {
		t.Fatal("integer 数组传 abc 必须报错（不得静默保留字符串）")
	}

	nums, err := arrayValues([]string{"1.5"}, prop("number"))
	if err != nil || nums[0].(float64) != 1.5 {
		t.Fatalf("number: %v %#v", err, nums)
	}

	bools, err := arrayValues([]string{"true", "false"}, prop("boolean"))
	if err != nil || bools[0].(bool) != true || bools[1].(bool) != false {
		t.Fatalf("boolean: %v %#v", err, bools)
	}
	if _, err := arrayValues([]string{"yes"}, prop("boolean")); err == nil {
		t.Fatal("boolean 数组传 yes 必须报错")
	}

	// 未声明 items.type 或 string → 原样透传（不猜）。
	strs, err := arrayValues([]string{"a", "b"}, map[string]any{"type": "array"})
	if err != nil || strs[0].(string) != "a" {
		t.Fatalf("string 透传: %v %#v", err, strs)
	}
}

// TestArrayFlagJSONElementsSurviveCommas 断言"元素是 JSON 对象的数组入参"不被 CSV 切坏。
//
// pflag 的 StringSlice 按逗号做 CSV 解析，而 `{"a":1,"b":2}` 里必有逗号：修之前
// `--documents '{"_id":1,"n":1}'` 直接 BAD_ARGUMENT（`bare " in non-quoted-field`）。
// 判据只看插件自述的 items.type，与具体驱动无关（Mongo 的 documents/pipeline 是第一个真实用例）。
func TestArrayFlagJSONElementsSurviveCommas(t *testing.T) {
	cmd := &cobra.Command{Use: "t"}
	objArray := map[string]any{"type": "array", "items": map[string]any{"type": "object"}}
	addFlag(cmd, "documents", objArray)
	if err := cmd.Flags().Parse([]string{"--documents", `{"_id":1,"n":1}`, "--documents", `{"_id":2,"n":2}`}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	got, _ := cmd.Flags().GetStringArray("documents")
	if len(got) != 2 || got[0] != `{"_id":1,"n":1}` {
		t.Fatalf("JSON 元素被切分: %#v", got)
	}
	if !jsonElementArray(objArray) {
		t.Error("items.type=object 应判定为 JSON 元素数组")
	}

	// 字符串数组保持原有 CSV 约定（`--k a,b` 与 `--k a --k b` 等价）。
	cmd2 := &cobra.Command{Use: "t"}
	strArray := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	addFlag(cmd2, "paths", strArray)
	if err := cmd2.Flags().Parse([]string{"--paths", "a,b"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if s, _ := cmd2.Flags().GetStringSlice("paths"); len(s) != 2 || s[1] != "b" {
		t.Fatalf("字符串数组的 CSV 约定被改坏: %#v", s)
	}
	if jsonElementArray(strArray) {
		t.Error("items.type=string 不应走 StringArray")
	}
}

// TestIsWriteDeclarationWins 断言写审计分类以插件声明为准（ADR-043），
// 声明优先于能力名后缀启发式——命名自由不该导致审计漏记。
func TestIsWriteDeclarationWins(t *testing.T) {
	// mq.send 不含任何写后缀，但插件声明它是写 → 记写审计。
	spec := &capabilitySpec{capability: "mq.send", writeKnown: true, write: true}
	if !spec.isWrite() {
		t.Fatal("声明 write:true 应优先于后缀启发式（mq.send）")
	}

	// 反向：能力名像写（xxx.set），插件明确声明不是写 → 以声明为准。
	spec = &capabilitySpec{capability: "cache.renew.set", writeKnown: true, write: false}
	if spec.isWrite() {
		t.Fatal("声明 write:false 应优先于后缀启发式")
	}

	// 旧插件未声明 → 回退后缀启发式（兼容期）。
	spec = &capabilitySpec{capability: "db.write"}
	if !spec.isWrite() {
		t.Fatal("未声明时应回退后缀启发式")
	}
	spec = &capabilitySpec{capability: "db.query"}
	if spec.isWrite() {
		t.Fatal("db.query 不应被判为写")
	}
}

// TestBuiltinFallbacksAreData 断言 file 兜底是**数据表**而不是宿主代码里的字面量
// 判断（ADR-043）：任意 kind 都能往表里加一条，宿主逻辑不动。
func TestBuiltinFallbacksAreData(t *testing.T) {
	fileSpecs, ok := builtinFallbacks["file"]
	if !ok {
		t.Fatal(`builtinFallbacks 缺少 "file" 兜底`)
	}
	for _, cap := range []string{"file.list", "file.open", "file.write", "file.delete", "file.stat", "file.rename", "file.mkdir", "file.chmod"} {
		if _, ok := fileSpecs[cap]; !ok {
			t.Fatalf("file 兜底缺少 %s", cap)
		}
	}
	// rename 的两个路径参数都必须兜底声明 root 边界（插件缺失时也要先判越界）。
	if bs := fileSpecs["file.rename"].boundaries; len(bs) != 2 ||
		bs[0].Param != "from" || bs[1].Param != "to" {
		t.Fatalf("file.rename 的边界声明错: %#v", bs)
	}
	// 路径边界由数据声明，不是代码里的 kind 分支。
	if bs := fileSpecs["file.open"].boundaries; len(bs) != 1 || bs[0].Param != "path" || bs[0].Source != "root" {
		t.Fatalf("file.open 的边界声明错: %#v", bs)
	}
	if !fileSpecs["file.write"].write || !fileSpecs["file.write"].writeKnown {
		t.Fatal("file.write 应声明为写路径")
	}
	if fileSpecs["file.list"].writeKnown {
		t.Fatal("file.list 不应声明为写路径")
	}
	// 表是开放的：新增 kind 只需加一条，不需要改宿主判断。
	builtinFallbacks["demo"] = map[string]*capabilitySpec{
		"demo.size": {capability: "demo.size", name: "size", kind: "demo"},
	}
	if _, ok := builtinFallbacks["demo"]["demo.size"]; !ok {
		t.Fatal("builtinFallbacks 应允许任意 kind 追加")
	}
	delete(builtinFallbacks, "demo")
}

// TestEnumViolation 断言 enum 是插件自述的取值集合（ADR-045）：声明了才校验，
// 未声明不虚构约束；数组逐元素校验；违规信息带上声明的集合本身。
func TestEnumViolation(t *testing.T) {
	props := map[string]any{
		"mode": map[string]any{
			"type": "string", "enum": []any{"fast", "safe"},
		},
		"tags": map[string]any{
			"type": "array", "items": map[string]any{"type": "string"},
			"enum": []any{"alpha", "beta"},
		},
		"note": map[string]any{"type": "string"}, // 无 enum → 无约束
	}

	if msg := enumViolation(props, map[string]any{"mode": "fast", "tags": []any{"alpha"}}); msg != "" {
		t.Fatalf("合法取值不应报: %s", msg)
	}
	if msg := enumViolation(props, map[string]any{"mode": "turbo"}); msg == "" {
		t.Fatal("非法取值必须报 BAD_ARGUMENT 依据")
	} else if !strings.Contains(msg, "--mode") || !strings.Contains(msg, "fast safe") {
		t.Fatalf("违规信息应含 flag 名与声明的集合: %s", msg)
	}
	if msg := enumViolation(props, map[string]any{"tags": []any{"alpha", "gamma"}}); msg == "" {
		t.Fatal("数组元素违规必须报")
	}
	if msg := enumViolation(props, map[string]any{"note": "anything"}); msg != "" {
		t.Fatal("未声明 enum 不得虚构约束")
	}
	// 未传该参数不校验（交 required 管）。
	if msg := enumViolation(props, map[string]any{}); msg != "" {
		t.Fatalf("未传参数不该报 enum 违规: %s", msg)
	}
}

// TestEnumHints 断言 enum/default 只进 help 文本，不改变 flag 注册类型（ADR-045）。
func TestEnumHints(t *testing.T) {
	prop := map[string]any{
		"type": "string", "description": "写入模式",
		"enum":    []any{"fast", "safe"},
		"default": "safe",
	}
	if h := withHint(withHint("写入模式", enumHint(prop)), defaultHint(prop)); h != "写入模式 (可选: fast|safe) (default: safe)" {
		t.Fatalf("help 提示拼接错: %q", h)
	}
	// 描述为空时不留前导空格。
	if h := withHint("", enumHint(prop)); h != "可选: fast|safe" {
		t.Fatalf("空描述拼接错: %q", h)
	}
	// 无 enum/default → 不加噪音。
	if h := withHint("x", enumHint(map[string]any{"type": "string"})); h != "x" {
		t.Fatalf("未声明时不该加提示: %q", h)
	}
}

// TestNormalizeBoundaryArray 断言边界参数可以是数组（ADR-045）：逐元素归一化，
// 任一越界即整批拒绝；非字符串元素是调用方契约错误。
func TestNormalizeBoundaryArray(t *testing.T) {
	root := t.TempDir()

	got, code, msg := normalizeBoundary(root, []any{"a.txt", "b.txt"})
	if code != "" {
		t.Fatalf("合法数组不该失败: %s %s", code, msg)
	}
	arr, ok := got.([]any)
	if !ok || len(arr) != 2 {
		t.Fatalf("应返回归一化数组: %#v", got)
	}

	// 一个越界 → 整批拒绝。
	if _, code, _ = normalizeBoundary(root, []any{"ok.txt", "../../etc/passwd"}); code != "PATH_VIOLATION" {
		t.Fatalf("任一元素越界应为 PATH_VIOLATION，得到 %q", code)
	}
	// 非字符串元素 → BAD_ARGUMENT。
	if _, code, _ = normalizeBoundary(root, []any{"ok.txt", 42}); code != "BAD_ARGUMENT" {
		t.Fatalf("非字符串元素应为 BAD_ARGUMENT，得到 %q", code)
	}
	// 标量维持 ADR-043 行为。
	if _, code, _ = normalizeBoundary(root, "ok.txt"); code != "" {
		t.Fatalf("标量合法路径不该失败: %s", code)
	}
	if _, code, _ = normalizeBoundary(root, 42); code != "BAD_ARGUMENT" {
		t.Fatalf("标量非字符串应为 BAD_ARGUMENT，得到 %q", code)
	}
}

// TestBoundaryDeclarationShape 断言 Boundary 的声明形状与 registry 校验同源（ADR-043）。
func TestBoundaryDeclarationShape(t *testing.T) {
	b := &registry.Boundary{Capability: "", Param: "path", Source: "root"}
	if b.Param == "" || b.Source != "root" {
		t.Fatalf("边界声明形状错: %#v", b)
	}
}

// TestDynamicTreeSkipsEchoKind 断言 echo kind 不并入动态命令树（09 §8.49）：
// echo 的命令面只由静态 newEchoCmd 提供（message 是位置参数）。若动态树也为
// echo kind 建子树，`loom --help` 会出现两条 echo，且 `loom echo echo` 被静态
// 命令吃掉（报 accepts 1 arg(s)），即 echo.echo 能力在 CLI 上不可达。
func TestDynamicTreeSkipsEchoKind(t *testing.T) {
	c := &catalog{
		specs: map[string]map[string]*capabilitySpec{
			"echo": {"echo.echo": {capability: "echo.echo", name: "echo", kind: "echo"}},
			"db":   {"db.query": {capability: "db.query", name: "query", kind: "db"}},
		},
		kinds: []string{"db", "echo"},
	}
	cmds := c.dynamicKindCmds()
	if len(cmds) != 1 {
		t.Fatalf("动态树应只生成 db 一棵 subtree，实际 %d 棵", len(cmds))
	}
	if cmds[0].Use != "db" {
		t.Fatalf("保留的 subtree 应为 db，实际 %q", cmds[0].Use)
	}
}

// TestExpandJSONArrayFlag 断言"对象数组入参"同时接受两种写法（ADR-117）：
// 重复 flag 与一整段 JSON 数组文本等价；非法/空数组必须报错，不静默当成一个元素。
func TestExpandJSONArrayFlag(t *testing.T) {
	// 一整段数组文本 → 逐元素展开（元素保持原 JSON 文本）
	got, err := expandJSONArrayFlag([]string{`[{"a":1},{"b":{"c":2}}]`})
	if err != nil {
		t.Fatalf("合法数组文本不该报错: %v", err)
	}
	if len(got) != 2 || got[0] != `{"a":1}` || got[1] != `{"b":{"c":2}}` {
		t.Fatalf("展开结果不对: %#v", got)
	}
	// 重复 flag 原样透传
	in := []string{`{"a":1}`, `{"a":2}`}
	got, err = expandJSONArrayFlag(in)
	if err != nil || len(got) != 2 || got[0] != in[0] {
		t.Fatalf("重复 flag 不该被改写: %#v err=%v", got, err)
	}
	// 单个非数组文本原样透传（交给插件的元素级校验）
	got, err = expandJSONArrayFlag([]string{`{"a":1}`})
	if err != nil || len(got) != 1 {
		t.Fatalf("单个对象文本不该展开: %#v err=%v", got, err)
	}
	// 以 [ 开头但不是合法 JSON → 报错（不回落成"一个元素"）
	if _, err := expandJSONArrayFlag([]string{`[{"a":1}`}); err == nil {
		t.Fatal("残缺数组文本应报错")
	}
	// 空数组 → 展开成零元素，交给插件判语义（ADR-118：宿主不替插件编"要清空"）
	got, err = expandJSONArrayFlag([]string{`[]`})
	if err != nil || len(got) != 0 {
		t.Fatalf("空数组应展开成零元素: %#v err=%v", got, err)
	}
	// 混用数组文本与逐元素写法 → 单独报"别混用"（两段各自合法，错在混用）
	if _, err := expandJSONArrayFlag([]string{`[{"a":1}]`, `{"a":2}`}); err == nil ||
		!strings.Contains(err.Error(), "不要混用") {
		t.Fatalf("混用应报错且指明混用: %v", err)
	}
}

// TestSiblingFlagHelpSaysWhoOwnsIt 断言命令面并集的 flag 在 help 里说清归属（ADR-117）：
// 只有部分兄弟插件声明的入参，描述要带"仅 <refs> 声明"，否则 agent 会把
// postgres 的 --sql 抄到 mongo 上再吃 BAD_ARGUMENT。
func TestSiblingFlagHelpSaysWhoOwnsIt(t *testing.T) {
	pg := &capabilitySpec{plugin: "db:postgres", siblings: nil}
	mg := &capabilitySpec{plugin: "db:mongo", siblings: nil}
	spec := &capabilitySpec{
		capability: "db.query", name: "query", kind: "db",
		props: map[string]any{
			"sql":        map[string]any{"type": "string", "description": "SQL 语句（PostgreSQL 方言）"},
			"max_rows":   map[string]any{"type": "integer", "description": "最多返回的行数"},
			"collection": map[string]any{"type": "string", "description": "集合名"},
		},
		siblings:   map[string]*capabilitySpec{"db:postgres": pg, "db:mongo": mg},
		propOwners: map[string][]string{"sql": {"db:postgres"}, "max_rows": {"db:postgres", "db:mongo"}, "collection": {"db:mongo"}},
	}
	cmd := spec.command()
	for _, c := range []struct{ flag, want string }{
		{"sql", "[仅 postgres]"},
		{"collection", "[仅 mongo]"},
	} {
		d := cmd.Flags().Lookup(c.flag).Usage
		if !strings.Contains(d, c.want) {
			t.Fatalf("--%s 的 help 缺少归属说明 %q：%s", c.flag, c.want, d)
		}
	}
	if d := cmd.Flags().Lookup("max-rows").Usage; strings.Contains(d, "声明") {
		t.Fatalf("全体声明的 flag 不该带归属说明：%s", d)
	}
}
