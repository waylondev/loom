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

// TestSymlinkParentEscapeNewFile §7 #18：root 内的符号链接指向外部，且目标文件**尚不存在**
// （写路径的常态）。旧实现 EvalSymlinks(整个目标) 必然失败 → 跳过复核 → 放行；
// 实际写入会穿过符号链接落到 root 外。现在按"最近已存在祖先"解析，必须拒绝。
func TestSymlinkParentEscapeNewFile(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	_, err := Within(filepath.ToSlash(dir), "link/new.txt")
	if err == nil {
		t.Fatal("符号链接父目录 + 新文件必须拒绝（否则写入会落到 root 外）")
	}
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrPathViolation {
		t.Fatalf("code=%v (want PATH_VIOLATION)", err)
	}
}

// TestSymlinkInsideAllowed 相对符号链接指向 root 内部（真实子目录）→ 允许。
//
// 返回的是**归一化后的逻辑路径**（不是解析后的真实路径）：插件/服务端在目标系统上解析，
// 宿主不再自己算一遍真实路径（ADR-086 删掉了自研解析链）。
func TestSymlinkInsideAllowed(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("./sub", filepath.Join(dir, "alias")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	got, err := Within(filepath.ToSlash(dir), "alias/new.txt")
	if err != nil {
		t.Fatalf("root 内的相对符号链接不应被拒: %v", err)
	}
	if want := filepath.ToSlash(filepath.Join(dir, "alias", "new.txt")); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// TestAbsoluteSymlinkRejected 绝对符号链接即使指向 root 内部也判越界。
//
// 这是 ADR-086 的**故意收紧**：标准库 os.Root（以及 runc/containerd/pathrs）的立场是
// "root 内不得出现绝对符号链接"——绝对路径表达的是宿主机命名空间，而不是 root 内的位置。
// 旧实现用 EvalSymlinks 能把"指向内部的绝对链接"解析回 root 内并放行，代价是自己实现
// 一整条解析链（含一次真实漏判，§7 #18）；现在宁可让这类路径显式失败。
func TestAbsoluteSymlinkRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建符号链接需管理员权限")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "sub"), filepath.Join(dir, "abs-in")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	_, err := Within(filepath.ToSlash(dir), "abs-in/new.txt")
	if err == nil {
		t.Fatal("绝对符号链接必须判越界（ADR-086）")
	}
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrPathViolation {
		t.Fatalf("code=%v (want PATH_VIOLATION)", err)
	}
}

// TestRemoteRootStaysSyntactic 远端 root（本机不存在）保持纯语法判定：
// 不能因为"本机解析不到"就误判越界，也不能因为"本机有同名目录"而误判合法。
func TestRemoteRootStaysSyntactic(t *testing.T) {
	got, err := Within("/srv/uploads", "sub/new.txt")
	if err != nil {
		t.Fatalf("远端 root 不应报错: %v", err)
	}
	if got != "/srv/uploads/sub/new.txt" {
		t.Fatalf("got %q", got)
	}
}

// TestRootSymlinkAccepted root 自身是符号链接时，内部路径按语法层判定即通过，
// 不因 root 的写法差异误报（真实层由 os.Root 打开实际目录，8.3 短名与 /var 软链天然对齐）。
func TestRootSymlinkAccepted(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "rootlink")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	got, err := Within(filepath.ToSlash(link), "new.txt")
	if err != nil {
		t.Fatalf("root 是软链时, 内部路径不应被拒: %v", err)
	}
	if want := filepath.ToSlash(filepath.Join(link, "new.txt")); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
