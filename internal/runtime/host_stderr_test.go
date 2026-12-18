package runtime

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// TestStderrFilterDropsYamuxNoise：只丢那一条，其余原样、按序。
func TestStderrFilterDropsYamuxNoise(t *testing.T) {
	f := &stderrFilter{}
	in := "loom: 起插件 http\n" +
		"2026/12/18 21:07:01 yamux: Failed to write header: io: read/write on closed pipe\n" +
		"loom: 实例 pets 未配置\n"
	got := string(f.feed([]byte(in)))
	want := "loom: 起插件 http\nloom: 实例 pets 未配置\n"
	if got != want {
		t.Fatalf("过滤结果不对\n got=%q\nwant=%q", got, want)
	}
}

// TestStderrFilterSplitLine：特征串被 Write 边界切开时不能漏判——
// 否则 yamux 那条会以两半形式漏出去（一半还是半句，比整行更糟）。
func TestStderrFilterSplitLine(t *testing.T) {
	f := &stderrFilter{}
	var out bytes.Buffer
	for _, chunk := range []string{"2026/12/18 yamux: Failed to wr", "ite header: boom\n", "ok\n"} {
		out.Write(f.feed([]byte(chunk)))
	}
	if strings.Contains(out.String(), "yamux") {
		t.Fatalf("跨块的噪音行必须整行丢弃，实际 %q", out.String())
	}
	if out.String() != "ok\n" {
		t.Fatalf("非噪音行应原样转发，实际 %q", out.String())
	}
}

// TestStderrFilterPartialFlush：不带到换行的尾巴留在缓冲里，flush 时交出。
func TestStderrFilterPartialFlush(t *testing.T) {
	f := &stderrFilter{}
	if got := f.feed([]byte("loom: 半行")); len(got) != 0 {
		t.Fatalf("未完成的半行不该立刻转发，实际 %q", got)
	}
	if got := string(f.flush()); got != "loom: 半行" {
		t.Fatalf("flush 应交出尾巴，实际 %q", got)
	}
	if got := f.flush(); got != nil {
		t.Fatalf("重复 flush 应为空，实际 %q", got)
	}
}

// TestStderrFilterHugeLineNoNewline：写者永不换行时不能无限吃内存。
func TestStderrFilterHugeLineNoNewline(t *testing.T) {
	f := &stderrFilter{}
	chunk := bytes.Repeat([]byte("x"), 100<<10)
	var total int
	for i := 0; i < 4; i++ {
		total += len(f.feed(chunk))
	}
	if total == 0 {
		t.Fatal("超过上限的尾巴必须被交出，否则会一直攒在内存里")
	}
}

// TestStderrPipedIntoFilter：init 之后 os.Stderr 是管道写端，写进去的噪音到不了真实 stderr。
// 这里只验"装上了"（管道未导出），内容过滤由上面三条纯函数用例覆盖，
// 真跑会与 `go test` 自己的输出捕获打架。
func TestStderrPipedIntoFilter(t *testing.T) {
	if os.Stderr == nil {
		t.Fatal("os.Stderr 不该为 nil")
	}
	// 写一行，必须既不 panic 也不阻塞（管道有人读）。
	if _, err := os.Stderr.WriteString("loom: selfcheck\n"); err != nil {
		t.Fatalf("写 os.Stderr 失败：%v", err)
	}
}

// TestFlushMarkerInsideLine：前一个写者没打换行时，标记会落在同一行里。
// 第一版按"行首"匹配，标记原样漏到真实 stderr（并让 Flush 白等两次 2s）——这条用例锁住它。
func TestFlushMarkerInsideLine(t *testing.T) {
	f := &stderrFilter{}
	got := f.feed([]byte("C: no newline" + flushPrefix + "123__\n"))
	if strings.Contains(string(got), flushPrefix) {
		t.Fatalf("标记不能出现在转发内容里，实际 %q", got)
	}
	if !strings.HasPrefix(string(got), "C: no newline") {
		t.Fatalf("标记左侧的内容必须保留，实际 %q", got)
	}
}
