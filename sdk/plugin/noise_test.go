package plugin

import (
	"bytes"
	"strings"
	"testing"
)

// TestNoiseFilterDropsGoPluginLifecycle 守住 ADR-087：
// go-plugin 的 RPC 关闭行必须被丢弃，插件作者自己的日志必须原样保留。
func TestNoiseFilterDropsGoPluginLifecycle(t *testing.T) {
	var buf bytes.Buffer
	f := noiseFilter{w: &buf}

	noisy := `2026/12/09 12:00:00 plugin: plugin server: accept unix /tmp/plugin123: use of closed network connection` + "\n"
	if _, err := f.Write([]byte(noisy)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("插件生命周期噪音必须被丢弃，实际残留 %q", buf.String())
	}

	keep := "2026/12/09 12:00:01 backfill started: 42 rows\n"
	if _, err := f.Write([]byte(keep)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strings.Contains(buf.String(), "backfill started") {
		t.Fatalf("作者日志必须透传，实际 %q", buf.String())
	}

	// 不含 "plugin" 前缀的同类字样不应被误杀（避免过度过滤）。
	buf.Reset()
	app := "app warning: use of closed network connection on fd 3\n"
	if _, err := f.Write([]byte(app)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strings.Contains(buf.String(), "app warning") {
		t.Fatalf("非 go-plugin 的同类措辞不应被丢弃，实际 %q", buf.String())
	}
}
