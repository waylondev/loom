package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/waylondev/loom/internal/config"
)

// runCLIStdin 与 runCLI 同形，额外把标准输入换成给定内容（`--secret` 只从 stdin 读）。
func runCLIStdin(stdin string, args ...string) (string, int) {
	var buf bytes.Buffer
	oldOut, oldIn := os.Stdout, os.Stdin
	r, w, _ := os.Pipe()
	inR, inW, _ := os.Pipe()
	os.Stdout, os.Stdin = w, inR
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	go func() {
		_, _ = inW.WriteString(stdin)
		_ = inW.Close()
	}()
	code := Run(args)
	_ = w.Close()
	os.Stdout, os.Stdin = oldOut, oldIn
	<-done
	_ = r.Close()
	_ = inR.Close()
	return strings.TrimSpace(buf.String()), code
}

// login 的结果解析成 map（result 字段的形状在 03 §2 里是 any）。
func loginResultOf(t *testing.T, out string) map[string]any {
	t.Helper()
	m := parseEnv(t, out)
	res, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("result 不是对象: %v", m["result"])
	}
	return res
}

// 核心路径：一条命令接进一个新实例，之后调用直接复用（无需再给参数）。
func TestLoginCreatesInstanceAndIsReusable(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	out, code := runCLIStdin("", "--home", home, "login", "probe", "--plugin", "echo:echo")
	if code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	m := parseEnv(t, out)
	if m["command"] != "login" {
		t.Errorf("command=%v", m["command"])
	}
	// 豁免命令：instance/plugin 字段留空，真实名字只在 result 里
	if v, has := m["instance"]; has && v != nil && v != "" {
		t.Errorf("login 的 instance 字段应为空: %v", v)
	}
	res := loginResultOf(t, out)
	if res["instance"] != "probe" || res["plugin"] != "echo:echo" {
		t.Errorf("result 定位不对: %v", res)
	}
	if res["config_created"] != true {
		t.Errorf("首次登录应报 config_created=true: %v", res)
	}
	connect, ok := res["connect"].(map[string]any)
	if !ok || connect["ok"] != true {
		t.Errorf("连接自检没跑或没通过: %v", res["connect"])
	}
	next, _ := res["next"].(string)
	if !strings.HasPrefix(next, "loom echo ") || !strings.Contains(next, "-i probe") {
		t.Errorf("next 提示不像一条能跑的命令: %q", next)
	}

	// 配置能被读回来，且 instance 立即可用
	f, err := config.Load(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(f.Instances) != 1 || f.Instances[0].ID != "probe" {
		t.Fatalf("instances=%+v", f.Instances)
	}
	echoOut, echoCode := runCLIStdin("", "--home", home, "echo", "hi", "--instance", "probe")
	if echoCode != 0 {
		t.Fatalf("登录后的实例不可用(%d): %s", echoCode, echoOut)
	}
}

// 密钥：从 stdin 读、写 0600 文件、config 里只留 ref、输出里永不出现明文。
func TestLoginStoresSecretAndNeverEchoesIt(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	const secret = "p@ssw0rd-must-not-leak"
	out, code := runCLIStdin(secret+"\n", "--home", home, "login", "s1",
		"--plugin", "echo:echo", "--secret", "password", "--secret-store", "file", "--no-probe")
	if code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	if strings.Contains(out, secret) {
		t.Fatal("信封里出现了密钥明文")
	}
	path := filepath.Join(home, "secrets", "s1-password")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("密钥文件没写出来: %v", err)
	}
	if string(b) != secret {
		t.Errorf("密钥文件内容不对: %q", b)
	}
	if st, _ := os.Stat(path); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("密钥文件权限必须是 0600: %v", st.Mode().Perm())
	}
	res := loginResultOf(t, out)
	creds, ok := res["credentials"].([]any)
	if !ok || len(creds) != 1 {
		t.Fatalf("credentials=%v", res["credentials"])
	}
	c0 := creds[0].(map[string]any)
	if c0["source"] != "file:"+path || c0["written"] != true {
		t.Errorf("credential view 不对: %v", c0)
	}
	if c0["bytes"] != float64(len(secret)) {
		t.Errorf("bytes 应报密钥长度（贴对了吗的唯一安全信号）: %v", c0["bytes"])
	}
	f, err := config.Load(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Instances[0].Credentials["password"] != "file:"+path {
		t.Errorf("config 里应只留 ref: %+v", f.Instances[0].Credentials)
	}
}

// 已存在的实例默认不动；--force 才覆盖（且不产生第二条）。
func TestLoginRefusesExistingUnlessForced(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	if _, code := runCLIStdin("", "--home", home, "login", "dup", "--plugin", "echo:echo", "--no-probe"); code != 0 {
		t.Fatalf("首次登录失败(%d)", code)
	}
	out, code := runCLIStdin("", "--home", home, "login", "dup", "--plugin", "echo:echo", "--no-probe")
	if code != 2 {
		t.Fatalf("重复登录应 exit 2，得到 %d: %s", code, out)
	}
	if m := parseEnv(t, out); m["error"].(map[string]any)["code"] != "BAD_ARGUMENT" {
		t.Errorf("code=%v", m["error"])
	}
	out, code = runCLIStdin("", "--home", home, "login", "dup", "--plugin", "echo:echo", "--no-probe", "--force")
	if code != 0 {
		t.Fatalf("--force 应成功(%d): %s", code, out)
	}
	if res := loginResultOf(t, out); res["config_replaced"] != true {
		t.Errorf("--force 应报 config_replaced=true: %v", res)
	}
	f, _ := config.Load(filepath.Join(home, "config.yaml"))
	if len(f.Instances) != 1 {
		t.Fatalf("--force 后应仍只有一条: %+v", f.Instances)
	}
}

// 参数面 fail-closed：都在写盘之前报 BAD_ARGUMENT（exit 2）。
func TestLoginArgsFailClosed(t *testing.T) {
	home := newTestHome(t)
	cases := [][]string{
		{"login"},                              // 没有实例名
		{"login", "x"},                         // 没有 --plugin
		{"login", "x", "--plugin", "nonsense"}, // plugin 引用坏
		{"login", "x", "--plugin", "echo:echo", "--set", "a=1", "--set", "a=2"}, // 重复键
		{"login", "x", "--plugin", "echo:echo", "--set", "novalue"},             // 不是 k=v
		{"login", "x", "--plugin", "echo:echo", "--cred", "k=plain"},            // ref 不是三种源
		{"login", "x", "--plugin", "echo:echo", "--secret", "a", "--secret", "b"},
		{"login", "x", "--plugin", "echo:echo", "--secret", "a", "--secret-store", "vault"},
	}
	for _, args := range cases {
		out, code := runCLIStdin("s\n", append([]string{"--home", home}, args...)...)
		if code != 2 {
			t.Errorf("%v: exit=%d (want 2): %s", args, code, out)
			continue
		}
		m := parseEnv(t, out)
		if m["error"].(map[string]any)["code"] != "BAD_ARGUMENT" {
			t.Errorf("%v: code=%v", args, m["error"])
		}
	}
	// 空 stdin 的密钥也不是合法状态
	out, code := runCLIStdin("\n\n", "--home", home, "login", "x", "--plugin", "echo:echo", "--secret", "pw")
	if code != 2 || !strings.Contains(out, "空") {
		t.Errorf("空密钥应 exit 2 并说清原因: %d %s", code, out)
	}
	// 一条都没走到写盘：config 不应存在
	if _, err := os.Stat(filepath.Join(home, "config.yaml")); !os.IsNotExist(err) {
		t.Error("参数错误路径不应写出 config")
	}
}

// 自检失败：要求 (1) 明确报错 (2) 说清"实例已写入"，别让 agent 以为要重登录。
func TestLoginProbeFailureStillReportsWritten(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	out, code := runCLIStdin("", "--home", home, "login", "pf", "--plugin", "echo:echo",
		"--probe", "echo.nope")
	if code == 0 {
		t.Fatalf("不存在的自检能力不应成功: %s", out)
	}
	m := parseEnv(t, out)
	if m["ok"] != false {
		t.Fatalf("ok=%v", m["ok"])
	}
	expected, _ := m["error"].(map[string]any)["expected"].(map[string]any)
	if expected["written"] != true || expected["instance"] != "pf" {
		t.Errorf("失败信封必须交代「配置已写」: %v", expected)
	}
	if _, err := os.Stat(filepath.Join(home, "config.yaml")); err != nil {
		t.Errorf("实例应已写入 config: %v", err)
	}
}

// 插件不在时：--no-probe 仍把声明与密钥写下来（登录不该被"没装插件"挡住），
// 但 next 提示缺失要在 warnings 里说出来。
func TestLoginWithoutPluginStillWritesConfig(t *testing.T) {
	home := newTestHome(t)
	out, code := runCLIStdin("", "--home", home, "login", "nopl", "--plugin", "db:file",
		"--set", "dsn=/tmp/x.db", "--no-probe")
	if code != 0 {
		t.Fatalf("--no-probe 时应成功(%d): %s", code, out)
	}
	m := parseEnv(t, out)
	if warns, _ := m["warnings"].([]any); len(warns) == 0 {
		t.Errorf("插件缺失时应给 warning（next 提示拼不出来）: %v", m["warnings"])
	}
	f, err := config.Load(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if f.Instances[0].Config["dsn"] != "/tmp/x.db" {
		t.Errorf("--set 没有落进 instance.config: %+v", f.Instances[0])
	}
}

// spec 派生实例：一条命令把"声明文件 + spec 文件 + 配置"全接上，下一条命令就直接是业务命令。
func TestLoginInstallsCapabilitiesAndAttachesSpec(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")

	caps := `capabilities:
  echo.hi:
    description: 打个招呼
    input:
      properties:
        name: {type: string}
      required: [name]
      type: object
  echo.drop:
    write: true
    input: {properties: {}, type: object}
`
	capsPath := filepath.Join(home, "caps-src.yaml")
	if err := os.WriteFile(capsPath, []byte(caps), 0o600); err != nil {
		t.Fatal(err)
	}
	specPath := filepath.Join(home, "api.yaml")
	if err := os.WriteFile(specPath, []byte("openapi: 3.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, code := runCLIStdin("", "--home", home, "login", "spec1", "--plugin", "echo:echo",
		"--set", "base_url=http://127.0.0.1:1", "--attach", "spec="+specPath,
		"--capabilities", capsPath, "--no-probe")
	if code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	res := loginResultOf(t, out)

	// 声明被拷进 loom 主目录，config 里是相对引用（config 与 caps/ 一起搬）
	if res["capabilities_file"] != "caps/spec1.yaml" {
		t.Errorf("capabilities_file=%v", res["capabilities_file"])
	}
	if _, err := os.Stat(filepath.Join(home, "caps", "spec1.yaml")); err != nil {
		t.Errorf("声明文件没拷进来: %v", err)
	}
	// attach：文件拷进 files/，config 只留拷贝后的路径
	wantSpec := filepath.Join(home, "files", "spec1-spec.yaml")
	if _, err := os.Stat(wantSpec); err != nil {
		t.Fatalf("attach 文件没拷进来: %v", err)
	}
	f, err := config.Load(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	inst := f.Instances[0]
	if inst.CapabilitiesFile != "caps/spec1.yaml" {
		t.Errorf("capabilities_file 必须是实例的同级键: %+v", inst)
	}
	if inst.Config["spec"] != wantSpec {
		t.Errorf("config.spec=%v (want %v)", inst.Config["spec"], wantSpec)
	}
	// 声明确实生效：能力进了命令树
	if _, ok := inst.Capabilities["echo.hi"]; !ok {
		t.Errorf("声明没有被加载: %+v", inst.Capabilities)
	}
	// next 优先给业务命令（读），不给写能力、也不给兜底 http.get
	if next, _ := res["next"].(string); !strings.Contains(next, "hi") || strings.Contains(next, "drop") {
		t.Errorf("next 应指向第一条读业务命令: %q", next)
	}
	if next, _ := res["next"].(string); !strings.Contains(next, "--name <name>") {
		t.Errorf("必填入参应补成占位: %q", next)
	}
}

// --attach 与 --set 争同一个键 → 报错（谁是事实源不能靠猜）。
func TestLoginRejectsAttachSetConflict(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	specPath := filepath.Join(home, "api.yaml")
	_ = os.WriteFile(specPath, []byte("x: 1\n"), 0o600)
	out, code := runCLIStdin("", "--home", home, "login", "c1", "--plugin", "echo:echo",
		"--set", "spec=/tmp/a", "--attach", "spec="+specPath, "--no-probe")
	if code != 2 || !strings.Contains(out, "BAD_ARGUMENT") {
		t.Fatalf("同一键被两处指定应 exit 2: %d %s", code, out)
	}
	// attach 的文件不存在 → 也在写盘前失败
	out, code = runCLIStdin("", "--home", home, "login", "c2", "--plugin", "echo:echo",
		"--attach", "spec=/nonexistent/x.yaml", "--no-probe")
	if code != 2 {
		t.Fatalf("不存在的 attach 文件应 exit 2: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, "config.yaml")); !os.IsNotExist(err) {
		t.Error("失败路径不应写出 config")
	}
}

// 多密钥：stdin 只有一个，第二个起用 --secret-file；两者写进同一个存处（这里是 0600 文件）。
func TestLoginSecretFileForSecondCredential(t *testing.T) {
	home := newTestHome(t)
	installPlugin(t, home, "echo")
	pw := filepath.Join(home, "pw.txt")
	if err := os.WriteFile(pw, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := runCLIStdin("stdin-secret\n", "--home", home, "login", "multi",
		"--plugin", "echo:echo", "--secret", "password",
		"--secret-file", "passphrase="+pw, "--secret-store", "file", "--no-probe")
	if code != 0 {
		t.Fatalf("login 失败(%d): %s", code, out)
	}
	if strings.Contains(out, "file-secret") || strings.Contains(out, "stdin-secret") {
		t.Fatal("信封里出现了密钥明文")
	}
	for name, want := range map[string]string{"multi-password": "stdin-secret", "multi-passphrase": "file-secret"} {
		b, err := os.ReadFile(filepath.Join(home, "secrets", name))
		if err != nil {
			t.Fatalf("%s 没写出来: %v", name, err)
		}
		if string(b) != want {
			t.Errorf("%s = %q (want %q)", name, b, want)
		}
		if st, _ := os.Stat(filepath.Join(home, "secrets", name)); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
			t.Errorf("%s 权限必须是 0600: %o", name, st.Mode().Perm())
		}
	}
	// 参数面：缺 = / 同一个名字给两次 / 文件不存在 → exit 2，不写盘
	for _, tc := range [][]string{
		{"--secret-file", "novalue"},
		{"--secret", "password", "--secret-file", "password=" + pw},
		{"--secret-file", "x=/nonexistent/pw"},
	} {
		h2 := newTestHome(t)
		installPlugin(t, h2, "echo")
		args := append([]string{"--home", h2, "login", "m2", "--plugin", "echo:echo", "--no-probe"}, tc...)
		out, code := runCLIStdin("s\n", args...)
		if code != 2 {
			t.Errorf("%v: exit=%d (want 2): %s", tc, code, out)
		}
		if _, err := os.Stat(filepath.Join(h2, "config.yaml")); !os.IsNotExist(err) {
			t.Errorf("%v: 失败路径不应写 config", tc)
		}
	}
}

// URL 里带明文口令：登录仍成功，但必须警告（这条路径会把口令写进 config 与 shell history）。
// 口令走 --secret 时不该有这条警告——警告本身不能变成噪音。
func TestLoginWarnsPlaintextPasswordInDSN(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		stdin   string
		wantHit bool
	}{
		{"dsn 带口令", []string{"--set", "dsn=postgres://u:p@h:5432/db"}, "", true},
		{"口令走凭据", []string{"--set", "dsn=postgres://u@h:5432/db", "--secret", "password", "--secret-store", "file"}, "p\n", false},
		{"URL 里没有 userinfo", []string{"--set", "url=http://h:8080/api"}, "", false},
	} {
		home := newTestHome(t)
		installPlugin(t, home, "echo")
		args := append([]string{"--home", home, "login", "w1", "--plugin", "echo:echo", "--no-probe"}, tc.args...)
		out, code := runCLIStdin(tc.stdin, args...)
		if code != 0 {
			t.Fatalf("%s: exit=%d: %s", tc.name, code, out)
		}
		hit := strings.Contains(out, "明文口令")
		if hit != tc.wantHit {
			t.Errorf("%s: warning=%v (want %v): %s", tc.name, hit, tc.wantHit, out)
		}
	}
}

// userinfoHasPassword 的边界：URI 看 userinfo，MySQL 的 DSN 看 `@tcp(`/`@unix(` 前缀；
// 端口、没有 scheme 的纯地址、空口令都不算。
func TestUserinfoHasPassword(t *testing.T) {
	for v, want := range map[string]bool{
		"postgres://u:p@h/db":            true,
		"redis://:p@h:6379/0":            true,
		"postgres://u@h/db":              false,
		"postgres://h/db":                false,
		"http://h:8080/api":              false, // 端口不是口令
		"C:/data/app.db":                 false,
		"file:/tmp/x":                    false,
		"mysql://u:@h/db":                false, // 空口令不算
		"loom:loom@tcp(h:3306)/db":       true,  // MySQL 的 DSN 没有 scheme，口令照样是明文
		"loom@tcp(h:3306)/db":            false,
		"loom:loom@unix(/tmp/m.sock)/db": true,
	} {
		if got := userinfoHasPassword(v); got != want {
			t.Errorf("userinfoHasPassword(%q)=%v (want %v)", v, got, want)
		}
	}
}
