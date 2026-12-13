package audit

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestConcurrentStoresKeepChain 锁死 §7 #17：两个 Store（≈两个 loom 进程）交错追加
// 同一 audit.jsonl。修复前两条记录的 prev_hash 相同，verify 报 "line 2: prev_hash mismatch"。
func TestConcurrentStoresKeepChain(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	a, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	a.Log(EventInvoke, "i1", "p", "db.query", "a1")
	b.Log(EventInvoke, "i1", "p", "db.query", "b1")
	a.Log(EventInvokeResult, "i1", "p", "db.query", "a2")
	b.Log(EventInvokeResult, "i1", "p", "db.query", "b2")

	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	count, bad, verr := st.Verify()
	if verr != nil {
		t.Fatalf("链断了（line %d）: %v", bad, verr)
	}
	if count != 4 {
		t.Fatalf("records = %d, want 4", count)
	}
	if !a.Healthy() || !b.Healthy() {
		t.Fatalf("取到锁的 Store 不应降级: a=%v b=%v", a.Healthy(), b.Healthy())
	}
}

// TestConcurrentManyStoresKeepChain 8 路并发 × 每个 Store 5 条：链必须连续。
// 覆盖"轮询锁会饥饿、OS 级锁不会"这一点——修复前本用例在 8 写者下会断。
func TestConcurrentManyStoresKeepChain(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	const writers, perWriter = 8, 5
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			st, err := New(p)
			if err != nil {
				t.Errorf("New: %v", err)
				return
			}
			for i := 0; i < perWriter; i++ {
				st.Log(EventInvoke, fmt.Sprintf("w%d", w), "p", "db.query", fmt.Sprintf("n%d", i))
			}
		}(w)
	}
	wg.Wait()

	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	count, bad, verr := st.Verify()
	if verr != nil {
		t.Fatalf("并发后链断（line %d）: %v", bad, verr)
	}
	if count != writers*perWriter {
		t.Fatalf("records = %d, want %d", count, writers*perWriter)
	}
}

// TestLockIsExclusive 锁原语本身的互斥性（不依赖"恰好没撞上"）：8 个句柄同时抢锁，
// 任何时刻持锁者必须唯一。顺带锁死 Windows 上的一个坑——LockFileEx 要求句柄带
// 读权限，只用 O_WRONLY 打开会 Access denied，所以 lockedAppend 用 O_RDWR|O_APPEND。
func TestLockIsExclusive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	var holders, maxHolders int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			defer f.Close()
			unlock, err := lockExclusive(f, 5*time.Second)
			if err != nil {
				t.Errorf("lock: %v", err)
				return
			}
			n := atomic.AddInt32(&holders, 1)
			if n > 1 {
				atomic.StoreInt32(&maxHolders, n)
			}
			time.Sleep(3 * time.Millisecond)
			atomic.AddInt32(&holders, -1)
			unlock()
		}()
	}
	wg.Wait()
	if maxHolders > 1 {
		t.Fatalf("锁不互斥：%d 个句柄同时持锁", maxHolders)
	}
}
