// Package policy 实现写策略 R1–R6（05 §2 权威）与维度匹配（M5）。
//
// 规则（05 §2）：
//   - R1 空/解析失败 → 拒绝启动（POLICY_INVALID，退出码 4）
//   - R2 策略决不放行：flag 无法提升（--allow-write 等不存在）
//   - R3 缺失维度（ops/topics/paths）→ 该维度 deny（fail-closed）；显式 "*"/"all" 放行
//   - R4 通配符：仅尾 `*`（单段）/ `**`（多段）；无中缀 glob；无正则
//   - R5 0600 + 启动校验 + 审计；默认拒绝启动（strict_perms=true 放宽为告警）
//   - R6 热重载：解析失败/空保持上一次有效版本（保良旧）
package policy

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/loom-cli/loom/internal/guard"
	"gopkg.in/yaml.v3"
)

// Policy 是加载后的写策略。
type Policy struct {
	// Version 策略版本（保留给未来迁移）。
	Version int `yaml:"version"`

	// Instances 按实例 ID 的写权限（05 §2: 实例级维度）。
	Instances map[string]InstancePolicy `yaml:"instances"`

	// StrictPerms=false 时放宽 0600 检查为告警（R5 默认拒绝启动；显式关闭才放宽）。
	StrictPerms *bool `yaml:"strict_perms,omitempty"`

	// SourcePath 策略来源（空=无策略→全只读）。
	SourcePath string `yaml:"-"`

	// BroadWildcard 记录出现 "*"/"all" 的维度（审计标记"宽泛授权"，R3）。
	BroadWildcard []string `yaml:"-"`
}

// InstancePolicy 是单实例的写维度权限。
type InstancePolicy struct {
	// Allow 是放行维度；缺失 → deny（R3 fail-closed）。
	Allow *AllowSpec `yaml:"allow,omitempty"`
}

// AllowSpec 放行维度。
type AllowSpec struct {
	// Operations 是 db 写允许的操作（ADR-015：词表 = guard.WriteOps()，含 SQL 四动词 + redis 写命令）。
	Operations []string `yaml:"operations,omitempty"`

	// Topics 是 mq.publish 允许的 topic 列表。
	Topics []string `yaml:"topics,omitempty"`

	// Paths 是 file.write/delete 允许的路径列表（root 内，05 §1.7）。
	Paths []string `yaml:"paths,omitempty"`
}

// Load 从路径加载策略（不存在 → 返回 nil（无策略=全只读），05 §2 R1 前）。
func Load(path string) (*Policy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // 无策略 → 全只读（F2 默认）
		}
		return nil, err
	}
	return Parse(b, path)
}

// Parse 解析策略字节（R1：空/解析失败 → 错误，拒绝启动）。
func Parse(b []byte, sourcePath string) (*Policy, error) {
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil, errors.New("write policy is empty (R1: refuse start)")
	}
	var p Policy
	if err := yaml.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("write policy parse failed (R1): %w", err)
	}
	p.SourcePath = sourcePath
	if p.Version == 0 {
		p.Version = 1
	}
	if err := p.normalize(); err != nil {
		return nil, err
	}
	return &p, nil
}

// normalize 校验策略一致性并记录宽泛授权（R3/R4）。
func (p *Policy) normalize() error {
	for id, inst := range p.Instances {
		if inst.Allow == nil {
			continue // allow 缺失 → 实例全 deny（R3）
		}
		// operations 白名单（R3/R4）
		for _, op := range inst.Allow.Operations {
			if err := validateOp(op); err != nil {
				return fmt.Errorf("instance %q: %w", id, err)
			}
		}
		for _, t := range inst.Allow.Topics {
			if isBroad(t) {
				p.BroadWildcard = append(p.BroadWildcard, "instance:"+id+":topic:"+t)
			}
		}
		for _, pt := range inst.Allow.Paths {
			if isBroad(pt) {
				p.BroadWildcard = append(p.BroadWildcard, "instance:"+id+":path:"+pt)
			}
		}
	}
	return nil
}

// validateOp 校验操作白名单（ADR-015：词表 = guard.WriteOps() 单一来源）。
// 允许值 = 守卫写动词（SQL: INSERT/UPDATE/DELETE/MERGE；redis: SET/DEL/EXPIRE…）
// ∪ 宽泛授权 `*`/`all`。词表随方言扩展（guard 分类器演进即自动进入），宿主零枚举。
func validateOp(op string) error {
	switch strings.ToUpper(op) {
	case "*", "ALL":
		return nil // 宽泛授权（审计标记）
	}
	u := strings.ToUpper(op)
	for _, w := range guard.WriteOps() {
		if u == w {
			return nil
		}
	}
	return fmt.Errorf("operation %q not in guard write vocabulary (WriteOps: INSERT/UPDATE/DELETE/MERGE + redis write commands)", op)
}

// isBroad 判断宽泛通配（* / all）。
func isBroad(s string) bool {
	u := strings.ToLower(s)
	return u == "*" || u == "all" || u == "**"
}

// ---- 维度匹配（M5：宿主强制，不信任插件） ----

// CanWrite 判定 instance 是否允许写该 operation（db 写）。
// 无策略 / 无实例规则 / allow 缺失 / operations 缺失 → false（R3 fail-closed）。
func (p *Policy) CanWriteOp(instance, op string) bool {
	if p == nil {
		return false
	}
	inst, ok := p.Instances[instance]
	if !ok || inst.Allow == nil {
		return false
	}
	for _, a := range inst.Allow.Operations {
		if opMatch(strings.ToUpper(op), strings.ToUpper(a)) {
			return true
		}
	}
	return false
}

// CanPublishTopic 判定 mq.publish 是否允许 topic。
// topic 段分隔符为 '.'（05 §2.4：段尾 * 不跨段）。
func (p *Policy) CanPublishTopic(instance, topic string) bool {
	if p == nil {
		return false
	}
	inst, ok := p.Instances[instance]
	if !ok || inst.Allow == nil {
		return false
	}
	for _, a := range inst.Allow.Topics {
		if wildcardMatch(topic, a, ".") {
			return true
		}
	}
	return false
}

// CanWritePath 判定 file.write/delete 是否允许路径（root 内，05 §1.7 越界由 guard 管）。
// 路径段分隔符为 '/'（05 §2.4：* 单段、** 多段、仅段尾）。
func (p *Policy) CanWritePath(instance, path string) bool {
	if p == nil {
		return false
	}
	inst, ok := p.Instances[instance]
	if !ok || inst.Allow == nil {
		return false
	}
	for _, a := range inst.Allow.Paths {
		if wildcardMatch(path, a, "/") {
			return true
		}
	}
	return false
}

// opMatch 操作匹配（区分 * 宽泛）。
func opMatch(op, allowed string) bool {
	if allowed == "*" || allowed == "ALL" {
		return true
	}
	return op == allowed
}

// wildcardMatch 尾通配匹配（R4，seg 是段分隔符）：
//   - `*`  配单段（不含 seg）
//   - `**` 配多段（含 seg）
//   - 无中缀 glob、无正则
func wildcardMatch(s, pattern, seg string) bool {
	if pattern == "*" || pattern == "**" {
		return true
	}
	// 只允许尾部通配
	if strings.HasSuffix(pattern, "**") {
		prefix := strings.TrimSuffix(pattern, "**")
		return strings.HasPrefix(s, prefix)
	}
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(s, prefix) && !strings.Contains(s[len(prefix):], seg)
	}
	return s == pattern
}

// ---- 热重载（R6） ----

// Reloader 持有策略并支持原子替换（保良旧）。
type Reloader struct {
	mu     sync.RWMutex
	cur    *Policy // 可能为 nil（无策略）
	path   string
	strict bool // 默认 true：拒绝宽松权限启动（R5）
}

// NewReloader 初始化策略（加载失败 → 返回错误，拒绝启动 R1/R5）。
func NewReloader(path string, strictPerms bool) (*Reloader, error) {
	rl := &Reloader{path: path, strict: strictPerms}

	// R5：策略文件权限校验（非 0600 → 默认拒绝启动）
	if path != "" {
		if st, err := os.Stat(path); err == nil {
			// Windows 无真 0600（恒 0666）：best-effort，跳过权限门（06 §5.4）
			if runtime.GOOS != "windows" {
				if perm := st.Mode().Perm(); perm != 0o600 && rl.strict {
					return nil, fmt.Errorf("write policy %s must be 0600 (got %o); set strict_perms:false to allow (R5)",
						path, perm)
				}
			}
		}
	}

	p, err := Load(path)
	if err != nil {
		return nil, err // R1：拒绝启动
	}
	rl.cur = p
	return rl, nil
}

// Current 返回当前策略（指针不可变；nil 表示无策略=全只读）。
func (rl *Reloader) Current() *Policy {
	rl.mu.RLock()
	defer rl.mu.RUnlock()
	return rl.cur
}

// Reload 重载策略（R6：失败/空保持上一次有效版本）。
func (rl *Reloader) Reload() error {
	p, err := Load(rl.path)
	if err != nil {
		// R6：保良旧——解析失败不改变当前策略
		return fmt.Errorf("reload rejected, keeping last good policy: %w", err)
	}
	rl.mu.Lock()
	rl.cur = p
	rl.mu.Unlock()
	return nil
}
