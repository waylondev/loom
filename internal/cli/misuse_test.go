package cli

import (
	"os"
	"strings"
	"testing"
	"time"
)

// 本文件钉住 ADR-074：**宿主对调用方输入的误用一律报错，不静默修正**。
//
// 每条用例都对应一个曾经"看起来成功"的误用：拼错能力名、多余位置参数、
// --output 要了不支持的格式、--timeout 写了越界/非法值、入参越出声明区间。
// 修复前它们要么 exit 0 无信封，要么 ok:true 返回了不是调用方要的东西。

// file 是唯一在插件缺失时仍会生成命令的 kind（ADR-020 兜底表），
// 因此用它构造"命令树存在、插件不存在"的场景，无需安装插件。
//
// 注意：命令树由 config 驱动，config 缺失时树为空（一切命令都表现为未知命令），
// 故这些用例给一份**零实例**的合法 config——它足以让 file 的兜底命令进树。
func misuseHome(t *testing.T) string {
	t.Helper()
	home := newTestHome(t)
	writeConfig(t, home, "instances: []\n")
	return home
}

func TestUnknownSubcommandIsFailureEnvelope(t *testing.T) {
	home := misuseHome(t)

	out, code := runCLI("--home", home, "file", "frobnicate")
	if code != 2 {
		t.Fatalf("exit=%d want 2（拼错能力名必须是失败，不能是 exit 0 无输出）", code)
	}
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("ok=%v want false", m["ok"])
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("error=%v want BAD_ARGUMENT", m["error"])
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, `"frobnicate"`) {
		t.Errorf("message 必须点名写错的子命令: %q", msg)
	}
	// 可用能力列表让 agent 一次就能自我纠正，不用再跑一次 help
	for _, cap := range []string{"open", "list", "write"} {
		if !strings.Contains(msg, cap) {
			t.Errorf("message 应列出可用能力 %q: %q", cap, msg)
		}
	}
	if m["exit_code"].(float64) != float64(code) {
		t.Errorf("exit_code=%v 与进程退出码 %d 不恒等", m["exit_code"], code)
	}
}

// 无子命令的群组命令仍只打印用法（stderr）、不发信封、exit 0——
// 这是"查看有哪些能力"的合法用法，与拼错不是一回事。
func TestBareKindPrintsUsageWithoutEnvelope(t *testing.T) {
	home := misuseHome(t)
	out, code := runCLI("--home", home, "file")
	if code != 0 {
		t.Fatalf("exit=%d want 0", code)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("stdout 必须为空（用法只走 stderr），got %q", out)
	}
}

// 位置参数不再被静默忽略：`loom file open -i x --path a 多余` 必须报错，
// 否则 agent 把 SQL/路径写在位置参数上时，会拿到 exit 0 的"成功"。
func TestPositionalArgsRejected(t *testing.T) {
	home := misuseHome(t)
	out, code := runCLI("--home", home, "file", "open", "-i", "x", "--path", "a", "select 1")
	if code != 2 {
		t.Fatalf("exit=%d want 2（多余位置参数必须报错）", code)
	}
	m := parseEnv(t, out)
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
		t.Fatalf("error=%v want BAD_ARGUMENT", m["error"])
	}
}

// --output 只支持 json：要求 yaml 却悄悄给 json，是"表面成功、语义错位"。
func TestOutputMustBeJSON(t *testing.T) {
	home := misuseHome(t)
	for _, args := range [][]string{
		{"--home", home, "version", "--output", "yaml"},
		{"--home", home, "file", "open", "-i", "x", "--path", "a", "--output", "table"},
	} {
		out, code := runCLI(args...)
		if code != 2 {
			t.Fatalf("%v: exit=%d want 2", args, code)
		}
		m := parseEnv(t, out)
		errObj, _ := m["error"].(map[string]any)
		if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
			t.Fatalf("%v: error=%v want BAD_ARGUMENT", args, m["error"])
		}
		if msg, _ := errObj["message"].(string); !strings.Contains(msg, "--output") {
			t.Errorf("%v: message 必须点名 --output: %q", args, msg)
		}
	}
}

// --timeout 非法/越界不再回落 30s 或截断 300s，而是 BAD_ARGUMENT。
func TestTimeoutNotSilentlyCorrected(t *testing.T) {
	home := misuseHome(t)
	cases := []struct{ val, wantSubstr string }{
		{"999s", "上限 5m0s"},
		{"abc", "duration"},
		{"0s", "必须为正"},
		{"-5s", "必须为正"},
	}
	for _, c := range cases {
		out, code := runCLI("--home", home, "file", "open", "-i", "x", "--path", "a", "--timeout", c.val)
		if code != 2 {
			t.Fatalf("--timeout %s: exit=%d want 2", c.val, code)
		}
		m := parseEnv(t, out)
		errObj, _ := m["error"].(map[string]any)
		if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
			t.Fatalf("--timeout %s: error=%v want BAD_ARGUMENT", c.val, m["error"])
		}
		if msg, _ := errObj["message"].(string); !strings.Contains(msg, c.wantSubstr) {
			t.Errorf("--timeout %s: message=%q 应含 %q", c.val, msg, c.wantSubstr)
		}
	}
	// 边界 300s 合法：必须越过 timeout 校验，走到实例解析（本 home 没有实例 x）
	out, _ := runCLI("--home", home, "file", "open", "-i", "x", "--path", "a", "--timeout", "300s")
	m := parseEnv(t, out)
	if errObj, _ := m["error"].(map[string]any); errObj == nil || errObj["code"] != "UNKNOWN_INSTANCE" {
		t.Fatalf("--timeout 300s 应合法（继续走到实例解析），error=%v", m["error"])
	}
}

func TestParseTimeoutBoundaries(t *testing.T) {
	if d, err := parseTimeout("300s"); err != nil || d != 300*time.Second {
		t.Fatalf("300s 必须合法: %v %v", d, err)
	}
	if _, err := parseTimeout("301s"); err == nil {
		t.Fatal("301s 必须报错（不截断到 300s）")
	}
	if d, err := parseTimeout("500ms"); err != nil || d != 500*time.Millisecond {
		t.Fatalf("500ms 必须合法: %v %v", d, err)
	}
}

// 整数区间的契约校验（宿主按插件自述的 minimum/maximum 判定，ADR-074）。
//
// 真实触发点：`mq consume --max-messages 5000` 曾经被插件静默换成 10 条，
// 信封 ok:true——agent 以为读了一大批。
func TestRangeViolation(t *testing.T) {
	props := map[string]any{
		"max_messages": map[string]any{"type": "integer", "minimum": float64(1), "maximum": float64(1000)},
		"max_rows":     map[string]any{"type": "integer", "minimum": float64(0)},
		"count":        map[string]any{"type": "integer", "maximum": float64(500)},
		"offsets":      map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
		"topic":        map[string]any{"type": "string"},
	}
	cases := []struct {
		name   string
		params map[string]any
		want   string // 空 = 通过
	}{
		{"区间内", map[string]any{"max_messages": int64(10)}, ""},
		{"下界", map[string]any{"max_messages": int64(1)}, ""},
		{"上界", map[string]any{"max_messages": int64(1000)}, ""},
		{"低于下界", map[string]any{"max_messages": int64(0)}, "超出声明范围 [1,1000]"},
		{"高于上界", map[string]any{"max_messages": int64(5000)}, "超出声明范围 [1,1000]"},
		{"缺省不校验", map[string]any{"topic": "t"}, ""},
		{"只声明下界-负值", map[string]any{"max_rows": int64(-1)}, "超出声明范围 [0,+∞]"},
		{"只声明上界-越界", map[string]any{"count": int64(501)}, "超出声明范围 [-∞,500]"},
		{"只声明上界-区间内", map[string]any{"count": int64(500)}, ""},
		{"数组逐元素", map[string]any{"offsets": []any{int64(1), int64(-3)}}, ""}, // 该数组未声明边界
		{"字符串不参与", map[string]any{"topic": "abc"}, ""},
	}
	for _, c := range cases {
		got := rangeViolation(props, c.params)
		if c.want == "" && got != "" {
			t.Errorf("%s: 不应报错，got %q", c.name, got)
			continue
		}
		if c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q want 含 %q", c.name, got, c.want)
		}
	}
}

// enum 与区间是同一条契约校验的两个面：paramViolation 必须先报 enum。
func TestParamViolationEnumFirst(t *testing.T) {
	props := map[string]any{
		"mode": map[string]any{"type": "string", "enum": []any{"a", "b"}},
		"n":    map[string]any{"type": "integer", "maximum": float64(5)},
	}
	got := paramViolation(&capabilitySpec{props: props}, map[string]any{"mode": "z", "n": int64(9)})
	if !strings.Contains(got, "--mode") {
		t.Fatalf("应先报 enum 违规，got %q", got)
	}
}

// required 与 minItems 都在宿主判、都发生在拉起插件之前（ADR-119）：
// 参数错的类别不能依赖后端是否可达。
func TestMissingRequired(t *testing.T) {
	eff := &capabilitySpec{
		plugin:   "db-mongo",
		props:    map[string]any{"sql": map[string]any{"type": "string"}, "documents": map[string]any{"type": "array"}},
		required: []string{"sql", "documents"},
	}
	if got := missingRequired(eff, map[string]any{}); !strings.Contains(got, "--documents 必须提供") {
		t.Fatalf("缺必填项应报 documents，got %q", got)
	}
	if got := missingRequired(eff, map[string]any{"documents": []any{}, "sql": "select 1"}); got != "" {
		t.Fatalf("键存在（哪怕是空数组）不算缺，交给 minItems，got %q", got)
	}
	if got := missingRequired(eff, map[string]any{"documents": []any{}, "sql": " "}); !strings.Contains(got, "--sql 不能为空") {
		t.Fatalf("必填项给了空串等于没给，got %q", got)
	}
	if got := missingRequired(&capabilitySpec{props: map[string]any{}}, map[string]any{}); got != "" {
		t.Fatalf("没声明 required 就不该报，got %q", got)
	}
}

func TestArrayMinItems(t *testing.T) {
	props := map[string]any{
		"documents": map[string]any{"type": "array", "minItems": float64(1)},
		"pipeline":  map[string]any{"type": "array"},
	}
	if got := arrayMinItems(props, map[string]any{"documents": []any{}}); !strings.Contains(got, "--documents 至少要 1 个元素") {
		t.Fatalf("空 documents 应报 minItems，got %q", got)
	}
	if got := arrayMinItems(props, map[string]any{"documents": []any{map[string]any{"x": 1}}}); got != "" {
		t.Fatalf("一个元素应放行，got %q", got)
	}
	if got := arrayMinItems(props, map[string]any{"pipeline": []any{}}); got != "" {
		t.Fatalf("未声明 minItems 的数组不判（空管道 = 全表），got %q", got)
	}
	if got := arrayMinItems(props, map[string]any{}); got != "" {
		t.Fatalf("未传该参数不判 minItems，got %q", got)
	}
}

// `--f=` 与 `--f ”` 在 pflag 里都折成零个元素，与 `--f '[]'` 同形（ADR-119）。
// 前者是"给了空的"、后者是"明确要空数组"，只能回到 os.Args 看形态。
func TestExplicitEmptyValue(t *testing.T) {
	saved := os.Args
	t.Cleanup(func() { os.Args = saved })
	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"等号空值", []string{"loom", "db", "write", "--documents="}, true},
		{"空格分隔的空值", []string{"loom", "db", "write", "--documents", ""}, true},
		{"空数组文本不算空值", []string{"loom", "db", "write", "--documents", "[]"}, false},
		{"有值不算空值", []string{"loom", "db", "write", "--documents", `{"x":1}`}, false},
		{"别的 flag 不算", []string{"loom", "db", "write", "--pipeline="}, false},
	}
	for _, c := range cases {
		os.Args = c.args
		if got := explicitEmptyValue("documents"); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestEffFlagListHasPrefix(t *testing.T) {
	eff := &capabilitySpec{props: map[string]any{
		"sort":     map[string]any{"type": "object"},
		"max_rows": map[string]any{"type": "integer"},
	}}
	got := effFlagList(eff)
	// 与 expected.flags 同一口径：带 `--`、按名排序；否则 agent 得为两个字写两套解析（ADR-120）
	want := []string{"--max-rows", "--sort"}
	if len(got) != len(want) {
		t.Fatalf("本实例 flag 表应为 %v，got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("本实例 flag 表应为 %v，got %v", want, got)
		}
	}
}

func TestInvalidFlagValue(t *testing.T) {
	// pflag 两种形态：取值不合法、缺取值。两种都要把 flag 名摘出来，别把尾引号带出来。
	if name, ok := invalidFlagValue(`invalid argument "abc" for "--max-rows" flag: strconv.ParseInt: parsing "abc": invalid syntax`); !ok || name != "--max-rows" {
		t.Fatalf("应摘出 --max-rows，got %q ok=%v", name, ok)
	}
	if name, ok := invalidFlagValue("flag needs an argument: --timeout"); !ok || name != "--timeout" {
		t.Fatalf("应摘出 --timeout，got %q ok=%v", name, ok)
	}
	if _, ok := invalidFlagValue("unknown flag: --limit"); ok {
		t.Fatalf("未知 flag 不是取值错误，不该被这条吞掉")
	}
}
