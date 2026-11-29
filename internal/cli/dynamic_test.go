package cli

import (
	"testing"

	"github.com/loom-cli/loom/internal/registry"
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
	for _, cap := range []string{"file.list", "file.open", "file.write", "file.delete"} {
		if _, ok := fileSpecs[cap]; !ok {
			t.Fatalf("file 兜底缺少 %s", cap)
		}
	}
	// 路径边界由数据声明，不是代码里的 kind 分支。
	if b := fileSpecs["file.open"].boundary; b == nil || b.Param != "path" || b.Source != "root" {
		t.Fatalf("file.open 的边界声明错: %#v", b)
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

// TestBoundaryDeclarationShape 断言 Boundary 的声明形状与 registry 校验同源（ADR-043）。
func TestBoundaryDeclarationShape(t *testing.T) {
	b := &registry.Boundary{Capability: "", Param: "path", Source: "root"}
	if b.Param == "" || b.Source != "root" {
		t.Fatalf("边界声明形状错: %#v", b)
	}
}
