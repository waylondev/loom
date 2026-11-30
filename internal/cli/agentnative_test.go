package cli

import (
	"io"
	"os"
	"strings"
	"testing"
)

// TestHelpGoesToStderr 盯住 docs/03 §5.1：help 是唯一的"人读文本"，
// 必须走 stderr，stdout 保持 0 字节。破这条就等于让 agent 在
// "解析信封"和"读到一段用法说明"之间随机失败——而且失败得很隐蔽。
//
// 没有它，`root.SetOut(os.Stdout)` 这样一行改动就能悄悄把契约推翻，
// 而所有 golden 测试都不会红（golden 只测信封）。
func TestHelpGoesToStderr(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"root help", []string{"--help"}},
		{"short flag", []string{"-h"}},
		{"static subcommand help", []string{"plugin", "--help"}},
		{"nested subcommand help", []string{"plugin", "check", "--help"}},
		{"plugin help", []string{"plugin", "--help"}},
	}

	// 为什么不用 `db query --help` 作用例：能力命令（`loom db query` 等）是
	// **动态生成**的，只有 config.yaml 里声明了该 kind 的实例时才存在
	// （08 §1 dynamicCommands）。拿它当 help 用例，等于让测试依赖跑测机器的
	// 家目录里恰好有一份 config——CI 上没有，于是 `loom db query --help`
	// 变成 "unknown command" 的失败信封（无本地配置时必红）。
	// help 路由是 cobra 全局行为，静态子命令足以覆盖；能力命令一旦存在，走的是同一条路径。

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, _ := runCLI(c.args...) // runCLI 只截 stdout
			if strings.TrimSpace(out) != "" {
				t.Errorf("stdout 必须为空（help 只走 stderr），实际 %d 字节：%q", len(out), out)
			}
		})
	}
}

// TestUsageErrorIsNotHelp 区分"显式请求 help"与"参数写错"：
// 前者 exit 0 且不出信封；后者必须是失败信封 + BAD_ARGUMENT/exit 2。
// 两者混为一谈会让 agent 无法判断"是我写错了，还是我在看文档"。
func TestUsageErrorIsNotHelp(t *testing.T) {
	out, code := runCLI("db", "query", "--bogus-flag")
	if strings.TrimSpace(out) == "" {
		t.Fatalf("用法错误的 stdout 必须是失败信封，实际为空（exit=%d）", code)
	}
	if !strings.Contains(out, `"ok":false`) {
		t.Errorf("应是失败信封，实际 %q", out)
	}
	if code == 0 {
		t.Errorf("用法错误不应 exit 0")
	}
}

// TestHelpDoesNotEmitEnvelope 反向断言：help 路径不得产出信封
// （否则 agent 会把 help 当成功结果消费）。
func TestHelpDoesNotEmitEnvelope(t *testing.T) {
	dir := t.TempDir()
	errFile, err := os.Create(dir + "/stderr.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer errFile.Close()

	oldOut, oldErr := os.Stdout, os.Stderr
	r, w, _ := os.Pipe()
	os.Stdout, os.Stderr = w, errFile
	code := Run([]string{"--help"})
	w.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	b, _ := io.ReadAll(r)
	r.Close()

	if strings.Contains(string(b), `"envelope_version"`) {
		t.Errorf("help 路径不该产出信封，实际 %s", string(b))
	}
	if code != 0 {
		t.Errorf("help 应 exit 0，实际 %d", code)
	}
	if st, _ := errFile.Stat(); st.Size() == 0 {
		t.Errorf("help 文本应写 stderr，实际 stderr 为空")
	}
}
