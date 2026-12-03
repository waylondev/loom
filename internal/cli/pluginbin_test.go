package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

// 插件二进制在测试里的唯一入口。
//
// 之前的做法是每条用例各自 `go build` 一次，为了省时间就加了
// `if runtime.GOOS != "windows" { t.Skip(...) }` —— 那是"只在我机器上跑"，
// 不是平台差异：`internal/cli` 的 22 条端到端用例因此在 Linux/macOS 上从未执行。
// 这里改成**每个模块进程内只构建一次**，用例共享，跨平台就不再是成本问题。
//
// 真正的平台差异仍然有门控（且只该有这些）：+x 权限位（doctor_checks_test）、
// 0600 权限位（audit_export_test）、插件二进制扩展名（pluginBin 一处）。

// firstPartyPlugins 是第一方插件模块 → 二进制 kind-driver 段的唯一对应表
// （与 06 §3 完整性校验、release-package.sh 的命名同一规则：取自 main.go 的
// kind/driver 常量）。新增第一方插件时只在这里补一行，用例不需要知道文件名。
var firstPartyPlugins = map[string]string{
	"db-file":   "db-file",
	"db-redis":  "db-redis",
	"echo":      "echo-echo",
	"file-sftp": "file-sftp",
	"mq-kafka":  "mq-kafka",
}

// pluginBin 返回插件二进制的平台文件名：Windows 带 .exe，其余不带。
func pluginBin(ref string) string {
	if runtime.GOOS == "windows" {
		return "loom-plugin-" + ref + ".exe"
	}
	return "loom-plugin-" + ref
}

var (
	pluginBuildMu   sync.Mutex
	pluginBuildDir  string
	pluginBuildDone = map[string]string{} // 插件模块目录 → 已构建的二进制路径
)

// buildPluginShared 构建一次插件模块，进程内所有用例复用（go build 不便宜）。
func buildPluginShared(t *testing.T, module string) string {
	t.Helper()
	pluginBuildMu.Lock()
	defer pluginBuildMu.Unlock()
	if p, ok := pluginBuildDone[module]; ok {
		return p
	}
	ref, ok := firstPartyPlugins[module]
	if !ok {
		t.Fatalf("未登记的插件模块 %q（补 firstPartyPlugins 对应表）", module)
	}
	if pluginBuildDir == "" {
		dir, err := os.MkdirTemp("", "loom-plugin-build")
		if err != nil {
			t.Fatalf("mkdtemp: %v", err)
		}
		pluginBuildDir = dir
	}
	out := filepath.Join(pluginBuildDir, pluginBin(ref))
	buildPlugin(t, filepath.Join("..", "..", "plugins", module), out)
	pluginBuildDone[module] = out
	return out
}

// installPlugin 把共享构建结果放进 <home>/plugins（宿主按目录发现插件）。
// 优先硬链（同盘零成本、保留可执行位），跨盘则复制并 chmod 0755。
func installPlugin(t *testing.T, home, module string) string {
	t.Helper()
	src := buildPluginShared(t, module)
	dst := filepath.Join(home, "plugins", filepath.Base(src))
	_ = os.Remove(dst)
	if err := os.Link(src, dst); err == nil {
		return dst
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read plugin %s: %v", module, err)
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatalf("install plugin %s: %v", module, err)
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		t.Fatalf("chmod plugin %s: %v", module, err)
	}
	return dst
}

// TestMain 只负责收掉共享构建目录（其余行为与原样一致）。
func TestMain(m *testing.M) {
	code := m.Run()
	if pluginBuildDir != "" {
		_ = os.RemoveAll(pluginBuildDir)
	}
	os.Exit(code)
}
