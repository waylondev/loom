package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

// 文件写入：新建 0600、覆盖旧值、不带尾随换行。
func TestWriteFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets", "a-b")
	src, err := Parse("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(src, "s3cr3t"); err != nil {
		t.Fatalf("write: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// Windows 的 chmod 只映射到只读位，Mode().Perm() 恒 0666/0777：权限断言只在 POSIX 上成立
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("权限必须是 0600，得到 %o", st.Mode().Perm())
	}
	if b, _ := os.ReadFile(path); string(b) != "s3cr3t" {
		t.Errorf("内容 = %q", b)
	}
	// 父目录按 0700 建（凭据文件不该被同机其他用户列目录）
	if d, _ := os.Stat(filepath.Dir(path)); runtime.GOOS != "windows" && d.Mode().Perm() != 0o700 {
		t.Errorf("父目录权限 = %o", d.Mode().Perm())
	}

	// 覆盖：值换掉、仍是 0600、不残留临时文件
	if err := Write(src, "next"); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if v, err := Resolve(src); err != nil || v != "next" {
		t.Errorf("resolve after rewrite = %q, %v", v, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("目录里应只有目标文件（无临时残骸）: %v", entries)
	}
}

// 空的/多行的值不是凭据（拒绝，且不留下半个文件）。
func TestWriteRejectsBadValues(t *testing.T) {
	dir := t.TempDir()
	src, _ := Parse("file:" + filepath.Join(dir, "x"))
	for _, v := range []string{"", "a\nb", "a\rb"} {
		if err := Write(src, v); err == nil {
			t.Errorf("值 %q 应被拒绝", v)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "x")); !os.IsNotExist(err) {
		t.Error("被拒绝的写入不应落盘")
	}
}

// 符号链接目标：拒绝（否则等于往 link 指向的任何地方写密）。
func TestWriteRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("orig"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	src, _ := Parse("file:" + link)
	err := Write(src, "evil")
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink 目标必须拒绝，得到 %v", err)
	}
	if b, _ := os.ReadFile(target); string(b) != "orig" {
		t.Error("link 指向的文件被改了")
	}
}

// env: 是运行环境给的，不是本命令能写的（写它 = 改别人的环境）。
func TestWriteRejectsEnv(t *testing.T) {
	src, _ := Parse("env:LOOM_TEST_TOKEN")
	if err := Write(src, "v"); err == nil {
		t.Fatal("env: 不应可写")
	}
}

// keyring：用注入的读写函数验语义（CI 的 Linux runner 没有 Secret Service）。
func TestWriteKeyringUsesServiceName(t *testing.T) {
	store := map[string]string{}
	oldGet, oldSet := keyringGet, keyringSet
	keyringGet = func(service, user string) (string, error) {
		if v, ok := store[service+"/"+user]; ok {
			return v, nil
		}
		return "", keyring.ErrNotFound
	}
	keyringSet = func(service, user, secret string) error {
		store[service+"/"+user] = secret
		return nil
	}
	t.Cleanup(func() { keyringGet, keyringSet = oldGet, oldSet })

	src, _ := Parse("keyring:pg-password")
	if err := Write(src, "pw"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if store["loom/pg-password"] != "pw" {
		t.Errorf("服务名必须是 loom: %v", store)
	}
	if v, err := Resolve(src); err != nil || v != "pw" {
		t.Errorf("resolve = %q, %v", v, err)
	}

	// 写失败必须带上面向人的解释（无桌面会话时改用 file:）
	keyringSet = func(service, user, secret string) error { return errors.New("no dbus") }
	err := Write(src, "pw2")
	if err == nil || !strings.Contains(err.Error(), "file:") {
		t.Errorf("写失败时应提示改用 file:，得到 %v", err)
	}
}
