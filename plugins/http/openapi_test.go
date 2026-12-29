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
	if len(idx.Ops) != 5 {
		t.Fatalf("应有 5 个 operation，实际 %d: %v", len(idx.Ops), idx.Order)
	}
	for _, leaf := range []string{"list_pets", "create_pet", "get_pets_by_pet_id", "delete_pet", "get_label"} {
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
	d, derr := idx.declare()
	if derr != nil {
		t.Fatal(derr)
	}
	if len(d.Capabilities) != 5 {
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
	// `dryRun` 现在与通用修饰 --dry-run 撞名（ADR-135 把 --dry-run 变成每个能力的旋钮），
	// 于是走 ADR-133 的逃逸：加 p_ 前缀，线上名仍是 dryRun。
	if len(op.Params) != 1 || op.Params[0].Flag != "p_dry_run" || op.Params[0].Wire != "dryRun" {
		t.Fatalf("撞 --dry-run 的参数应改名为 p_dry_run 且保持线上名: %+v", op.Params)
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

// TestPathParamNotDoubleEscaped（ADR-126）：路径参数的值必须原样交给传输层。
//
// 回归对象：此前在插件里先 url.PathEscape 一次，传输层把值写进 url.URL.Path
// （**已解码**形态）再编码一次 → `/pets/a b` 实际发成 `/pets/a%2520b`，
// 服务端解码得到字面量 `a%20b`：请求落到另一个资源上，而且看起来一切正常。
// 纯构造层能验的就是"值没被二次转义"，字节级由 end-to-end 脚本钉住。
func TestPathParamNotDoubleEscaped(t *testing.T) {
	p := writeSpec(t, `
openapi: 3.0.3
info: {title: e, version: "1"}
paths:
  /pets/{petId}:
    get:
      operationId: showPet
      parameters:
        - {name: petId, in: path, required: true, schema: {type: string}}
`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	in := &instance{spec: idx}
	req, err := in.buildSpecRequest(idx.Ops["show_pet"], map[string]any{"pet_id": "a b"})
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if req["path"] != "/pets/a b" {
		t.Fatalf("路径参数不该被预先转义（双重编码），实际 %q", req["path"])
	}
	if req, _ = in.buildSpecRequest(idx.Ops["show_pet"], map[string]any{"pet_id": "100%"}); req["path"] != "/pets/100%" {
		t.Fatalf("百分号应原样交给传输层编码，实际 %q", req["path"])
	}
}

// TestPathParamStructuralCharsRejected（ADR-126）：会改变 URL 结构的字符必须拒绝。
//
// `/` 多切一段、`?` 被当成查询串起点、`#` 从不发给服务端——转义它们等于让
// agent 以为发出去的是 A，实际落到 B。拒绝比"猜一个编码"诚实。
func TestPathParamStructuralCharsRejected(t *testing.T) {
	p := writeSpec(t, `
openapi: 3.0.3
info: {title: e, version: "1"}
paths:
  /pets/{petId}:
    get:
      operationId: showPet
      parameters:
        - {name: petId, in: path, required: true, schema: {type: string}}
`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	in := &instance{spec: idx}
	for _, v := range []string{"a/b", "x?y=1", "x#frag", "a\nb"} {
		if _, err := in.buildSpecRequest(idx.Ops["show_pet"], map[string]any{"pet_id": v}); err == nil {
			t.Fatalf("值 %q 含结构字符应报错", v)
		}
	}
}

// TestDeclareRejectsBuiltinCapName（ADR-126）：operationId 不得顶替内建能力。
//
// 实测后果：`operationId: get` 让宿主把声明当成 http.get 的"另一个变体"，
// `--path` 被划给"兄弟插件"，`loom http get --path /x` 当场失效，错误信息
// 读起来像调用方写错了 flag。声明面必须在生成期就拒绝。
func TestDeclareRejectsBuiltinCapName(t *testing.T) {
	p := writeSpec(t, `
openapi: 3.0.3
info: {title: e, version: "1"}
paths:
  /a:
    get:
      operationId: get
  /b:
    post:
      operationId: send
`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, derr := idx.declare(); derr == nil || !strings.Contains(derr.Error(), "内建能力同名") {
		t.Fatalf("与内建能力同名应报错，实际 %v", derr)
	}
}

// TestSameNameDifferentLocationGetsLocationPrefix（ADR-134）：同名不同位置按位置加前缀。
//
// 回归对象：query 的 `id` 与 path 的 `id` 都归一成 flag `id`，ADR-126 之后是**整份 spec 报错**——
// 对 k8s 官方 swagger（`/pods/{name}/proxy/{path}` 里 query 与 path 各有一个 `path`）就是 588 个
// path 全废。现在改成按位置区分：`path_id` / `query_id`，线上名不变。
func TestSameNameDifferentLocationGetsLocationPrefix(t *testing.T) {
	p := writeSpec(t, `
openapi: 3.0.3
info: {title: e, version: "1"}
paths:
  /d/{id}:
    get:
      operationId: dualId
      parameters:
        - {name: id, in: path, required: true, schema: {type: string}}
        - {name: id, in: query, schema: {type: string}}
`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	decl, derr := idx.declare()
	if derr != nil {
		t.Fatalf("同名不同位置应加位置前缀而不是拒整份 spec，实际 %v", derr)
	}
	props := decl.Capabilities["http.dual_id"].Input["properties"].(map[string]any)
	// path 位置保留短名（URL 里的那个最"自然"），query 位置加前缀。
	for _, want := range []string{"id", "query_id"} {
		if _, ok := props[want]; !ok {
			t.Fatalf("缺少 %q，实际 %v", want, props)
		}
	}
}

// TestSameLocationDuplicateStillRejected（ADR-134）：同一位置的两个同名参数仍是真歧义。
//
// `Foo-Bar` 与 `foo_bar` 都是 query 参数 → 归一后都是 `foo_bar`。位置前缀救不了它
// （加完还是同一个名字），这种必须报错：静默择一是 ADR-126 已否的事。
func TestSameLocationDuplicateStillRejected(t *testing.T) {
	p := writeSpec(t, `
openapi: 3.0.3
info: {title: e, version: "1"}
paths:
  /e:
    get:
      operationId: sameLoc
      parameters:
        - {name: Foo-Bar, in: query, schema: {type: string}}
        - {name: foo_bar, in: query, schema: {type: string}}
`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, derr := idx.declare(); derr == nil || !strings.Contains(derr.Error(), "归一后都叫") {
		t.Fatalf("同位置同名应报错，实际 %v", derr)
	}
}

// TestGenericPropCollisionRenamesParamWithPrefix（ADR-133）：撞通用修饰名的参数改名，不整份 spec 卡死。
//
// ADR-126 的处理是**拒绝整份 spec**——对自家 spec 成立，对第三方官方文档不成立：
// Jira Cloud 官方 OpenAPI（631 个 operation）里就有一个参数叫 query，一行报错让整份文档不可用。
// 现在改成给参数加位置前缀 `p_`（线上名不变、help 里写明原参数名），既不静默丢参，也不拒整份文档。
func TestGenericPropCollisionRenamesParamWithPrefix(t *testing.T) {
	p := writeSpec(t, `
openapi: 3.0.3
info: {title: e, version: "1"}
paths:
  /e:
    get:
      operationId: reservedNames
      parameters:
        - {name: query, in: query, schema: {type: string}}
`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	decl, derr := idx.declare()
	if derr != nil {
		t.Fatalf("撞名应改名而不是拒整份 spec，实际 %v", derr)
	}
	props := decl.Capabilities["http.reserved_names"].Input["properties"].(map[string]any)
	for _, want := range []string{"p_query"} {
		if _, ok := props[want]; !ok {
			t.Fatalf("缺少改名后的 %q，实际 %v", want, props)
		}
	}
	// 通用旋钮还在，而且没被覆盖。
	if _, ok := props["query"]; !ok {
		t.Fatalf("通用 --query 修饰不该被顶掉")
	}
	// 线上名不变（改名只发生在 flag 层），并且原参数名要出现在 help 里。
	var found bool
	for _, op := range idx.Ops {
		for _, prm := range op.Params {
			if prm.Flag != "p_query" {
				continue
			}
			found = true
			if prm.Wire != "query" {
				t.Fatalf("线上名应保持 query，实际 %q", prm.Wire)
			}
			desc, _ := prm.Schema["description"].(string)
			if !strings.Contains(desc, "原参数名 query") {
				t.Fatalf("help 必须写明原参数名，实际 %q", desc)
			}
		}
	}
	if !found {
		t.Fatalf("参数没进索引")
	}
}

// TestSwagger2BasePath（ADR-126）：Swagger 2.0 的 basePath 是路径的一部分。
//
// 不拼上去，整份 spec 的请求都会少一层前缀（打到 404 上还以为是权限问题）。
// OAS3 的 servers 不在此列：base_url 归实例配置。
func TestSwagger2BasePath(t *testing.T) {
	p := writeSpec(t, `{
  "swagger": "2.0",
  "info": {"title": "sw2", "version": "1"},
  "basePath": "/api/v1",
  "paths": {"/things/{id}": {"get": {"operationId": "getThing",
    "parameters": [{"name": "id", "in": "path", "required": true, "type": "string"}]}}}
}`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	if op := idx.Ops["get_thing"]; op == nil || op.Path != "/api/v1/things/{id}" {
		t.Fatalf("basePath 未拼进路径: %+v", op)
	}
}

// TestPathItemRefResolved（ADR-126）：path item 也可以是 $ref，不跟进去整条路径静默消失。
func TestPathItemRefResolved(t *testing.T) {
	p := writeSpec(t, `{
  "swagger": "2.0", "info": {"title": "x", "version": "1"},
  "paths": {"/things": {"$ref": "#/x-shared/thing"}},
  "x-shared": {"thing": {"get": {"operationId": "listThings"}}}
}`)
	idx, err := loadSpec(p)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Ops["list_things"] == nil {
		t.Fatalf("path item 的 $ref 未展开: %v", idx.Order)
	}
}

// TestSpecFileIsAbsolute（ADR-126）：声明里的 spec 路径必须是绝对路径。
//
// 它会被原样抄进 instance.config.spec，而那个路径按进程 cwd 解析——
// 相对路径意味着"换个目录敲命令就找不到 spec"。
func TestSpecFileIsAbsolute(t *testing.T) {
	idx, err := loadSpec("testdata/petstore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(idx.File) {
		t.Fatalf("spec_file 应是绝对路径，实际 %q", idx.File)
	}
	d, derr := idx.declare()
	if derr != nil {
		t.Fatal(derr)
	}
	if d.InstanceConfig["spec"] != idx.File {
		t.Fatalf("instance_config.spec 应与 spec_file 同源: %v", d.InstanceConfig)
	}
}
