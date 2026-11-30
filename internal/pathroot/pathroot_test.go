package pathroot

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// TestWithinRemote root 是远端路径（SFTP）时必须按 slash 语义判定，
// 不能被 Windows 的 filepath.Abs 拼成盘符路径。
func TestWithinRemote(t *testing.T) {
	root := "/srv/uploads"
	cases := []struct{ in, want string }{
		{"a.txt", "/srv/uploads/a.txt"},
		{"./sub/b.txt", "/srv/uploads/sub/b.txt"},
		{"sub/../c.txt", "/srv/uploads/c.txt"},
		{"/srv/uploads/d.txt", "/srv/uploads/d.txt"},
	}
	for _, c := range cases {
		got, err := Within(root, c.in)
		if err != nil {
			t.Errorf("Within(%q) unexpected err: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("Within(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestEscapeRejected 各类越界写法 → PATH_VIOLATION(3)。
func TestEscapeRejected(t *testing.T) {
	root := "/srv/uploads"
	bad := []string{
		"../secret", "../../etc/passwd", "sub/../../outside",
		"/etc/passwd", "/srv/uploads2/x",
	}
	for _, p := range bad {
		_, err := Within(root, p)
		if err == nil {
			t.Errorf("%q must be rejected", p)
			continue
		}
		pe, ok := err.(*types.PluginError)
		if !ok || pe.Code != types.ErrPathViolation {
			t.Errorf("%q: code=%v (want PATH_VIOLATION)", p, err)
		}
	}
}

// TestArgErrors 参数错误 → BAD_ARGUMENT(2)，与越界区分。
func TestArgErrors(t *testing.T) {
	if _, err := Within("", "a.txt"); err == nil {
		t.Error("missing root must fail")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Errorf("missing root code=%v (want BAD_ARGUMENT)", err)
	}
	if _, err := Within("/srv", ""); err == nil {
		t.Error("empty path must fail")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Errorf("empty path code=%v (want BAD_ARGUMENT)", err)
	}
}

// TestWithinLocal 本地 root（Windows 盘符）同样受控。
func TestWithinLocal(t *testing.T) {
	dir := t.TempDir()
	root := filepath.ToSlash(dir)
	got, err := Within(root, "a.txt")
	if err != nil {
		t.Fatalf("local join: %v", err)
	}
	if filepath.Base(filepath.FromSlash(got)) != "a.txt" {
		t.Errorf("got %q", got)
	}
	// 本机真实存在的目录做越界校验（符号链接复核路径）
	outside := t.TempDir()
	if _, err := Within(root, filepath.ToSlash(outside)); err == nil {
		t.Error("absolute outside path must be rejected")
	}
}

// FuzzWithin 是路径边界的模糊冒烟（CI 的 fuzz 门禁，见 07 §3）。
//
// 断言两条不变量，而不是某个具体输出：
//  1. **不 panic**——任意输入（含畸形分隔符、空段、盘符、远程路径）都不得崩溃；
//  2. **成功结论必须真在 root 内**——返回 ok 时，结果一定满足段边界前缀（`/a/bc` 不算 `/a/b`）。
//
// 失败路径只允许是 *types.PluginError（PATH_VIOLATION / BAD_ARGUMENT），
// 不允许冒出裸 error——信封的错误码分支依赖这条（03 §3.2）。
func FuzzWithin(f *testing.F) {
	f.Add("/srv/uploads", "a.txt")
	f.Add("/srv/uploads", "../etc/passwd")
	f.Add("/srv/uploads", "/srv/uploads2/x")
	f.Add("C:/root", "sub/../x")
	f.Add("C:/root", "D:/other")
	f.Add("/srv", "//srv//a/./b")
	f.Fuzz(func(t *testing.T, root, p string) {
		if strings.TrimSpace(root) == "" || strings.TrimSpace(p) == "" {
			return // 缺参分支由 TestArgErrors 覆盖
		}
		got, err := Within(root, p)
		if err != nil {
			if _, ok := err.(*types.PluginError); !ok {
				t.Fatalf("Within(%q,%q) 返回非 PluginError: %T %v", root, p, err, err)
			}
			return
		}
		if !hasPrefixPath(normalizeSlash(root), normalizeSlash(got)) {
			t.Fatalf("Within(%q,%q) 判为合法但结果 %q 不在 root 内", root, p, got)
		}
	})
}

// TestSymlinkEscape 本地 root 内的软链指向外部 → 拒绝。
func TestSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建符号链接需管理员权限")
	}
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := Within(dir, filepath.Join(link, "secret.txt")); err == nil {
		t.Error("symlink escaping root must be rejected")
	}
}
