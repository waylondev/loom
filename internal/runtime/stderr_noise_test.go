package runtime

import (
	"bytes"
	"strings"
	"testing"
)

// TestNoiseWriterHostBackstop 守住 ADR-087 的宿主侧兜底：
// 老插件（未内置过滤）的 RPC 关闭噪音也必须在宿主这里被吃掉。
func TestNoiseWriterHostBackstop(t *testing.T) {
	var buf bytes.Buffer
	w := noiseWriter{w: &buf}

	if _, err := w.Write([]byte("2026/12/09 plugin: plugin server: accept unix /tmp/x: use of closed network connection\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("应丢弃插件生命周期噪音，实际 %q", buf.String())
	}

	if _, err := w.Write([]byte("plugin backfill: 42 rows\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if !strings.Contains(buf.String(), "42 rows") {
		t.Fatalf("插件作者日志应透传，实际 %q", buf.String())
	}
}
