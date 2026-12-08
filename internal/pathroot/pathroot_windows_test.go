//go:build windows

package pathroot

import (
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// TestCaseInsensitivePrefix Windows 的文件系统不区分大小写：`C:/Data` 与 `c:/data`
// 是同一个位置，`/a/b` 与 `/A/B` 必须判为父子关系（否则合法路径会被误报越界）。
func TestCaseInsensitivePrefix(t *testing.T) {
	root := "C:/Data"
	if _, err := Within(root, "C:/DATA/sub/x.txt"); err != nil {
		t.Fatalf("Windows 大小写不敏感，内部路径不应被拒: %v", err)
	}
	if got, err := Within("C:/Data", `C:\DATA\sub\x.txt`); err != nil || got != "C:/DATA/sub/x.txt" {
		t.Fatalf("got %q err %v", got, err)
	}
	// 越界仍然要判越界（大小写折叠不能把边界判没）
	if _, err := Within("C:/Data", "C:/Data2/x.txt"); err == nil {
		t.Fatal("C:/Data2 不是 C:/Data 的子路径")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrPathViolation {
		t.Fatalf("code=%v (want PATH_VIOLATION)", err)
	}
}
