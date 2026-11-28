// Package policy 实现写策略 R1–R6（05 §2 权威）与维度匹配（§2.4）。
//
// 规则（05 §2）：
//   - R1 空/解析失败 → 拒绝启动（POLICY_INVALID，退出码 1）
//   - R2 策略决不放行：flag 无法提升（--allow-write 等不存在）
//   - R3 缺失维度（ops/topics/paths）→ 该维度 deny（fail-closed）；显式 "*"/"all" 放行
//   - R4 通配符：仅段尾 `*`（单段）/ `**`（多段）；无中缀 glob；无正则
//   - R5 0600 + 启动校验 + 审计；默认拒绝启动（strict_perms=true 放宽为告警）
//   - R6 热重载：解析失败/空保持上一次有效版本（保良旧）
//
// 文件格式（05 §2 权威）：
//
//	allow:
//	  - service: "db.write"          # 能力名；缺省=所有能力
//	    instance: "prod-pg"          # 可选；缺省=所有实例（审计标记宽泛）
//	    operations: ["INSERT", "UPDATE"]
//	    topics: []
//	    paths: []
//
// 兼容旧写法 `instances: {<id>: {allow: {...}}}`（无 service 维度），解析时
// 归一化为同一 AllowEntry 列表（ADR-019）。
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

	// Allow 是写放行条目（05 §2 / 08 §2 权威；维度匹配见 §2.4）。
	Allow []AllowEntry `yaml:"allow"`

	// Instances 是**旧写法**（instance → allow），仅为向后兼容保留；
	// 解析后归一化进 Allow，运行期不再读取（ADR-019）。
	Instances map[string]InstancePolicy `yaml:"instances,omitempty"`

	// StrictPerms=false 时放宽 0600 检查为告警（R5 默认拒绝启动；显式关闭才放宽）。
	StrictPerms *bool `yaml:"strict_perms,omitempty"`

	// SourcePath 策略来源（空=无策略→全只读）。
	SourcePath string `yaml:"-"`

	// BroadWildcard 记录出现 "*"/"all" 的维度（审计标记"宽泛授权"，R3）。
	BroadWildcard []string `yaml:"-"`
}

// AllowEntry 是单条写放行（08 §2 权威）。
type AllowEntry struct {
	// Service 是能力名（与 loom schema 一致，如 db.write / mq.publish / file.write）。
	// 缺省 = 匹配所有能力（审计标记宽泛）。
	Service string `yaml:"service,omitempty"`

	// Instance 是实例名；缺省 = 所有实例（审计标记宽泛）。
	Instance string `yaml:"instance,omitempty"`

	// Operations 是 db 写允许的操作（ADR-015：词表 = guard.WriteOps()，含 SQL 四动词 + redis 写命令）。
	Operations []string `yaml:"operations,omitempty"`

	// Topics 是 mq.publish 允许的 topic 列表（段尾 * / **）。
	Topics []string `yaml:"topics,omitempty"`

	// Paths 是 file.write/delete 允许的路径列表（root 内相对路径，段尾 * / **）。
	Paths []string `yaml:"paths,omitempty"`
}

// InstancePolicy 是旧写法的单实例维度（仅解析期使用）。
type InstancePolicy struct {
	Allow *AllowSpec `yaml:"allow,omitempty"`
}

// AllowSpec 是旧写法的维度集合。
type AllowSpec struct {
	Operations []string `yaml:"operations,omitempty"`
	Topics     []string `yaml:"topics,omitempty"`
	Paths      []string `yaml:"paths,omitempty"`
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

// normalize 归一化旧写法 + 校验条目一致性并记录宽泛授权（R1/R3/R4）。
func (p *Policy) normalize() error {
	// 旧写法 instances → Allow 条目（无 service 维度 = 匹配所有能力）
	for id, inst := range p.Instances {
		if inst.Allow == nil {
			continue // 旧写法 allow 缺失 → 该实例全 deny（R3），无需派生条目
		}
		p.Allow = append(p.Allow, AllowEntry{
			Instance:   id,
			Operations: inst.Allow.Operations,
			Topics:     inst.Allow.Topics,
			Paths:      inst.Allow.Paths,
		})
	}

	if len(p.Allow) == 0 {
		// 没有任何放行条目 = 全只读（合法且 fail-closed；R3）
		return nil
	}

	for i, e := range p.Allow {
		where := fmt.Sprintf("allow[%d]", i)
		if e.Service != "" && !validServiceName(e.Service) {
			return fmt.Errorf("%s: invalid service %q (want <kind>.<name>，如 db.write)", where, e.Service)
		}
		if e.Service == "" {
			p.BroadWildcard = append(p.BroadWildcard, where+":service:*")
		}
		if e.Instance == "" {
			p.BroadWildcard = append(p.BroadWildcard, where+":instance:*")
		}
		// operations 白名单（R3/R4）
		for _, op := range e.Operations {
			if err := validateOp(op); err != nil {
				return fmt.Errorf("%s: %w", where, err)
			}
			if isBroad(op) {
				p.BroadWildcard = append(p.BroadWildcard, where+":operation:"+op)
			}
		}
		for _, t := range e.Topics {
			if err := validateWildcard(t); err != nil {
				return fmt.Errorf("%s: topics: %w", where, err)
			}
			if isBroad(t) {
				p.BroadWildcard = append(p.BroadWildcard, where+":topic:"+t)
			}
		}
		for _, pt := range e.Paths {
			if err := validateWildcard(pt); err != nil {
				return fmt.Errorf("%s: paths: %w", where, err)
			}
			if isBroad(pt) {
				p.BroadWildcard = append(p.BroadWildcard, where+":path:"+pt)
			}
		}
	}
	return nil
}

// validServiceName 校验能力名格式 `<kind>.<name>`（与 ADR-013 能力名规则同源）。
func validServiceName(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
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

// validateWildcard 校验 R4：只允许段尾 `*` / `**`，任意位置其它 `*` 非法。
func validateWildcard(s string) error {
	if s == "" {
		return errors.New("empty wildcard entry")
	}
	if s == "*" || s == "**" {
		return nil
	}
	// 仅允许**末尾**一段通配：去掉尾部 * / ** 后不得再含 '*'
	trimmed := strings.TrimSuffix(strings.TrimSuffix(s, "**"), "*")
	if strings.Contains(trimmed, "*") {
		return fmt.Errorf("wildcard %q must use '*'/'**' only at the end (R4)", s)
	}
	return nil
}

// isBroad 判断宽泛通配（* / all / **）。
func isBroad(s string) bool {
	u := strings.ToLower(s)
	return u == "*" || u == "all" || u == "**"
}

// ---- 维度匹配（§2.4：宿主强制，不信任插件） ----

// Allows 是 §2.4 的统一判定入口：service + instance + op 三维命中才放行。
// op 为空表示该能力不使用 operations 维度（如 file.write 走 paths）时由调用方
// 选择相应方法，本方法仅用于 operations 维度。
func (p *Policy) Allows(service, instance, op string) bool {
	return p.CanWriteOp(service, instance, op)
}

// entryMatches 判定条目的 service/instance 维度是否命中。
func entryMatches(e AllowEntry, service, instance string) bool {
	if e.Service != "" && e.Service != service {
		return false
	}
	if e.Instance != "" && e.Instance != instance {
		return false
	}
	return true
}

// CanWriteOp 判定 instance 是否允许写该 operation（db 写）。
// 无策略 / 无命中条目 / 维度缺失 → false（R3 fail-closed）。
func (p *Policy) CanWriteOp(service, instance, op string) bool {
	if p == nil {
		return false
	}
	for _, e := range p.Allow {
		if !entryMatches(e, service, instance) {
			continue
		}
		for _, a := range e.Operations {
			if opMatch(strings.ToUpper(op), strings.ToUpper(a)) {
				return true
			}
		}
	}
	return false
}

// CanPublishTopic 判定 mq.publish 是否允许 topic（段分隔符 '.'，§2.4）。
func (p *Policy) CanPublishTopic(service, instance, topic string) bool {
	if p == nil {
		return false
	}
	for _, e := range p.Allow {
		if !entryMatches(e, service, instance) {
			continue
		}
		for _, a := range e.Topics {
			if wildcardMatch(topic, a, ".") {
				return true
			}
		}
	}
	return false
}

// CanWritePath 判定 file.write/delete 是否允许路径（root 内相对路径，§2.4）。
// 路径段分隔符 '/'；`*` 单段、`**` 多段、仅段尾。
func (p *Policy) CanWritePath(service, instance, path string) bool {
	if p == nil {
		return false
	}
	for _, e := range p.Allow {
		if !entryMatches(e, service, instance) {
			continue
		}
		for _, a := range e.Paths {
			if wildcardMatch(path, a, "/") {
				return true
			}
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
