package audit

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
