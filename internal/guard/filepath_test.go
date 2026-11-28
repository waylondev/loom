package guard

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
)

// TestPathWithinRootRemote root 是**远端**路径（SFTP）时必须按 slash 语义判定，
// 不能被 Windows 的 filepath.Abs 拼成盘符路径（05 §1.7 语法层校验）。
func TestPathWithinRootRemote(t *testing.T) {
	root := "/srv/uploads"
	cases := []struct{ in, want string }{
		{"a.txt", "/srv/uploads/a.txt"},
		{"./sub/b.txt", "/srv/uploads/sub/b.txt"},
		{"sub/../c.txt", "/srv/uploads/c.txt"},
		{"/srv/uploads/d.txt", "/srv/uploads/d.txt"},
	}
	for _, c := range cases {
		got, err := PathWithinRoot(root, c.in)
		if err != nil {
			t.Errorf("PathWithinRoot(%q) unexpected err: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("PathWithinRoot(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestPathEscapeRejected 各类越界写法 → PATH_VIOLATION(3)。
func TestPathEscapeRejected(t *testing.T) {
	root := "/srv/uploads"
	bad := []string{
		"../secret", "../../etc/passwd", "sub/../../outside",
		"/etc/passwd", "/srv/uploads2/x",
	}
	for _, p := range bad {
		_, err := PathWithinRoot(root, p)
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

// TestPathArgErrors 参数错误 → BAD_ARGUMENT(2)，与越界区分（08 §4）。
func TestPathArgErrors(t *testing.T) {
	if _, err := PathWithinRoot("", "a.txt"); err == nil {
		t.Error("missing root must fail")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Errorf("missing root code=%v (want BAD_ARGUMENT)", err)
	}
	if _, err := PathWithinRoot("/srv", ""); err == nil {
		t.Error("empty path must fail")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Errorf("empty path code=%v (want BAD_ARGUMENT)", err)
	}
}

// TestPathWithinRootLocal 本地 root（Windows 盘符）同样受控。
func TestPathWithinRootLocal(t *testing.T) {
	dir := t.TempDir()
	root := filepath.ToSlash(dir)
	got, err := PathWithinRoot(root, "a.txt")
	if err != nil {
		t.Fatalf("local join: %v", err)
	}
	if filepath.Base(filepath.FromSlash(got)) != "a.txt" {
		t.Errorf("got %q", got)
	}
	// 本机真实存在的目录做越界校验（符号链接复核路径）
	outside := t.TempDir()
	if _, err := PathWithinRoot(root, filepath.ToSlash(outside)); err == nil {
		t.Error("absolute outside path must be rejected")
	}
}

// TestPolicyPath 策略匹配基准 = root 内相对路径（05 §2.4）。
func TestPolicyPath(t *testing.T) {
	if got := PolicyPath("/srv/uploads", "/srv/uploads/a/b.txt"); got != "/a/b.txt" {
		t.Errorf("PolicyPath=%q", got)
	}
	if got := PolicyPath("/srv/uploads/", "/srv/uploads/x"); got != "/x" {
		t.Errorf("trailing slash root: PolicyPath=%q", got)
	}
}

// TestPathSymlinkEscape 本地 root 内的软链指向外部 → 拒绝（05 §1.7 TOCTOU 说明）。
func TestPathSymlinkEscape(t *testing.T) {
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
	if _, err := PathWithinRoot(dir, filepath.Join(link, "secret.txt")); err == nil {
		t.Error("symlink escaping root must be rejected")
	}
}
