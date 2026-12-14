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

// ADR-113：链 valid 只证明"没被改过"，配对数是另一条不变式。
func TestPairingBalancedAndOrphan(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Log(EventInvoke, "a", "p", "db.query", "one"); err != nil {
		t.Fatal(err)
	}
	if err := st.LogOutcome(EventInvokeResult, "p", "echo", "echo", "ok", 10, 0); err != nil {
		t.Fatal(err)
	}
	ps, perr := st.Pairing(time.Time{})
	if perr != nil {
		t.Fatal(perr)
	}
	if ps.Attempt != 1 || ps.Result != 1 || ps.AttemptOnly != 0 || ps.ResultOnly != 0 || !ps.Balanced() {
		t.Fatalf("配对读数错：%+v", ps)
	}

	// 末条 result 没有配对 attempt（ADR-112 跳过留下的孤儿形状）：必须被数出来
	if err := st.LogOutcome(EventInvokeResult, "p", "echo", "echo", "ok", 10, 0); err != nil {
		t.Fatal(err)
	}
	ps, err = st.Pairing(time.Time{})
	if err != nil || ps.ResultOnly != 1 || ps.AttemptOnly != 0 {
		t.Fatalf("孤儿应被识别：%+v err=%v", ps, err)
	}
	// 链仍是 valid —— 配对不是链校验的一部分
	if _, _, verr := st.Verify(); verr != nil {
		t.Fatalf("配对缺口不该让链失效：%v", verr)
	}
}

// 空/不存在的审计文件不该让 doctor 报错。
func TestPairingMissingFileIsZero(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "none.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if ps, err := st.Pairing(time.Time{}); err != nil || ps.Attempt != 0 || ps.Result != 0 || !ps.Balanced() {
		t.Fatalf("空文件读数：%+v err=%v", ps, err)
	}
}

// ADR-114：净差会被历史欠账吃掉，栈式配对必须逐条算，且写/非写两套互不配对。
func TestPairingIsPerRecordNotNetDifference(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	// 历史欠账：三条孤儿 result（旧账 result 多 3）
	for i := 0; i < 3; i++ {
		if err := st.LogOutcome(EventInvokeResult, "p", "echo", "echo", "ok", 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	if ps, _ := st.Pairing(time.Time{}); ps.ResultOnly != 3 || ps.AttemptOnly != 0 {
		t.Fatalf("旧账方向错：%+v", ps)
	}
	// 新欠账：两条 attempt 没有结果。净差会从 3 掉到 1（变小、方向被吃掉）；逐条配对应同时报两侧。
	for i := 0; i < 2; i++ {
		if err := st.Log(EventInvoke, "p", "echo", "echo", "one"); err != nil {
			t.Fatal(err)
		}
	}
	ps, err := st.Pairing(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if ps.AttemptOnly != 2 || ps.ResultOnly != 3 || ps.Balanced() {
		t.Fatalf("两侧缺口必须各自累加：%+v", ps)
	}
}

// 写事件与读事件是两条独立序列：invoke 后面跟一条 write_result 不算配上。
func TestPairingSeparatesWriteAndRead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Log(EventInvoke, "p", "db", "db.query", "one"); err != nil {
		t.Fatal(err)
	}
	if err := st.LogOutcome(EventWriteResult, "p", "db", "db.write", "ok", 1, 0); err != nil {
		t.Fatal(err)
	}
	ps, err := st.Pairing(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if ps.AttemptOnly != 1 || ps.ResultOnly != 1 {
		t.Fatalf("读写不该互相配对：%+v", ps)
	}
}

// since 窗口只统计窗口内的记录：升级后的健康判断不该被历史欠账污染。
func TestPairingSinceWindow(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.LogOutcome(EventInvokeResult, "p", "echo", "echo", "old-orphan", 1, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	cut := time.Now()
	time.Sleep(5 * time.Millisecond)
	if err := st.Log(EventInvoke, "p", "echo", "echo", "one"); err != nil {
		t.Fatal(err)
	}
	if err := st.LogOutcome(EventInvokeResult, "p", "echo", "echo", "ok", 1, 0); err != nil {
		t.Fatal(err)
	}
	full, err := st.Pairing(time.Time{})
	if err != nil || full.ResultOnly != 1 || full.Balanced() {
		t.Fatalf("整份文件应看到历史孤儿：%+v err=%v", full, err)
	}
	recent, err := st.Pairing(cut)
	if err != nil {
		t.Fatal(err)
	}
	if recent.Attempt != 1 || recent.Result != 1 || !recent.Balanced() {
		t.Fatalf("窗口内应完全平衡：%+v", recent)
	}
}

// ADR-115：读写混合并发时，读结果不能去回填写 attempt——两条独立未闭合序列。
func TestPairingInterleavedWriteReadIsBalanced(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	st, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟 10 写 + 10 读并发后的落盘顺序：写 attempt、读 attempt 交错，
	// 结果也交错到达（写结果紧跟读 attempt 之后等）。
	for i := 0; i < 10; i++ {
		if err := st.Log(EventWriteInvoke, "p", "db", "db.write", "w"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		if err := st.Log(EventInvoke, "p", "db", "db.query", "r"); err != nil {
			t.Fatal(err)
		}
	}
	// 读结果先回来（撞在写 attempt 未闭合时）
	for i := 0; i < 10; i++ {
		if err := st.LogOutcome(EventInvokeResult, "p", "db", "db.query", "ok", 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		if err := st.LogOutcome(EventWriteResult, "p", "db", "db.write", "ok", 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	ps, err := st.Pairing(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if ps.Attempt != 20 || ps.Result != 20 || !ps.Balanced() {
		t.Fatalf("读写交错不该产生假缺口：%+v", ps)
	}
}

// ADR-115：还没写过审计 = 空链 valid，不是"链断了"。
func TestVerifyMissingFileIsEmptyChain(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "none.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	count, bad, err := st.Verify()
	if err != nil {
		t.Fatalf("文件不存在不该报错：%v", err)
	}
	if count != 0 || bad != 0 {
		t.Fatalf("空链读数应为 0/0，得到 %d/%d", count, bad)
	}
}
