package audit

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ADR-112：锁等不到就跳过本条记录并返回错误，不能无限期阻塞调用。
func TestLockWaitTimeoutSkipsRecord(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	unlock, err := lockExclusive(f, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock() // 整个用例期间由本句柄持锁

	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	st.LockWait = 60 * time.Millisecond

	start := time.Now()
	lerr := st.Log(EventInvoke, "x", "p", "db.query", "blocked")
	elapsed := time.Since(start)
	if lerr == nil {
		t.Fatalf("持锁期间 Log 应返回错误")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("等待上限失效：%v（应 ≈ LockWait）", elapsed)
	}
	if st.Healthy() {
		t.Fatalf("跳过记录后 Healthy 应为 false")
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Fatalf("跳过时不得写入（否则会产生分支）：size=%d", fi.Size())
	}
}

// 记录被跳过后链仍然连续：下一次拿到锁时 prev_hash 接在真实链尾上，verify 应通过。
func TestSkippedRecordKeepsChainValid(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Log(EventInvoke, "a", "p", "db.query", "one"); err != nil {
		t.Fatal(err)
	}
	// 持锁制造一次跳过
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockExclusive(f, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st.LockWait = 40 * time.Millisecond
	if err := st.Log(EventInvoke, "b", "p", "db.query", "skipped"); err == nil {
		t.Fatalf("应跳过")
	}
	unlock()
	f.Close()
	st.LockWait = 0
	if err := st.Log(EventInvoke, "c", "p", "db.query", "three"); err != nil {
		t.Fatal(err)
	}
	if _, bad, verr := st.Verify(); verr != nil {
		t.Fatalf("跳过不得破坏链：line %d: %v", bad, verr)
	}
}
