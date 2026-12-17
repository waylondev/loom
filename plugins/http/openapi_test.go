package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeSpec 把 spec 文本落盘并返回路径（loadSpec 只吃路径）。
func writeSpec(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "spec.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestLoadSpecPetstore 用仓库里的夹具跑一遍"读 → 索引"：
// $ref 参数展开、路径级参数合并、无 operationId 派生、形状都在这条断言里。
func TestLoadSpecPetstore(t *testing.T) {
	idx, err := loadSpec("testdata/petstore.yaml")
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	if len(idx.Ops) != 4 {
		t.Fatalf("应有 4 个 operation，实际 %d: %v", len(idx.Ops), idx.Order)
	}
	for _, leaf := range []string{"list_pets", "create_pet", "get_pets_by_pet_id", "delete_pet"} {
		if idx.Ops[leaf] == nil {
			t.Fatalf("缺 operation %q: %v", leaf, idx.Order)
		}
	}
	// 无 operationId 的那条派生自 method + path（get /pets/{petId}）。
	get := idx.Ops["get_pets_by_pet_id"]
	if get.Method != "GET" || get.Path != "/pets/{petId}" {
		t.Fatalf("派生 operation 形状不对: %+v", get)
	}
	// 路径参数即使 spec 写 required:false 也必须必填。
	var petID *opParam
	for i := range get.Params {
		if get.Params[i].Flag == "pet_id" {
			petID = &get.Params[i]
		}
	}
	if petID == nil || !petID.Required || petID.In != "path" || petID.Wire != "petId" {
		t.Fatalf("路径参数未按规则归一: %+v", petID)
	}
	// $ref 参数（PetTrace）已展开成具名 header。
	list := idx.Ops["list_pets"]
	var trace *opParam
	for i := range list.Params {
		if list.Params[i].Flag == "x_trace" {
			trace = &list.Params[i]
		}
	}
	if trace == nil || trace.In != "header" {
		t.Fatalf("$ref 参数未展开: %+v", list.Params)
	}
	if idx.SHA256 == "" || len(idx.SHA256) != 64 {
		t.Fatalf("摘要形状不对: %q", idx.SHA256)
	}
}

// TestDeclareShape 声明必须是"宿主能直接用的那份数据"：入参 object schema、
// required 恒为数组、写分类按 method、出参复用 http.get 的 schema。
func TestDeclareShape(t *testing.T) {
	idx, err := loadSpec("testdata/petstore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d := idx.declare()
	if len(d.Capabilities) != 4 {
		t.Fatalf("声明条数不对: %d", len(d.Capabilities))
	}
	if d.InstanceConfig["spec"] != idx.File || d.InstanceConfig["spec_sha256"] != idx.SHA256 {
		t.Fatalf("instance_config 不对: %+v", d.InstanceConfig)
	}

	list := d.Capabilities["http.list_pets"]
	if list.Write {
		t.Fatal("GET 必须判成读")
	}
	props, _ := list.Input["properties"].(map[string]any)
	for _, k := range []string{"query", "headers", "max_bytes"} {
		if props[k] == nil {
			t.Fatalf("通用修饰 %q 缺失: %v", k, props)
		}
	}
	if props["body"] != nil {
		t.Fatal("GET 不该有 --body")
	}
	if req, ok := list.Input["required"].([]string); !ok {
		t.Fatalf("required 必须是 []string（空也要是数组）: %T", list.Input["required"])
	} else if len(req) != 0 {
		t.Fatalf("list_pets 无必填参数: %v", req)
	}

	del := d.Capabilities["http.delete_pet"]
	if !del.Write {
		t.Fatal("DELETE 必须判成写")
	}
	if req, _ := del.Input["required"].([]string); len(req) != 1 || req[0] != "pet_id" {
		t.Fatalf("delete_pet 的 required 应只有 pet_id: %v", req)
	}

	create := d.Capabilities["http.create_pet"]
	cprops, _ := create.Input["properties"].(map[string]any)
	if cprops["body"] == nil || cprops["content_type"] == nil {
		t.Fatalf("有 requestBody 的 operation 应暴露 body/content_type: %v", cprops)
	}

	// 出参与 http.get 同一份（ADR-088：响应原文透传，不存在第二套结果形状）。
	var want map[string]any
	_ = json.Unmarshal(httpOutputSchema, &want)
	got, _ := json.Marshal(list.Output)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("出参 schema 与 http.get 不一致:\n got=%s\nwant=%s", got, exp)
	}
}

// TestLoadSpecRejects operationId 归一后撞名必须报错（命令名唯一是硬约束）。
func TestLoadSpecRejectsOperationIDCollision(t *testing.T) {
	p := writeSpec(t, `openapi: 3.0.3
paths:
  /a:
    get: {operationId: list_pets}
  /b:
    get: {operationId: listPets}
`)
	_, err := loadSpec(p)
	if err == nil || !strings.Contains(err.Error(), "冲突") {
		t.Fatalf("撞名应报错，实际 %v", err)
	}
}

// TestLoadSpecRejectsExternalParamRef 非本地 $ref 必须 fail-closed：
// 静默跳过等于声明里凭空少一个 flag。
func TestLoadSpecRejectsExternalParamRef(t *testing.T) {
	p := writeSpec(t, `openapi: 3.0.3
paths:
  /a:
    get:
      parameters:
        - $ref: "other.yaml#/components/parameters/Q"
`)
	_, err := loadSpec(p)
	if err == nil || !strings.Contains(err.Error(), "本地") {
		t.Fatalf("外链参数引用应报错，实际 %v", err)
	}
}

// TestLoadSpecRejectsNoPaths spec 里没有任何 operation 必须报错（空命令树没有意义）。
func TestLoadSpecRejectsNoPaths(t *testing.T) {
	if _, err := loadSpec(writeSpec(t, "openapi: 3.0.3\n")); err == nil {
		t.Fatal("无 paths 应报错")
	}
	if _, err := loadSpec(writeSpec(t, "paths: {}\n")); err == nil {
		t.Fatal("空 paths 应报错")
	}
}

// TestDeriveLeaf 派生名必须稳定且可读：method + path，复数与占位符都要落成 snake。
func TestDeriveLeaf(t *testing.T) {
	cases := map[string]string{
		"GET /pets":            "get_pets",
		"GET /pets/{petId}":    "get_pets_by_pet_id",
		"DELETE /pets/{petId}": "delete_pets_by_pet_id",
		"POST /store/order":    "post_store_order",
		"PUT /store/order":     "put_store_order",
	}
	for in, want := range cases {
		parts := strings.SplitN(in, " ", 2)
		if got := deriveLeaf(strings.ToLower(parts[0]), parts[1]); got != want {
			t.Errorf("deriveLeaf(%q)=%q，期望 %q", in, got, want)
		}
	}
}

// TestInvokeOpBuildsRequest 调用期只做"参数 → 请求"，冲突一律报错。
//
// 这里只验请求构造（不起网络）：把 path/query/headers/body 的还原规则钉住，
// 真正的字节级往返由 scripts/acceptance-http-openapi.sh 打真夹具。
func TestInvokeOpBuildsRequest(t *testing.T) {
	idx, err := loadSpec("testdata/petstore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	in := &instance{spec: idx}

	op := idx.Ops["delete_pet"]
	// 只验"参数 → 请求"这一步；真正的字节级往返由 acceptance 脚本打真夹具。
	req, rerr := in.buildSpecRequest(op, map[string]any{
		"pet_id":  7,
		"session": "S1",
		"headers": map[string]any{"X-Extra": "1"},
	})
	if rerr != nil {
		t.Fatalf("构造请求失败: %v", rerr)
	}
	if req["path"] != "/pets/7" {
		t.Fatalf("路径占位未替换: %v", req["path"])
	}
	if hdr, _ := req["headers"].(map[string]any); hdr["Cookie"] == nil {
		t.Fatalf("cookie 参数未变成 Cookie 头: %v", req["headers"])
	}
	// 同一个键两处都写 → 报错，不静默取舍。
	if _, err := in.buildSpecRequest(op, map[string]any{
		"pet_id":  7,
		"session": "S1",
		"headers": map[string]any{"Cookie": "a=b"},
	}); err == nil {
		t.Fatal("Cookie 与 --headers 冲突应报错")
	}
	// 缺路径参数 → 报错并点名 flag。
	if _, err := in.buildSpecRequest(op, map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "--pet-id") {
		t.Fatalf("缺路径参数应报错并点名 --pet-id，实际 %v", err)
	}
	// 无 requestBody 的 operation 不收 body。
	if _, err := in.buildSpecRequest(idx.Ops["list_pets"], map[string]any{"body": "x"}); err == nil {
		t.Fatal("GET 传 --body 应报错")
	}
}

// TestInvokeOpQueryConflict 具名 query 参数与 --query 冲突必须报错。
func TestInvokeOpQueryConflict(t *testing.T) {
	idx, err := loadSpec("testdata/petstore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	in := &instance{spec: idx}
	_, err = in.buildSpecRequest(idx.Ops["list_pets"], map[string]any{
		"limit": 1,
		"query": map[string]any{"limit": 2},
	})
	if err == nil || !strings.Contains(err.Error(), "只写一处") {
		t.Fatalf("--limit 与 --query 冲突应报错，实际 %v", err)
	}
}

// TestSpecOpLookup 能力名 → operation 的查表：不是 http. 前缀、或没 spec，都不命中。
func TestSpecOpLookup(t *testing.T) {
	idx, err := loadSpec("testdata/petstore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	in := &instance{spec: idx}
	if op, ok := in.specOp("http.list_pets"); !ok || op.Method != "GET" {
		t.Fatalf("应命中 list_pets: %v %v", op, ok)
	}
	if _, ok := in.specOp("http.nope"); ok {
		t.Fatal("未知能力不该命中")
	}
	if _, ok := in.specOp("db.query"); ok {
		t.Fatal("非 http. 前缀不该命中")
	}
	empty := &instance{}
	if _, ok := empty.specOp("http.list_pets"); ok {
		t.Fatal("没有 spec 时不该命中")
	}
}

// TestTrimSchema 裁 schema 的三条规矩：无类型按 string、object 不展开、array 递归。
func TestTrimSchema(t *testing.T) {
	if got := trimSchema(map[string]any{})["type"]; got != "string" {
		t.Fatalf("无类型应落成 string，实际 %v", got)
	}
	obj := trimSchema(map[string]any{
		"type":       "object",
		"properties": map[string]any{"a": map[string]any{"type": "string"}},
	})
	if _, leaked := obj["properties"]; leaked {
		t.Fatalf("object 不应展开 properties: %v", obj)
	}
	arr := trimSchema(map[string]any{
		"type":  "array",
		"items": map[string]any{"type": "string"},
	})
	if items, ok := arr["items"].(map[string]any); !ok || items["type"] != "string" {
		t.Fatalf("array 的 items 应递归裁剪: %v", arr)
	}
}

// TestLoadSpecSwagger2Body Swagger 2.0 的 in:body 参数要折叠成 --body，且不泄漏成 flag。
func TestLoadSpecSwagger2Body(t *testing.T) {
	p := writeSpec(t, `swagger: "2.0"
consumes: [application/json]
paths:
  /pets:
    post:
      operationId: addPet
      parameters:
        - {name: body, in: body, required: true, schema: {type: object}}
        - {name: dryRun, in: query, type: boolean}
`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	op := idx.Ops["add_pet"]
	if !op.HasBody || op.BodyCT != "application/json" {
		t.Fatalf("body/content-type 未识别: %+v", op)
	}
	for _, prm := range op.Params {
		if prm.In == "body" || prm.Flag == "body" {
			t.Fatalf("body 参数不该留成 flag: %+v", prm)
		}
	}
	if len(op.Params) != 1 || op.Params[0].Flag != "dry_run" {
		t.Fatalf("query 参数应保留 dry_run: %+v", op.Params)
	}
}

// TestRunSpecExitCodes spec 子命令的退出码契约（脚本靠它分支）。
func TestRunSpecExitCodes(t *testing.T) {
	if code := runSpec(nil); code != 2 {
		t.Fatalf("缺 --file 应退 2，实际 %d", code)
	}
	if code := runSpec([]string{"--file", filepath.Join(t.TempDir(), "nope.yaml")}); code != 2 {
		t.Fatalf("文件不存在应退 2，实际 %d", code)
	}
	if code := runSpec([]string{"--file", "testdata/petstore.yaml"}); code != 0 {
		t.Fatalf("正常 spec 应退 0，实际 %d", code)
	}
}
