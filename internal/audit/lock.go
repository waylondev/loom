package audit

import (
	"errors"
	"time"
)

// 跨进程追加锁（09 §8.46）。
//
// 一次 loom 调用 = 一个进程，Agent 并发调用时多个进程会同时追加同一 audit.jsonl。
// Store 的 sync.Mutex 只覆盖同进程；跨进程必须靠 OS 级文件锁，否则两个进程各自
// 读到同一个链尾、写出相同 prev_hash，链直接断掉（实测 6 个真进程并发 →
// `audit verify: line 3: prev_hash mismatch`）。
//
// 锁直接加在 **audit.jsonl 自身的句柄** 上（追加时本来就要开这个文件），不另建
// `<path>.lock`：
//   - 少一次"打开新路径"——Windows 上这是毫秒级成本（杀软/句柄审计），一次调用
//     追加 2 条记录，实测另建锁文件会让信封多 14ms；
//   - 不产生句柄常驻问题（Windows 上被打开的文件删不掉，会让测试清理/目录删除失败）。
//
// 锁区间在平台实现里选在"文件末尾之外"（Windows）或整个文件（flock 是 advisory，
// 不影响读取方），读审计文件的一方（`audit verify` / `audit export` / doctor）不会被挡住。
//
// 为什么用 OS 级锁而不是"建锁文件 + O_EXCL 轮询"：轮询锁在高并发下有饥饿——
// 8 个写者实测有 1 个等到超时，超时后若仍追加，链照样断（`line 36: prev_hash
// mismatch`）。OS 级锁由内核排队，无饥饿；进程崩溃时锁由内核释放，不存在
// "陈旧锁需要回收"这回事。
//
// **等待上限（ADR-112）**：锁本身不设"永远等"。网络文件系统（云主机 /home 为
// hpvs_fs）上单次 flock 实测等待 1–7 秒，20 并发时把调用拖成串行、还吃掉
// `--timeout` 预算、伪造出 "plugin handshake timed out"。所以锁最多等
// DefaultLockWait，超时**跳过本条记录**（不写 → 不产生分支，链仍 valid），
// 由调用方在信封 `warnings` 里如实告知。审计是可观测记录，不是授权层：
// 宁可缺一条记录，也不能把宿主变成一条串行队列。
const DefaultLockWait = 3 * time.Second

// ErrLockTimeout 表示在 DefaultLockWait 内没拿到跨进程锁；调用方应跳过本次追加。
var ErrLockTimeout = errors.New("cross-process audit lock not acquired within wait window")
