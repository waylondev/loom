package registry

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// touchBinary 在 dir 下造一个同名空文件（Find 只 stat，不读取内容）。
func touchBinary(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestFind_DirHitIgnoresPath 是本轮优化的**行为锚点**：dir 命中时结论必须与
// "PATH 里有什么" 完全无关——把 PATH 指到一个不存在的目录，结果照样成功。
//
// 旧实现会先 `exec.LookPath` 再遍历 candidates；即使 dir 命中，LookPath 的
// 20–30ms 也已白白付掉（09 §8.45）。这条用例不测耗时（耗时靠 §8.45 的 A/B），
// 只锁住"PATH 不参与 dir 命中的判定"。
func TestFind_DirHitIgnoresPath(t *testing.T) {
	dir := t.TempDir()
	want := touchBinary(t, dir, BinaryName("db", "file"))

	t.Setenv("PATH", filepath.Join(dir, "definitely-empty"))
	got, err := Find("db", "file", dir)
	if err != nil {
		t.Fatalf("Find: %v（dir 命中不应受 PATH 影响）", err)
	}
	if got != want {
		t.Fatalf("Find = %q, want %q", got, want)
	}
}

// TestFind_PathFallback dir 未命中仍走 PATH 兜底（06 §3 语义不变）。
func TestFind_PathFallback(t *testing.T) {
	name := BinaryName("db", "file")
	pathDir := t.TempDir()
	pathBin := touchBinary(t, pathDir, name)

	emptyDir := t.TempDir() // dir 里没有该插件
	t.Setenv("PATH", pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	got, err := Find("db", "file", emptyDir)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if got != pathBin {
		t.Fatalf("Find = %q, want PATH 命中 %q", got, pathBin)
	}
}

// TestFind_DirCandidateIsDirectoryLike dir 下同名项是目录 → 不算命中（继续走 PATH/报错）。
func TestFind_SkipsNonBinary(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, BinaryName("db", "file")), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	if _, err := Find("db", "file", dir); err == nil {
		t.Fatal("同名项是目录时不应命中")
	}
}

// TestFind_NotFound 两处都没有 → 报错（PLUGIN_UNAVAILABLE 语义由调用方转换）。
func TestFind_NotFound(t *testing.T) {
	t.Setenv("PATH", "")
	if _, err := Find("db", "nosuchdriver", t.TempDir()); err == nil {
		t.Fatal("want error")
	}
	_ = runtime.GOOS
}
