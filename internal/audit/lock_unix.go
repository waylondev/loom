//go:build !windows

package audit

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// lockExclusive 对 audit.jsonl 的句柄取排他锁，**最多等待 wait**（flock LOCK_NB 轮询），
// 返回解锁函数；超过 wait 返回 ErrLockTimeout，调用方跳过本条记录（ADR-112）。
//
// 为什么要上限：云主机 /home 是网络文件系统（hpvs_fs），实测单次 flock 等待可达
// 1–7 秒；无限期阻塞会把"审计落盘"折算成调用延迟，20 并发时逐级放大到 100 秒以上。
// flock 是 advisory：不加锁的读取方（verify/export/doctor）完全不受影响。
// 进程退出或句柄关闭时内核自动释放，不会留下永久锁。
func lockExclusive(f *os.File, wait time.Duration) (unlock func(), err error) {
	fd := int(f.Fd())
	deadline := time.Now().Add(wait)
	backoff := 5 * time.Millisecond
	for {
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err == nil {
			return func() { _ = unix.Flock(fd, unix.LOCK_UN) }, nil
		} else if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, ErrLockTimeout
		}
		// 指数退避到 25ms 封顶：网络文件系统上密轮询只会加重锁竞争。
		time.Sleep(backoff)
		if backoff < 25*time.Millisecond {
			backoff *= 2
		}
	}
}
