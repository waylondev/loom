package plugin

// Meta 提供插件元数据（ADR-010 / L5）：日志前缀、握手、schema 合成需要 kind/driver。
type Meta struct {
	Kind       string // db | mq | file | echo（echo 仅测试）
	Driver     string // postgres | redis | mock | ...
	Version    string // 插件自身版本（SemVer）
	SDKVersion string // 该插件构建所用的 loom-sdk 版本
}
