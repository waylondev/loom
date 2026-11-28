// Package types 定义宿主与插件间共享的线协议类型（gob 传输，ADR-007）。
// 这是唯一的类型源：宿主与插件都依赖本模块，禁止各自复制导致漂移。
package types

import (
	"strings"
	"time"
)

// ConnConfig 是宿主传给插件的连接描述符。
// WriteAllowed 是宿主策略的计算结果（ADR-005）：判定过程与输入对插件不可见，
// 插件得到的只有这个布尔结论。默认 false（只读）。
type ConnConfig struct {
	DSN          string            `json:"dsn"`
	Params       map[string]string `json:"params,omitempty"`
	WriteAllowed bool              `json:"write_allowed"` // 宿主策略计算结论；false=只读
	Timeout      time.Duration     `json:"timeout"`
}

// InstanceRequest 是所有 RPC 请求的公共头部（ADR-010）。
// 宿主把 instance 路由键与 deadline 放进请求报文，SDK 服务端据此路由与重建 ctx。
type InstanceRequest struct {
	InstanceID       string `json:"instance_id"`
	DeadlineUnixNano int64  `json:"deadline_unix_nano"` // 0=无宿主期限
}

// GetInstanceID 供宿主 client 在取消链路里取路由键（嵌入后对全部请求类型可见）。
func (r InstanceRequest) GetInstanceID() string { return r.InstanceID }

// ---- DB ----

type QueryRequest struct {
	InstanceRequest
	SQL   string `json:"sql"`
	Limit int    `json:"limit,omitempty"` // 0=不限；宿主 guard 钳位上限（05 §3.6）
}

type QueryResult struct {
	Columns  []string `json:"columns"`
	Rows     [][]any  `json:"rows"`
	RowCount int      `json:"row_count"`
}

// WriteRequest 是 db 写路径请求（写接口可选，宿主 policy 放行才装配）。
type WriteRequest struct {
	InstanceRequest

	// SQL 是调用方原始输入（审计/错误消息用）。
	SQL string `json:"sql"`

	// Statements 是宿主守卫**已放行**的语句序列（ADR-022）。
	//
	// 非空时插件必须按此序列逐条执行（顺序不变、不重新切分、不增删），
	// 保证「守卫判定的语句集 == 插件执行的语句集」；执行结果需累加 affected。
	// 为空时回退为按 SQL 单串执行（向后兼容旧宿主；此时 affected 语义由引擎决定）。
	Statements []string `json:"statements,omitempty"`
}

// WriteResult 是写路径结果。
type WriteResult struct {
	// Affected 是本次调用**全部语句**的受影响行数之和。
	Affected int `json:"affected"`
}

type SchemaRequest struct {
	InstanceRequest
}

type Table struct {
	Name   string   `json:"name"`
	Schema string   `json:"schema,omitempty"`
	Kind   string   `json:"kind,omitempty"` // 表/视图/键空间/集合…
	Extra  []string `json:"extra,omitempty"`
}

type SchemaResult struct {
	Tables []Table `json:"tables"`
}

// ---- MQ ----

type ConsumeRequest struct {
	InstanceRequest
	Topic       string        `json:"topic"`
	Group       string        `json:"group,omitempty"`
	MaxMessages int           `json:"max_messages"`
	Wait        time.Duration `json:"wait"` // 能力语义时限（ADR-009）；宿主 --timeout 是另一回事
}

type Msg struct {
	Key       []byte    `json:"key,omitempty"`
	Value     []byte    `json:"value"`
	Partition int32     `json:"partition"`
	Offset    int64     `json:"offset"`
	Timestamp time.Time `json:"timestamp,omitempty"`
}

type ConsumeResult struct {
	Messages []Msg `json:"messages"`
}

type PublishRequest struct {
	InstanceRequest
	Topic string `json:"topic"`
	Key   string `json:"key,omitempty"`
	Value []byte `json:"value"`
}

type PublishResult struct {
	Partition int32 `json:"partition"`
	Offset    int64 `json:"offset"`
}

// ---- File ----

type ListRequest struct {
	InstanceRequest
	Path string `json:"path"`
}

type Entry struct {
	Name    string    `json:"name"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size,omitempty"`
	ModTime time.Time `json:"mod_time,omitempty"`
}

type ListResult struct {
	Entries []Entry `json:"entries"`
}

type OpenRequest struct {
	InstanceRequest
	Path     string `json:"path"`
	MaxBytes int    `json:"max_bytes,omitempty"` // 宿主 guard 钳位上限（05 §3.6）
}

type ReadResult struct {
	Data   []byte `json:"data"`
	Trunc  bool   `json:"trunc,omitempty"`
	Offset int64  `json:"offset,omitempty"`
}

// FileWriteRequest 是 file 写路径请求（Path 越界由宿主 guard 拦截 → PATH_VIOLATION）。
type FileWriteRequest struct {
	InstanceRequest
	Path string `json:"path"`
	Data []byte `json:"data"`
}

type DeleteRequest struct {
	InstanceRequest
	Path string `json:"path"`
}

type EmptyResult struct{}

// ---- 错误协议 ----

// ErrorCode 是 03 §3.2 的 error.code 词汇表（子集，宿主侧全量见 internal/envelope）。
type ErrorCode string

const (
	ErrGeneric             ErrorCode = "GENERIC"
	ErrBadArgument         ErrorCode = "BAD_ARGUMENT"
	ErrUnknownInstance     ErrorCode = "UNKNOWN_INSTANCE"
	ErrReadOnlyViolation   ErrorCode = "READONLY_VIOLATION"
	ErrPathViolation       ErrorCode = "PATH_VIOLATION"
	ErrPluginUnavailable   ErrorCode = "PLUGIN_UNAVAILABLE"
	ErrSdkVersionMismatch  ErrorCode = "SDK_VERSION_MISMATCH"
	ErrServiceNotAvailable ErrorCode = "SERVICE_NOT_AVAILABLE"
	ErrConnectFailed       ErrorCode = "CONNECT_FAILED"
	ErrTimeout             ErrorCode = "TIMEOUT"
	ErrCredentialNotFound  ErrorCode = "CREDENTIAL_NOT_FOUND"
	ErrCancelled           ErrorCode = "CANCELLED"
	ErrPolicyInvalid       ErrorCode = "POLICY_INVALID"
	ErrPluginCrashed       ErrorCode = "PLUGIN_CRASHED"
)

// PluginError 是插件返回错误的统一封装（03 §3.2 code 词汇表）。
// 宿主把内部错误包装为 PluginError 再写入信封 error。
type PluginError struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

// Error 实现 error；文本形态即**线协议编码**（ADR-017）：恒为 `<CODE>: <message>`。
// 即便 message 为空也保留分隔符——否则宿主侧无法把裸 code 与普通文本区分。
func (e *PluginError) Error() string {
	if e == nil {
		return ""
	}
	return string(e.Code) + wireSep + e.Message
}

// E 便捷构造：E(ErrConnectFailed, "dial failed")
func E(code ErrorCode, msg string) error {
	return &PluginError{Code: code, Message: msg}
}

// FromError 把任意 error 规整为 *PluginError（未知错误 → GENERIC）。
func FromError(err error) *PluginError {
	if err == nil {
		return nil
	}
	if pe, ok := err.(*PluginError); ok {
		return pe
	}
	return &PluginError{Code: ErrGeneric, Message: err.Error()}
}

// ---- 错误码的线协议编码（ADR-017） ----
//
// net/rpc（gob）只能传 error 的**文本**（server 端 `err.Error()` → client 端
// `errors.New(...)`），具体类型会在跨进程时蒸发。若不额外编码，插件侧
// `CONNECT_FAILED` / `SERVICE_NOT_AVAILABLE` / `PATH_VIOLATION` 等结论一律
// 退化为 GENERIC（退出码 1），03 §3 / 08 §4 的 code→exit 映射就失效。
//
// 约定：SDK 侧错误文本固定为 `<CODE>: <message>`（即 PluginError.Error() 的
// 既有形态），宿主 client 侧用 DecodeWireError 还原为 *PluginError。
// gob 消息体不变，故本编码对第三方插件向后兼容——插件无需感知，只需
// 照旧 `return types.E(code, msg)`。
const wireSep = ": "

// DecodeWireError 把线协议错误文本还原为 *PluginError（未知前缀 → GENERIC）。
// 已是 *PluginError 时原样返回（本地调用路径）。
func DecodeWireError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*PluginError); ok {
		return err
	}
	msg := err.Error()
	if i := strings.Index(msg, wireSep); i > 0 {
		if code := ErrorCode(msg[:i]); IsKnownCode(code) {
			return &PluginError{Code: code, Message: msg[i+len(wireSep):]}
		}
	}
	return &PluginError{Code: ErrGeneric, Message: msg}
}

// IsKnownCode 判断 code 是否属于 03 §3.2 稳定清单（防误判普通文本前缀）。
func IsKnownCode(code ErrorCode) bool {
	switch code {
	case ErrGeneric, ErrBadArgument, ErrUnknownInstance, ErrReadOnlyViolation,
		ErrPathViolation, ErrPluginUnavailable, ErrSdkVersionMismatch,
		ErrServiceNotAvailable, ErrConnectFailed, ErrTimeout,
		ErrCredentialNotFound, ErrCancelled, ErrPolicyInvalid, ErrPluginCrashed:
		return true
	}
	return false
}
