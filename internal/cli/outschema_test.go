package cli

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// 本文件守的是**出参契约**：`loom schema <capability>` 对 agent 声明 result 长什么样，
// 而命令面真正产出的 result 必须与之逐键一致。
//
// 为什么值得单独测：M1 曾出现 schema 说 `file.write -> {ok:boolean}`、
// `file.delete -> {ok:boolean}`，而实际返回 `{affected}` / `{deleted}` 的漂移——
// agent 照 schema 写解析代码会直接崩。旧的实现把 result 形状写了三份
// （SDK 类型、命令面手写 map、schema 手写 map），漂移只是时间问题；
// 现在三处共用一份 SDK 类型，这两条测试防止有人再手写回去。

// TestOutputSchemaContract 断言各能力的 output 契约（字段集 + required + 编码）。
// 这是契约测试：改 SDK 出参类型就必须同步改这里，否则红。
func TestOutputSchemaContract(t *testing.T) {
	cases := []struct {
		capability string
		required   []string // 任何成功信封里必然出现的键
		optional   []string // 带 omitempty 的键
	}{
		{"db.query", []string{"columns", "rows", "row_count"}, nil},
		{"db.write", []string{"affected"}, nil},
		{"db.schema", []string{"tables"}, nil},
		// next_offset 是续读游标，恒出现（ADR-035）：空批回显起点，未指定则 -1。
		{"mq.consume", []string{"messages", "next_offset"}, nil},
		{"mq.publish", []string{"partition", "offset"}, nil},
		{"file.list", []string{"entries"}, nil},
		// file.open 的 offset 是续读凭据，恒出现（ADR-033）：agent 据此推进翻页，
		// 不需要"字段缺失就假定 0"的防御分支。
		{"file.open", []string{"data", "offset"}, []string{"trunc"}},
		{"file.write", []string{"affected"}, nil},
		{"file.delete", []string{"deleted"}, nil},
		{"echo.echo", []string{"message"}, nil},
	}

	for _, tc := range cases {
		sch := outputSchema(tc.capability)
		if sch == nil {
			t.Errorf("%s: outputSchema 为 nil（能力未登记出参类型）", tc.capability)
			continue
		}
		props, _ := sch["properties"].(map[string]any)
		gotProps := keysOf(props)
		wantProps := append(append([]string{}, tc.required...), tc.optional...)
		if !sameSet(gotProps, wantProps) {
			t.Errorf("%s: properties=%v, want %v", tc.capability, gotProps, wantProps)
		}
		req, _ := sch["required"].([]string)
		if !sameSet(req, tc.required) {
			t.Errorf("%s: required=%v, want %v", tc.capability, req, tc.required)
		}
	}

	// 未登记的能力 → 省略 output（仍是合法 draft-07），不得凭空造形状。
	if sch := outputSchema("nosql.query"); sch != nil {
		t.Errorf("未登记能力应返回 nil，得到 %v", sch)
	}
}

// TestOutputSchemaBinaryIsBase64 二进制字段必须是 base64 字符串而不是数组。
// 契约：把任意字节当 UTF-8 文本转出去会静默损坏数据（U+FFFD），所以走 base64。
func TestOutputSchemaBinaryIsBase64(t *testing.T) {
	for _, cap := range []string{"file.open", "mq.consume"} {
		sch := outputSchema(cap)
		props, _ := sch["properties"].(map[string]any)
		var bin map[string]any
		switch cap {
		case "file.open":
			bin, _ = props["data"].(map[string]any)
		case "mq.consume":
			items, _ := props["messages"].(map[string]any)["items"].(map[string]any)
			iprops, _ := items["properties"].(map[string]any)
			bin, _ = iprops["value"].(map[string]any)
		}
		if bin == nil {
			t.Fatalf("%s: 找不到二进制字段的 schema", cap)
		}
		if bin["type"] != "string" || bin["contentEncoding"] != "base64" {
			t.Errorf("%s: 二进制字段应声明 string+base64，得到 %v", cap, bin)
		}
	}
}

// TestOutputSchemaCoversCommandSurface 命令面能产出的每个能力都必须有出参类型。
// 反向防呆：加了新命令却忘了登记类型 → schema 对该能力无话可说，agent 只能瞎猜。
func TestOutputSchemaCoversCommandSurface(t *testing.T) {
	// 与 docs/03 §4 的命令面一一对应（新增命令时同步这里）
	surface := []string{
		"db.query", "db.write", "db.schema",
		"mq.consume", "mq.publish",
		"file.list", "file.open", "file.write", "file.delete",
		"echo.echo",
	}
	root := newRootCmd()
	for _, cap := range surface {
		parts := strings.Split(cap, ".")
		cmd, _, err := root.Find(parts)
		if err != nil || cmd == nil || cmd.Name() != parts[len(parts)-1] {
			t.Errorf("%s: 命令树里不存在该命令（契约与实现不一致）", cap)
		}
		if capabilityResultType(cap) == nil {
			t.Errorf("%s: 未登记出参类型（outschema.go capabilityResultType）", cap)
		}
	}
}

// TestSchemaDeclaredResultMatchesEnvelope 端到端：sqlite 上真实跑 db.*，
// 用信封里 result 的实际键集对照 `loom schema` 声明的 properties。
// 这是唯一能抓住"schema 说谎"的测试——静态比对两边同源，抓不到命令面手写 map 的漂移。
func TestSchemaDeclaredResultMatchesEnvelope(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("db-file 构建依赖本地 GOPROXY/modcache；本测试默认 Windows 跑")
	}
	home := newTestHome(t)
	bin := filepath.Join(home, "plugins", "loom-plugin-db-file.exe")
	buildPlugin(t, filepath.Join("..", "..", "plugins", "db-file"), bin)

	dbPath := filepath.Join(home, "contract.db")
	dsn := strings.ReplaceAll(dbPath, `\`, "/")
	writeConfig(t, home, fmt.Sprintf(`version: 1
instances:
  - id: demo
    plugin: "db:file"
    config:
      dsn: '%s'
`, dsn))
	if b, err := exec.Command(bin, "initdb", dbPath).CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, string(b))
	}

	// 按能力名跑一次真实调用，收集信封 result 的键集
	runs := []struct {
		capability string
		args       []string
	}{
		{"db.query", []string{"db", "query", "--instance", "demo", "--sql", "SELECT 1 AS one"}},
		{"db.write", []string{"db", "write", "--instance", "demo", "--sql", "CREATE TABLE IF NOT EXISTS t (id INTEGER)"}},
		{"db.schema", []string{"db", "schema", "--instance", "demo"}},
	}

	for _, r := range runs {
		out, code := runCLI(append([]string{"--home", home}, r.args...)...)
		if code != 0 {
			t.Fatalf("%s exit=%d out=%s", r.capability, code, out)
		}
		env := parseEnv(t, out)
		result, _ := env["result"].(map[string]any)
		if result == nil {
			t.Fatalf("%s: result 为空", r.capability)
		}
		actual := keysOf(result)

		// 取该能力的声明
		sout, scode := runCLI("--home", home, "schema", r.capability)
		if scode != 0 {
			t.Fatalf("schema %s exit=%d out=%s", r.capability, scode, sout)
		}
		svc, _ := parseEnv(t, sout)["result"].(map[string]any)
		output, _ := svc["output"].(map[string]any)
		if output == nil {
			t.Fatalf("%s: schema 未声明 output", r.capability)
		}
		declared, _ := output["properties"].(map[string]any)
		required, _ := output["required"].([]any)

		// ① 实际出现的每个键都必须在 schema 里声明过（否则 agent 解析不到）
		for _, k := range actual {
			if _, ok := declared[k]; !ok {
				t.Errorf("%s: result 含未声明字段 %q（schema 说谎；declared=%v actual=%v）",
					r.capability, k, keysOf(declared), actual)
			}
		}
		// ② schema 声明的 required 必须真的出现（否则 agent 会读到缺失字段）
		for _, rk := range required {
			name, _ := rk.(string)
			if !containsStr(actual, name) {
				t.Errorf("%s: required 字段 %q 在 result 里缺失（actual=%v）",
					r.capability, name, actual)
			}
		}
	}
}

// ---- 小工具（keysOf 复用 configcmd.go 的实现） ----

func sameSet(got, want []string) bool {
	g := append([]string{}, got...)
	w := append([]string{}, want...)
	sort.Strings(g)
	sort.Strings(w)
	return reflect.DeepEqual(g, w)
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
