package declare

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sample() Declaration {
	return Declaration{
		SpecFile:   "/abs/echo.pb",
		SpecSHA256: strings.Repeat("a", 64),
		Capabilities: map[string]Capability{
			"grpc.echo_v1_echo_say":  {Input: map[string]any{"type": "object"}, Output: map[string]any{"type": "object"}, Write: true},
			"grpc.echo_v1_echo_fail": {Input: map[string]any{"type": "object"}, Write: true},
		},
		InstanceConfig: map[string]string{"spec": "/abs/echo.pb", "spec_sha256": strings.Repeat("a", 64)},
		Skipped:        []Skipped{{Method: "echo.v1.Echo.Watch", Reason: "流式方法不在本驱动的一元能力模型里"}},
	}
}

// YAML 的字节必须稳定：同一份声明两次输出逐字相同，且能力名有序。
func TestYAMLDeterministic(t *testing.T) {
	d := sample()
	a, b := d.YAML(), sample().YAML()
	if a != b {
		t.Fatal("同一份声明两次 YAML 不一致")
	}
	if !strings.HasPrefix(a, "capabilities:\n") {
		t.Fatalf("首行必须是 capabilities:，实际 %q", strings.SplitN(a, "\n", 2)[0])
	}
	if strings.Index(a, "grpc.echo_v1_echo_fail") > strings.Index(a, "grpc.echo_v1_echo_say") {
		t.Fatal("能力名必须按字典序输出（字节稳定）")
	}
	if strings.Contains(a, "skipped") {
		t.Fatal("skipped 不属于 capabilities 段，不该出现在这里")
	}
}

func TestJSONShape(t *testing.T) {
	b, err := sample().JSON()
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"spec_file"`, `"spec_sha256"`, `"capabilities"`, `"instance_config"`, `"skipped"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("JSON 缺少 %s：%s", want, s)
		}
	}
	// skipped 为空时必须省掉（否则每个插件的声明里都多一行空数组）。
	d := sample()
	d.Skipped = nil
	b2, _ := d.JSON()
	if strings.Contains(string(b2), `"skipped"`) {
		t.Fatal("skipped 为空时应 omitempty")
	}
}

func TestSHA256File(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.bin")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := SHA256File(p)
	if err != nil {
		t.Fatal(err)
	}
	// 手工可核对：sha256("hello") 的已知值。
	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if sum != want {
		t.Fatalf("摘要 = %s，want %s", sum, want)
	}
	if _, err := SHA256File(filepath.Join(dir, "nope")); err == nil {
		t.Fatal("不存在的文件必须报错（不许返回空摘要让漂移检测永远通过）")
	}
}

func TestAbs(t *testing.T) {
	if _, err := Abs(""); err == nil {
		t.Fatal("空路径必须报错")
	}
	got, err := Abs("rel/x.pb")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("相对路径应绝对化，实际 %q", got)
	}
	// 用 t.TempDir() 造绝对路径：`\a\b.pb` 在 Windows 上是"有根无卷"，IsAbs 为 false，
	// 拿它当"绝对路径"会把这个测试变成平台相关的假失败（CI 上真撞过）。
	abs := filepath.Join(t.TempDir(), "b.pb")
	if again, err := Abs(abs); err != nil || again != filepath.Clean(abs) {
		t.Fatalf("绝对路径应只做 Clean，实际 %q err=%v", again, err)
	}
}

func TestNameAndKebab(t *testing.T) {
	cases := map[string]string{
		"echo.v1|Echo|Say": "echo_v1_echo_say",
		"|Svc|Do":          "svc_do",
		"a-b.c|S|M":        "a_b_c_s_m",
	}
	for in, want := range cases {
		var parts []string
		for _, p := range strings.Split(in, "|") {
			parts = append(parts, p)
		}
		if got := Name(parts...); got != want {
			t.Fatalf("Name(%q) = %q，want %q", in, got, want)
		}
	}
	if got := Kebab("page_size"); got != "page-size" {
		t.Fatalf("Kebab = %q", got)
	}
}

// TestYAMLDescriptionOmittedWhenEmpty（ADR-136）：没有 summary、没有废弃标记的 spec，
// 生成的声明必须与 0.7.0 之前**逐字相同**——"optional 字段不影响既有字节"是这份
// 手写 YAML 的核心承诺（否则每次加字段，所有用户手上的 capabilities 文件都得重生成）。
func TestYAMLDescriptionOmittedWhenEmpty(t *testing.T) {
	d := sample()
	for _, line := range strings.Split(d.YAML(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "description:") ||
			strings.HasPrefix(strings.TrimSpace(line), "deprecated:") {
			t.Fatalf("空元数据不该出现在 YAML 里: %q", line)
		}
	}

	// 有值时必须出现，且 description 是 JSON 字符串（YAML 的双引号标量，转义安全）。
	c := d.Capabilities[d.Names()[0]]
	c.Description = "含 \"引号\" 与\n换行"
	c.Deprecated = true
	d.Capabilities[d.Names()[0]] = c
	y := d.YAML()
	if !strings.Contains(y, `description: "含 \"引号\" 与\n换行"`) {
		t.Fatalf("description 未按 JSON 字符串输出: %s", y)
	}
	if !strings.Contains(y, "deprecated: true") {
		t.Fatalf("deprecated 未输出: %s", y)
	}
}
