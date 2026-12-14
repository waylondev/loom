// ADR-124：stdout 排空窗口的行为边界。
//
// 这两个用例盯的是「判定前必须等得起一小段在途字节」这件事本身，不依赖平台：
// 竞态（字节到得比 Kill 晚）无法在单测里复现调度顺序，但"晚到的字节仍然被计入"
// 与"没有字节时不许无限等"两条是可判定的。
package runtime

import (
	"strings"
	"testing"
	"time"
)

// 晚到的污染行必须在排空窗口内被记下：drain 之后 EnvelopeOnly() 为 false。
func TestDrainWaitsLateBytes(t *testing.T) {
	m := &pluginStdout{}
	go func() {
		time.Sleep(3 * time.Millisecond) // 模拟 copyStream 的异步投递
		_, _ = m.Write([]byte("NOT-A-JSON-LINE\n"))
	}()

	m.drain(stdoutDrainFirst, stdoutDrainIdle, stdoutDrainMax)

	if m.EnvelopeOnly() {
		t.Fatalf("晚到 3ms 的污染行被漏判：drain 没有等第一字节")
	}
	if !strings.Contains(m.RejectReason(), "NOT-A-JSON-LINE") {
		t.Fatalf("污染原文丢失: %q", m.RejectReason())
	}
}

// 没有任何字节时，drain 只付第一字节窗口，不许退化成整段 max。
func TestDrainBoundedWhenNoBytes(t *testing.T) {
	m := &pluginStdout{}

	start := time.Now()
	m.drain(stdoutDrainFirst, stdoutDrainIdle, stdoutDrainMax)
	elapsed := time.Since(start)

	if elapsed < stdoutDrainFirst {
		t.Fatalf("drain 提前返回（%v < %v）：第一字节窗口被跳过", elapsed, stdoutDrainFirst)
	}
	// 上限给足余量（调度抖动），只要不是等到 max 就算对。
	if elapsed > stdoutDrainFirst+100*time.Millisecond {
		t.Fatalf("无字节时 drain 等过头：%v", elapsed)
	}
	if !m.EnvelopeOnly() {
		t.Fatalf("没有写入却判成污染")
	}
}
