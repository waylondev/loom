package cli

import (
	"strings"
	"testing"

	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/sdk/types"
)

// TestAdoptSkip 覆盖 adopt 的三条判据（ADR-051）：身份（文件名 ↔ manifest）、
// sdk 兼容、已登记去重。每条都必须给出**可执行**的理由，而不是"不能采纳"。
func TestAdoptSkip(t *testing.T) {
	m := &registry.Manifest{Kind: "db", Driver: "file", Version: "0.1.0", SDKVersion: types.SDKVersion}
	bin := registry.BinaryName("db", "file")
	same := "aaaa"
	other := "bbbb"

	cases := []struct {
		name string
		base string
		m    *registry.Manifest
		prev *registry.IndexEntry
		sum  string
		want string // 期望理由包含的子串；空串 = 应可采纳
	}{
		{"可采纳", bin, m, nil, same, ""},
		{"文件名与 manifest 不符", registry.BinaryName("echo", "echo"), m, nil, same, "应为 " + bin},
		{"sdk 不兼容", bin, &registry.Manifest{Kind: "db", Driver: "file", SDKVersion: "0.1.0"}, nil, same, "sdk_version 不兼容"},
		{"已登记且一致", bin, m, &registry.IndexEntry{SHA256: same, Version: "0.1.0", SDKVersion: types.SDKVersion}, same, "已登记且哈希一致"},
		{"已登记但哈希不同", bin, m, &registry.IndexEntry{SHA256: other}, same, "已登记但哈希与磁盘不符"},
		{"旧条目空哈希 → 补基线", bin, m, &registry.IndexEntry{}, same, ""},
		// ADR-053：哈希一致但 version/sdk_version 是旧快照 → 允许只刷新登记元数据。
		{"版本漂移 → 刷新", bin, m, &registry.IndexEntry{SHA256: same, Version: "0.9.9", SDKVersion: types.SDKVersion}, same, ""},
		{"sdk 漂移 → 刷新", bin, m, &registry.IndexEntry{SHA256: same, Version: "0.1.0", SDKVersion: "0.1.0"}, same, ""},
	}
	for _, c := range cases {
		got := adoptSkip(c.base, c.m, c.prev, c.sum)
		if c.want == "" {
			if got != "" {
				t.Errorf("%s: 应可采纳，实际拒绝：%s", c.name, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: 理由应含 %q，实际 %q", c.name, c.want, got)
		}
	}
}
