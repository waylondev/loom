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
//
// 自足性（本用例曾因此红过 CI）：能力命令（`loom db query` 等）是**动态生成**的
// （ADR-041），只有 config.yaml 里声明了该 kind 的实例、且该插件可定位时才存在。
// 直接拿 `db query --help` 断言，等于要求跑测机器的家目录恰好有一份 config——
// CI 上没有，于是它退化成 "unknown command" 的失败信封。所以这里统一给隔离
// `--home`（最小 config，instances: []）：`file` 由内建兜底稳定生成
// （ADR-020），`db` 稳定不存在，结果与环境无关。
func TestHelpGoesToStderr(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances: []\n")

	cases := []struct {
		name string
		args []string
	}{
		{"root help", []string{"--help"}},
		{"short flag", []string{"-h"}},
		{"static subcommand help", []string{"plugin", "--help"}},
		{"nested subcommand help", []string{"plugin", "check", "--help"}},
		{"dynamic command help", []string{"file", "open", "--help"}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// runCLI 只截 stdout
			out, code := runCLI(append([]string{"--home", home}, c.args...)...)
			if strings.TrimSpace(out) != "" {
				t.Errorf("stdout 必须为空（help 只走 stderr），实际 %d 字节：%q", len(out), out)
			}
			if code != 0 {
				t.Errorf("help 应 exit 0，实际 %d", code)
			}
		})
	}
}

// TestHelpOnMissingCommandIsBadArgument 盯住 docs/03 §5.1 的第二条：
// 命令树是动态的，help 只对**存在**的命令成立；未生成的命令上请求 `--help`
// 是"命令不存在"，必须走失败信封（BAD_ARGUMENT/exit 2），而不是 exit 0 的 help。
// 两者混了，agent 会把"这个能力在此环境没配"误读成"我在看用法"。
//
// 用最小 config（instances: []）：`db` 不会进命令树，与机器上装没装 db 插件无关
// （capacity 目录只由 config 实例驱动）。
func TestHelpOnMissingCommandIsBadArgument(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances: []\n")

	out, code := runCLI("--home", home, "db", "query", "--help")
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("未生成的命令上 --help 应是失败信封，实际 %q", out)
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "BAD_ARGUMENT" {
		t.Errorf("error.code=%v（want BAD_ARGUMENT）", errObj)
	}
	if code != 2 {
		t.Errorf("exit=%d（want 2）", code)
	}
}

// TestUsageErrorIsNotHelp 区分"显式请求 help"与"参数写错"：
// 前者 exit 0 且不出信封；后者必须是失败信封 + BAD_ARGUMENT/exit 2。
// 两者混为一谈会让 agent 无法判断"是我写错了，还是我在看文档"。
//
// 同样要求命令真实存在（`file open` 由内建兜底生成）：否则"未知命令"也能让
// 本用例通过，断言就变成了空转。
func TestUsageErrorIsNotHelp(t *testing.T) {
	home := newTestHome(t)
	writeConfig(t, home, "version: 1\ninstances: []\n")

	out, code := runCLI("--home", home, "file", "open", "--bogus-flag")
	if strings.TrimSpace(out) == "" {
		t.Fatalf("用法错误的 stdout 必须是失败信封，实际为空（exit=%d）", code)
	}
	if !strings.Contains(out, `"ok":false`) {
		t.Errorf("应是失败信封，实际 %q", out)
	}
	if !strings.Contains(out, `"code":"BAD_ARGUMENT"`) {
		t.Errorf("应是 BAD_ARGUMENT，实际 %q", out)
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
