// manifest 读取的进程内 + 磁盘缓存（09 §7 #7 延迟优化）。
//
// 为什么需要：manifest 只能靠**执行插件进程的 `validate` 子命令**取得
// （registry.ReadManifest）。一次按能力调用（`loom db query …`）要读 manifest
// 两次——buildCatalog 聚合命令树一次、session.bind 校验能力声明一次——Windows
// 上单次 validate 进程约 80ms，等于每次调用都在为"读一段 JSON"付两次进程启动。
//
// 缓存的是什么：**宿主自己执行 validate 得到的 manifest 原文**，不是插件自报的
// 声明可信度依据。key = 二进制绝对路径 + size + mtime：
//   - 插件升级/重编译 → size 或 mtime 变 → 缓存失效，重新执行 validate；
//   - 缓存不承担完整性职责：spawn 前的 SHA-256 校验（index.json）照旧独立执行
//     （06 §3 / 05 §0 T7），篡改二进制仍会在 VerifySHA256 处被拒。
//
// 磁盘缓存落在 <home>/cache/manifests/<binary>.json（宿主私有派生数据，可随时删除，
// 删除只影响一次调用的延迟，不影响语义）。进程内另有一层 sync.Map：
// 同一进程里 buildCatalog 读到的 manifest 直接被 bind 复用。
package registry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// manifestCacheFile 是磁盘缓存载荷：二进制身份 + manifest 原文。
type manifestCacheFile struct {
	Path     string          `json:"path"`
	Size     int64           `json:"size"`
	MTimesNS int64           `json:"mtime_ns"`
	Manifest json.RawMessage `json:"manifest"`
}

// manifestMemoKey 是进程内缓存键（二进制身份）。
type manifestMemoKey struct {
	path  string
	size  int64
	mtime int64
}

var manifestMemo sync.Map // manifestMemoKey → *Manifest

// ManifestCachePath 返回某插件二进制的磁盘缓存文件路径。
func ManifestCachePath(home, bin string) string {
	return filepath.Join(home, "cache", "manifests", filepath.Base(bin)+".json")
}

// ReadManifestCached 读 manifest，优先走缓存：
//  1. 进程内缓存（同一次调用里 buildCatalog → bind）；
//  2. 磁盘缓存（同 size+mtime 的上一次真实 `validate`）；
//  3. 都没有 → 执行 `validate`（registry.ReadManifest），并把结果写入两层缓存。
//
// 语义与 ReadManifest 一致（manifest 不可解析/不合法即错误），只是不重复付进程启动。
func ReadManifestCached(home, bin string, extraEnv []string) (*Manifest, error) {
	// 身份键必须是**归一化**的绝对路径：同一个二进制会被不同调用点拼成不同写法
	// （buildCatalog 走 registry.Find 得到 `…\plugins\x.exe`，`plugin list` 自己
	// 拼 `pluginDir + "/" + name` 得到 `…\plugins/x.exe`）。若拿原文当键，两种写法
	// 在 Windows 上是同一个文件却是两个键 —— 缓存永远不命中，等于没加缓存
	// （实测：list 仍要为 11 个插件各起一次 validate，约 1.0–1.3s）。
	if abs, aerr := filepath.Abs(bin); aerr == nil {
		bin = filepath.Clean(abs)
	} else {
		bin = filepath.Clean(bin)
	}
	st, err := os.Stat(bin)
	if err != nil {
		return nil, err
	}
	key := manifestMemoKey{path: bin, size: st.Size(), mtime: st.ModTime().UnixNano()}
	if v, ok := manifestMemo.Load(key); ok {
		return v.(*Manifest), nil
	}

	cachePath := ManifestCachePath(home, bin)
	if m := loadManifestDisk(cachePath, key); m != nil {
		manifestMemo.Store(key, m)
		return m, nil
	}

	m, err := ReadManifest(bin, extraEnv)
	if err != nil {
		return nil, err
	}
	manifestMemo.Store(key, m)
	saveManifestDisk(cachePath, key, m)
	return m, nil
}

// loadManifestDisk 读取磁盘缓存；身份不符/损坏 → nil（回落到真实 validate）。
func loadManifestDisk(path string, key manifestMemoKey) *Manifest {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f manifestCacheFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil
	}
	if f.Path != key.path || f.Size != key.size || f.MTimesNS != key.mtime {
		return nil
	}
	var m Manifest
	if err := json.Unmarshal(f.Manifest, &m); err != nil {
		return nil
	}
	if err := m.Validate(); err != nil {
		return nil
	}
	return &m
}

// saveManifestDisk 原子写磁盘缓存（失败静默：缓存是加速，不是正确性前提）。
func saveManifestDisk(path string, key manifestMemoKey, m *Manifest) {
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	payload, err := json.Marshal(manifestCacheFile{
		Path:     key.path,
		Size:     key.size,
		MTimesNS: key.mtime,
		Manifest: raw,
	})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}
