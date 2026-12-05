package types

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestCtxCode 钉住 ADR-079 的唯一判定：活着 → 空串（调用方自己决定是"窗口用完"
// 还是"没跑完"）、到期 → TIMEOUT(6)、取消 → CANCELLED(1)。
//
// 两个方向都写：`context.DeadlineExceeded` 满足 net.Error，任何"先判 net.Error"
// 的分类函数都会把它说成顾不上；`Canceled` 若混进 TIMEOUT，Ctrl-C 就会被
// 谎报成"慢"。
func TestCtxCode(t *testing.T) {
	live := context.Background()
	dl, cancelDL := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer cancelDL()
	canceled, cancel := context.WithCancel(live)
	cancel()

	cases := []struct {
		name string
		ctx  context.Context
		want ErrorCode
	}{
		{"live", live, ""},
		{"nil", nil, ""},
		{"deadline", dl, ErrTimeout},
		{"canceled", canceled, ErrCancelled},
	}
	for _, c := range cases {
		if got := CtxCode(c.ctx); got != c.want {
			t.Errorf("CtxCode(%s) = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestCtxCodeOf 覆盖"错误链里夹着 ctx 结局"的形态：驱动会把 deadline 包进
// net.OpError / 自己的错误类型，判定必须按链看（errors.Is），不能只看顶层。
func TestCtxCodeOf(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want ErrorCode
	}{
		{"nil", nil, ""},
		{"unrelated", errors.New("Error 1146: table doesn't exist"), ""},
		{"deadline", context.DeadlineExceeded, ErrTimeout},
		{"deadline-wrapped", fmt.Errorf("query: %w", context.DeadlineExceeded), ErrTimeout},
		{"canceled", context.Canceled, ErrCancelled},
		{"canceled-wrapped", fmt.Errorf("GET: %w", context.Canceled), ErrCancelled},
	}
	for _, c := range cases {
		if got := CtxCodeOf(c.err); got != c.want {
			t.Errorf("CtxCodeOf(%s) = %q, want %q", c.name, got, c.want)
		}
	}
	// 这条是 ADR-077 的回归点：DeadlineExceeded 也是 net.Error，判定不能
	// 落到"连接失败"那一支。
	if CtxCodeOf(context.DeadlineExceeded) == ErrConnectFailed {
		t.Fatal("DeadlineExceeded 被判成 CONNECT_FAILED —— ADR-077 回归")
	}
}
