package types

import (
	"context"
	"errors"
)

// ---- ctx 的三种结局只有一个判定（ADR-079） ----
//
// 为什么这份判定必须只有一处：
//
//	`context.DeadlineExceeded` 实现了 net.Error（`Timeout() == true`），所以任何
//	"先判 net.Error → 连不上"的分类函数都会把**我方时钟到了**说成 CONNECT_FAILED(5)
//	（ADR-077 就是这个 bug）；反过来，把 ctx.Canceled 一起当 TIMEOUT 又会把 Ctrl-C
//	说成超时，让 agent 以为"慢"而不是"被人打断"（ADR-078 的同族问题）。
//
// 这是同一份事实——ctx 只有三种结局：活着 / 到期 / 取消。它在六个插件、十余处
// 落点上各写一遍必然漂移，所以判定放在共享面；**文案留在现场**：哪个操作没跑完、
// 缺了哪一批，只有调用方说得清（I4 不写"failed to"式空话）。
//
// 宿主侧另有一份 cancelCode（sdk/client）：那是"软取消宽限期结束后给 agent 的
// 结论"，走的是宿主自己的时钟，不是插件观察到的 ctx——两者不重复，见 ADR-079。

// CtxCode 返回 ctx 的结局对应的错误码；ctx 仍活着（或为 nil）返回空串。
func CtxCode(ctx context.Context) ErrorCode {
	if ctx == nil {
		return ""
	}
	return CtxCodeOf(ctx.Err())
}

// CtxCodeOf 返回 err 链里 ctx 结局对应的错误码；与 ctx 结局无关时返回空串。
//
// 用在"手里的错误可能来自 ctx，也可能是目标系统的报错"的分类入口：
// 先问它，非空就照它的码返回；空串再交给驱动类型 / net.Error 那套判断。
func CtxCodeOf(err error) ErrorCode {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout
	case errors.Is(err, context.Canceled):
		return ErrCancelled
	}
	return ""
}
