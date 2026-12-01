package audit

import (
	"errors"
	"os"
	"path/filepath"
)

// Writable 探测审计路径能否追加：只做"创建目录 + 打开/创建 + 关闭"，
// **不写任何记录**（不会在哈希链里留下一条假事件），用于 doctor 的
// "审计降级可观测"检查（05 §4 / 09 §8.44）。
//
// 为什么不用 New：New 只做目录创建、符号链接校验与链尾读取，
// 审计文件路径被占成**目录**时它照样返回成功（tailHash 读目录得到空），
// 因此不能代表"可写"。
func Writable(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// 与 New 同一条安全口径：审计文件不得是符号链接（05 §4.2）。
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("audit file must not be a symlink")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}
