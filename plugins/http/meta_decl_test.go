package main

import (
	"strings"
	"testing"
)

// ADR-136：spec 里写着的人话与废弃标记必须进声明，而不是烂在索引里。
// 这段夹具刻意覆盖三种情形：有 summary、只有 description（Swagger 2 常见）、
// operation 与参数各自被标 deprecated。
const metaSpec = `openapi: 3.0.3
info: {title: meta, version: "1"}
paths:
  /pets/{petId}:
    get:
      operationId: getPet
      summary: Find pet by ID.
      deprecated: true
      parameters:
        - name: petId
          in: path
          required: true
          schema: {type: string}
        - name: legacy
          in: query
          deprecated: true
          description: 老参数
          schema: {type: string}
      responses: {"200": {description: ok}}
  /legacy:
    get:
      operationId: legacyThing
      description: |
        只有 description 没有 summary 的旧接口。
        第二行不该进标题。
      responses: {"200": {description: ok}}
`

func TestDeclarationCarriesDescriptionAndDeprecated(t *testing.T) {
	idx, err := loadSpec(writeSpec(t, metaSpec))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	d, err := idx.declare()
	if err != nil {
		t.Fatalf("declare: %v", err)
	}
	got := d.Capabilities["http.get_pet"]
	if got.Description != "Find pet by ID." {
		t.Fatalf("summary 未进声明: %+v", got)
	}
	if !got.Deprecated {
		t.Fatalf("operation 级 deprecated 未进声明: %+v", got)
	}
	// 只有 description：取首行，且不把第二行也塞进标题。
	legacy := d.Capabilities["http.legacy_thing"]
	if legacy.Description != "只有 description 没有 summary 的旧接口。" {
		t.Fatalf("description 回落不对: %q", legacy.Description)
	}
	if legacy.Deprecated {
		t.Fatalf("未标 deprecated 的 operation 不该被标: %+v", legacy)
	}
	// 参数级 deprecated：改的是这个 flag 的说明，不是整个能力。
	props := got.Input["properties"].(map[string]any)
	q := props["legacy"].(map[string]any)
	if s, _ := q["description"].(string); !strings.HasPrefix(s, "【已废弃】") {
		t.Fatalf("参数级 deprecated 未标注: %v", q)
	}
	if p, _ := props["pet_id"].(map[string]any); p != nil {
		if s, _ := p["description"].(string); strings.Contains(s, "已废弃") {
			t.Fatalf("没标 deprecated 的参数被误标: %v", p)
		}
	}
	// YAML 里也要有（落盘物是给人看的那一份）。
	y := d.YAML()
	if !strings.Contains(y, `description: "Find pet by ID."`) || !strings.Contains(y, "deprecated: true") {
		t.Fatalf("YAML 缺元数据:\n%s", y)
	}
}
