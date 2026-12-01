//go:build windows

package audit

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockExclusive 对 audit.jsonl 的句柄取排他锁，阻塞到可用（LockFileEx 不带
// FAIL_IMMEDIATELY），返回解锁函数。
//
// 区间选在 **文件末尾之外**（offset 1<<40，长度 1 字节）：
// Windows 的字节区间锁会挡住其它句柄对该区间的读写，锁在真实数据范围内会让
// `audit verify`/`audit export` 在读的时候偶发 sharing violation；锁在远超任何
// 实际文件大小的偏移上，则只有"同样锁这个区间"的写者互斥，读取方不受影响。
func lockExclusive(f *os.File) (unlock func(), err error) {
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	ol.OffsetHigh = 1 << 8 // 偏移 = 1<<40（OffsetHigh 的高位部分代表 2^32 倍数）
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		return nil, err
	}
	return func() {
		var uol windows.Overlapped
		uol.OffsetHigh = 1 << 8
		_ = windows.UnlockFileEx(h, 0, 1, 0, &uol)
	}, nil
}
