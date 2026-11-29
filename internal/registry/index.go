// index.json 登记表：已安装插件的 SHA-256（06 §3 权威）。
//
// `loom plugin install` 维护；宿主 spawn 前校验（05 §0 T7 / 06 §3：
// 篡改二进制 → 拒绝拉起）。哈希只做**完整性**（防意外/静默篡改），
// 不提供来源真实性（不是签名）——恶意插件与宿主同权限时仍可改 index 与
// 二进制，这属于 05 §0 明确"不假设能防住"的范畴。
package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Index 是 index.json 的顶层结构（键为 "kind:driver"，值为条目）。
type Index struct {
	// Plugins 映射 "kind:driver" → IndexEntry。用 map 而非数组：
	// 安装/卸载即插即删，避免同插件重复条目。
	Plugins map[string]IndexEntry `json:"plugins"`
}

// IndexEntry 是单个已安装插件的登记项（06 §3）。
type IndexEntry struct {
	Kind       string `json:"kind"`
	Driver     string `json:"driver"`
	Binary     string `json:"binary"` // 插件二进制名（loom-plugin-<kind>-<driver>[.exe]）
	Version    string `json:"version"`
	SDKVersion string `json:"sdk_version"`
	// SHA256 是安装时二进制的 SHA-256（hex 小写）；spawn 前与磁盘二进制比对。
	SHA256 string `json:"sha256"`
	// InstalledAt 是安装时间（RFC3339 UTC，06 §1 时区）。
	InstalledAt string `json:"installed_at"`
}

// Ref 返回该条目的 "kind:driver" 引用键。
func (e IndexEntry) Ref() string { return e.Kind + ":" + e.Driver }

// LoadIndex 读 index.json；文件不存在返回空 Index（非错误，供首次 install 使用）。
func LoadIndex(path string) (*Index, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Index{Plugins: map[string]IndexEntry{}}, nil
		}
		return nil, err
	}
	var idx Index
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("parse index %s: %w", path, err)
	}
	if idx.Plugins == nil {
		idx.Plugins = map[string]IndexEntry{}
	}
	return &idx, nil
}

// SaveIndex 原子写 index.json（先写临时文件再 rename，避免半写）。
func SaveIndex(path string, idx *Index) error {
	if idx.Plugins == nil {
		idx.Plugins = map[string]IndexEntry{}
	}
	b, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// SHA256File 计算文件内容的 SHA-256（hex 小写）。
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifySHA256 校验磁盘二进制哈希 == 登记值。不匹配返回 error。
func VerifySHA256(binPath, expected string) error {
	if expected == "" {
		// 未登记哈希（旧条目/手工放置）→ 不校验，向后兼容。
		return nil
	}
	got, err := SHA256File(binPath)
	if err != nil {
		return err
	}
	if got != expected {
		return fmt.Errorf("plugin binary %s integrity check failed: sha256 mismatch (index=%s, disk=%s)",
			filepath.Base(binPath), expected, got)
	}
	return nil
}

// nowUTC 返回 RFC3339 UTC 时间戳（06 §1：审计/信封时间戳 UTC）。
func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }
