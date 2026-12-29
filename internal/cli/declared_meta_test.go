package cli

import (
	"testing"

	"github.com/waylondev/loom/internal/config"
)

// ADR-136：能力声明的 description / deprecated 必须出现在三处——命令 Short、
// `--help` 的一列、`loom schema` 的条目。少一处就等于"程序化选能力的一侧看不见".

func TestDeclaredCapDescriptionReachesHelpAndSchema(t *testing.T) {
	caps := map[string]config.CapabilityDecl{
		"http.get_pet_by_id": {
			Input:       objInput("pet_id"),
			Description: "Find pet by ID.",
		},
		"http.old_thing": {
			Input:       objInput(),
			Description: "Old endpoint.",
			Deprecated:  true,
		},
		"http.no_desc": {Input: objInput()},
	}
	cat := buildCatalog(declInstance(caps), env{home: t.TempDir()})

	// 1) Short：有 description 就用它，没有就回落到能力名（不替插件编说明）。
	for cap, want := range map[string]string{
		"http.get_pet_by_id": "Find pet by ID.",
		"http.old_thing":     "【已废弃】Old endpoint.",
		"http.no_desc":       "http.no_desc",
	} {
		spec := cat.specs["http"][cap]
		if spec == nil {
			t.Fatalf("%s 未登记", cap)
		}
		if got := spec.short(); got != want {
			t.Fatalf("%s 的 Short = %q，期望 %q", cap, got, want)
		}
	}

	// 2) cobra 命令上的 Short 与 spec.short() 一致（防"算了但没用上"）。
	for _, c := range cat.dynamicKindCmds() {
		if c.Name() != "http" {
			continue
		}
		for _, sub := range c.Commands() {
			if sub.Name() == "get-pet-by-id" && sub.Short != "Find pet by ID." {
				t.Fatalf("命令 Short = %q", sub.Short)
			}
		}
	}

	// 3) loom schema：description 与 deprecated 都要在。
	sch := serviceSchema("http.old_thing", nil, cat.specs["http"]["http.old_thing"])
	if sch["description"] != "Old endpoint." || sch["deprecated"] != true {
		t.Fatalf("schema 缺元数据: %v", sch)
	}
	sch2 := serviceSchema("http.no_desc", nil, cat.specs["http"]["http.no_desc"])
	if _, ok := sch2["description"]; ok {
		t.Fatalf("没写 description 的能力不该凭空多一个: %v", sch2)
	}
	if _, ok := sch2["deprecated"]; ok {
		t.Fatalf("非废弃能力不该带 deprecated: %v", sch2)
	}
}
