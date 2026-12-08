// Package pathroot 把文件类能力的路径约束到 instance 声明的 root 内。
//
// 这是 instance 的**边界描述**（root 是配置字段），不是规则引擎：
// 它只回答"这个路径是否在这个实例的 root 里"，不回答"允不允许写"。
// 写权限由目标系统自身的权限模型决定（SFTP 服务端 chroot/jail 是物理防线）。
//
// 两层判定（ADR-086）：
//  1. **语法层**：与平台无关的 slash 归一化 + 段边界前缀。远端 root（SFTP）只有这一层，
//     因为本机根本看不到那个目录树。
//  2. **真实层**：本地 root 存在时，交给**标准库 `os.Root`** 复核——它按 chroot 语义跟随
//     符号链接、拒绝任何越出 root 的分量，顺带处理 Windows 8.3 短名、大小写不敏感、
//     macOS `/var`→`/private/var` 这类写法差异。这一段以前是自研的
//     "EvalSymlinks + 最近已存在祖先"解析链（§7 #18 曾在这里漏判过一次），现已删除。
package pathroot

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/waylondev/loom/sdk/types"
)

// Within 归一化目标路径并校验其落在 root 内，返回归一化后的路径。
//
// 归一化链：分隔符统一为 `/` → Clean（消解 `.`/`..`）→ 相对路径 join(root)
// → 段边界前缀判定（语法层）→ 本地 root 存在时用 `os.Root` 复核（真实层）。
//
// 关键点：root 既可能是本地目录（`D:/data`），也可能是远端目录（SFTP 的
// `/srv/uploads`）。因此归一化必须与平台无关——用 slash 语义而非 filepath
// 语义（Windows 上 filepath.Abs("/srv/uploads") 会拼成盘符路径，把远端 root
// 判错）。Windows 盘符形式的本地路径单独识别为绝对路径。
//
// 越界 → PATH_VIOLATION(3)；root/path 缺失或格式非法 → BAD_ARGUMENT(2)。
//
// 已知边界：远端符号链接由服务端在 open 时解析，宿主本地复核对其无效——
// 本校验只保证语法层不越界，远端安全依赖服务端 jail。
func Within(root, p string) (string, error) {
	if root == "" {
		return "", types.E(types.ErrBadArgument, "instance 未配置 root（file 能力要求 root）")
	}
	if strings.TrimSpace(p) == "" {
		return "", types.E(types.ErrBadArgument, "path 不能为空")
	}

	rootNorm := normalizeSlash(root)
	target := normalizeSlash(p)
	if !isAbs(target) {
		target = path.Join(rootNorm, target)
	}
	target = path.Clean(target)

	// 语法层：段边界前缀（`/a/bc` 不算 `/a/b` 的子路径）。远端 root 到此为止。
	if !hasPrefixPath(rootNorm, target) {
		return "", types.E(types.ErrPathViolation,
			"path 越界（root="+rootNorm+" target="+target+"）")
	}

	// 真实层：本地 root 存在时由 os.Root 判定（符号链接 / 大小写 / 短名都交给 OS）。
	if err := verifyLocal(rootNorm, target); err != nil {
		return "", err
	}
	return target, nil
}

// verifyLocal 用标准库 `os.Root` 复核一段 root 内的路径。
//
// 规则（全部来自 os.Root 自己的语义，宿主不重实现路径解析）：
//   - 解析成功 → 在 root 内；
//   - `fs.ErrNotExist` → 在 root 内（写新文件的常态：目标尚不存在，os.Root 已经逐段解析完毕）；
//   - `fs.ErrPermission` → 不在本函数职责内（交给目标系统，与旧行为一致）；
//   - 其余（含 os.Root 的 "path escapes from parent"、符号链接环、非法名字）→ 一律
//     PATH_VIOLATION：边界校验在不确定时**拒绝**（fail-closed）。
//
// 远端 root（本机不存在）→ 直接放行：语法层已经判过，真实安全由服务端 jail 负责。
func verifyLocal(rootNorm, target string) error {
	rt, err := os.OpenRoot(filepath.FromSlash(rootNorm))
	if err != nil {
		return nil // 本机不存在这个 root = 远端路径
	}
	defer func() { _ = rt.Close() }()

	rel := strings.TrimPrefix(target, rootNorm)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return nil // 目标就是 root 本身
	}

	_, err = rt.Lstat(filepath.FromSlash(rel))
	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
		return nil
	}
	return types.E(types.ErrPathViolation,
		"path 越界（root="+rootNorm+" target="+target+"；"+err.Error()+"）")
}

// normalizeSlash 统一分隔符并 Clean（保留尾部无分隔）。
func normalizeSlash(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return "/"
	}
	return path.Clean(p)
}

// isAbs 判定路径是否是绝对路径：`/x`（POSIX/远端）或 Windows 盘符 `C:/x`。
func isAbs(p string) bool {
	if strings.HasPrefix(p, "/") {
		return true
	}
	if len(p) >= 2 && p[1] == ':' && isLetter(p[0]) {
		return true
	}
	return false
}

// isLetter 判断 ASCII 字母（盘符）。
func isLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// hasPrefixPath 段边界感知的前缀判定（`/a/bc` 不算 `/a/b` 的子路径）。
//
// 大小写折叠**只**在 Windows 发生：它的文件系统不区分大小写，`runneradmin` 与
// `RUNNER~1`、`C:/Data` 与 `c:/data` 是同一个位置。
// POSIX（Linux/macOS 命令行参数）与远端 SFTP 必须逐字节比较——否则 root=`/srv/a`
// 会放行 `/srv/A/x`，而后者在大小写敏感的文件系统上是 root 之外的另一个目录。
// 旧实现无条件 ToLower，在 POSIX 上把边界放宽了一格。
func hasPrefixPath(root, p string) bool {
	r, q := root, p
	if runtime.GOOS == "windows" {
		r, q = strings.ToLower(r), strings.ToLower(q)
	}
	if q == r {
		return true
	}
	if !strings.HasPrefix(q, r) {
		return false
	}
	if strings.HasSuffix(r, "/") {
		return true
	}
	return q[len(r)] == '/'
}
