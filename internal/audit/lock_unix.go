//go:build !windows

package audit

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockExclusive 对 audit.jsonl 的句柄取排他锁，阻塞到可用（flock(2)），返回解锁函数。
//
// flock 是 advisory：不加锁的读取方（verify/export/docor）完全不受影响。
// 进程退出或句柄关闭时内核自动释放，不会留下永久锁。
func lockExclusive(f *os.File) (unlock func(), err error) {
	fd := int(f.Fd())
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		return nil, err
	}
	return func() { _ = unix.Flock(fd, unix.LOCK_UN) }, nil
}
