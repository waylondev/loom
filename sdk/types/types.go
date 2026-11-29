// Package types 定义宿主与插件间共享的线协议类型（gob 传输，ADR-007）。
// 这是唯一的类型源：宿主与插件都依赖本模块，禁止各自复制导致漂移。
package types

import (
	"reflect"
	"strings"
	"time"
)

// ConnConfig 是宿主传给插件的连接描述符。
//
// 只有连接所需的事实（地址、参数、期限）。**没有权限结论**：能不能写由目标系统
// 自身的账号权限决定，loom 不做二次授权判定——插件用官方客户端连上去，
// 写不动就会拿到服务端的权限错误，这是唯一权威的答案。
type ConnConfig struct {
	DSN     string            `json:"dsn"`
	Params  map[string]string `json:"params,omitempty"`
	Timeout time.Duration     `json:"timeout"`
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
	SQL string `json:"sql"`
}

type QueryResult struct {
	Columns  []string `json:"columns"`
	Rows     [][]any  `json:"rows"`
	RowCount int      `json:"row_count"`
}

// WriteRequest 是写路径请求。
//
// SQL 原样交给插件与官方驱动：不切分、不改写。多语句与复合语句（触发器体、
// 匿名块）的语义完全由驱动决定——与 psql / redis-cli 一致，宿主不插一手。
type WriteRequest struct {
	InstanceRequest
	SQL string `json:"sql"`
}

// WriteResult 是写路径结果。
type WriteResult struct {
	// Affected 是这次执行**真实变更的行数**，由目标系统自身的计数给出：
	// SQLite 取 total_changes() 前后差值，PG 累加逐条 CommandComplete 的 tag。
	// 多语句即各句之和——不是"最后一条语句的计数"。
	Affected int `json:"affected"`
}

type SchemaRequest struct {
	InstanceRequest
}

type Table struct {
	Name   string   `json:"name"`
	Schema string   `json:"schema,omitempty"`
	Kind   string   `json:"kind,omitempty"` // 表/视图/键空间/集合…
	// Columns 是列定义（db.schema 自省）。为空表示该后端不提供列级信息
	// （如 Redis 的 key 无列），agent 仍可用 name+kind 定位。列名与类型由
	// 目标系统自身的元数据给出，宿主不解释、不归一化。
	Columns []Column `json:"columns,omitempty"`
	Extra   []string `json:"extra,omitempty"`
}

// Column 是一列的自省信息。Type 是目标系统的原生类型名（如 SQLite 的
// "TEXT"、"INTEGER"，PG 的 "character varying"）——不做跨引擎归一化，
// 语义归驱动，宿主只搬运。
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type SchemaResult struct {
	Tables []Table `json:"tables"`
}

// ---- MQ ----

type ConsumeRequest struct {
	InstanceRequest
	Topic string `json:"topic"`
	// Group 是消费组。给了就走 broker 的组位置（committed offset），
	// 插件只透传、不选 commit 时机——那是驱动与组协调器的语义。
	Group string `json:"group,omitempty"`
	// Offset 是显式起点（per-partition 绝对值）。nil = 未指定，交由驱动/组位置决定。
	// 用指针而非 int64：0 是合法 offset，不能拿零值当"未指定"。
	Offset      *int64        `json:"offset,omitempty"`
	MaxMessages int           `json:"max_messages"`
	Wait        time.Duration `json:"wait"` // 能力语义时限（ADR-009）；宿主 --timeout 是另一回事
}

// Msg 是一条消息。Key/Value 是 []byte，信封里编码为 base64 字符串（理由同 ReadResult.Data）。
type Msg struct {
	Key       []byte    `json:"key,omitempty"`
	Value     []byte    `json:"value"`
	Partition int32     `json:"partition"`
	Offset    int64     `json:"offset"`
	Timestamp time.Time `json:"timestamp,omitempty"`
}

type ConsumeResult struct {
	Messages []Msg `json:"messages"`
	// NextOffset 是"下一条该从哪读"：本批最后一条的 offset + 1。
	// 本批为空时回显请求起点；起点未指定则为 -1（无明确位置）。
	// 它是**不透明游标**——宿主不解释含义，只保证能原样回传成下一次的 Offset。
	// 多分区混读（配 Group）时位置由 broker 保管，该值仅供观测。
	NextOffset int64 `json:"next_offset"`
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
	Path string `json:"path"`
	// Offset 是起始字节偏移（0 = 从头）。配合 Trunc 做分块续读（ADR-033）。
	Offset int64 `json:"offset,omitempty"`
	// MaxBytes 是**单块**上限；插件按 LimitReader 截断并置 Trunc。
	// 它是吞吐参数，不是能力上界——任意大小的文件靠 Offset 翻页读完。
	MaxBytes int `json:"max_bytes,omitempty"`
}

// ReadResult 是文件内容。
//
// Data 是 []byte：信封里按 Go 的 JSON 惯例编码为 **base64 字符串**。
// 这不是为了方便，而是唯一不损坏数据的选择——把任意字节当 UTF-8 文本转出去，
// 二进制文件会被静默替换成 U+FFFD，而 agent 无从察觉。
type ReadResult struct {
	Data []byte `json:"data"`
	// Trunc 表示本次没读完：应以 Offset+len(Data) 作为下一次的 Offset 续读。
	Trunc bool `json:"trunc,omitempty"`
	// Offset 是本次读取的**起始偏移**（回显，恒出现）。agent 据此推进翻页，
	// 不需要 "字段缺失就假定 0" 的防御分支。
	Offset int64 `json:"offset"`
}

// FileWriteRequest 是 file 写路径请求（Path 越界由宿主声明式边界拦截 → PATH_VIOLATION）。
type FileWriteRequest struct {
	InstanceRequest
	Path string `json:"path"`
	Data []byte `json:"data"`
}

type DeleteRequest struct {
	InstanceRequest
	Path string `json:"path"`
}

// DeleteResult 是 file.delete 的结果。Deleted 恒为 true——失败会走 error 而不是这里。
type DeleteResult struct {
	Deleted bool `json:"deleted"`
}

type EmptyResult struct{}

// ---- 错误协议 ----

// ErrorCode 是 03 §3.2 的 error.code 词汇表（子集，宿主侧全量见 internal/envelope）。
type ErrorCode string

const (
	ErrGeneric             ErrorCode = "GENERIC"
	ErrBadArgument         ErrorCode = "BAD_ARGUMENT"
	ErrUnknownInstance     ErrorCode = "UNKNOWN_INSTANCE"
	ErrPathViolation       ErrorCode = "PATH_VIOLATION"
	ErrPluginUnavailable   ErrorCode = "PLUGIN_UNAVAILABLE"
	ErrSdkVersionMismatch  ErrorCode = "SDK_VERSION_MISMATCH"
	ErrServiceNotAvailable ErrorCode = "SERVICE_NOT_AVAILABLE"
	ErrConnectFailed       ErrorCode = "CONNECT_FAILED"
	ErrTimeout             ErrorCode = "TIMEOUT"
	ErrCredentialNotFound  ErrorCode = "CREDENTIAL_NOT_FOUND"
	ErrCancelled           ErrorCode = "CANCELLED"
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

// NormalizeJSON 把 JSON 可见的 nil 切片就地替换为空切片。
//
// 为什么需要：gob 把零长切片编码成"长度 0"，解码后是 nil；Go 里未初始化的
// slice 字段也是 nil——两者到了 agent 眼里都是 JSON null，而契约要求数组字段
// 恒为数组（03 §2.3 字段集恒定，agent 不做防御性解析）。
//
// 递归覆盖：结构体字段、切片元素、map 的 value。map 与切片是引用类型，内部
// 替换会反映到原值上（无需调用方持有指针）；结构体需可寻址（传 *T）才能补字段。
//
// 调用点应在**信封写出处**而非某个解码点：信封是所有结果形态的唯一汇聚点，
// 挂在那里才不会像"只挂跨进程路径"那样漏掉宿主本地构造的结果（ADR-030）。
func NormalizeJSON(dst any) {
	if dst == nil {
		return
	}
	normalizeValue(reflect.ValueOf(dst), 0)
}

// maxNormalizeDepth 防自引用结构无限递归（正常信封最多几层）。
const maxNormalizeDepth = 12

func normalizeValue(v reflect.Value, depth int) {
	if depth > maxNormalizeDepth || !v.IsValid() {
		return
	}
	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		normalizeValue(v.Elem(), depth+1)
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		normalizeValue(v.Elem(), depth+1)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if !f.CanSet() {
				continue // 不可寻址的结构体值：字段无法就地补，只保底其内部引用类型
			}
			if f.Kind() == reflect.Slice && f.IsNil() {
				f.Set(reflect.MakeSlice(f.Type(), 0, 0))
				continue
			}
			normalizeValue(f, depth+1)
		}
	case reflect.Slice:
		if v.IsNil() {
			return // 顶层 nil 切片无从替换；由持有者可寻址的位置（结构体字段/map value）处理
		}
		for i := 0; i < v.Len(); i++ {
			normalizeValue(v.Index(i), depth+1)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			mv := v.MapIndex(k)
			inner := mv
			if inner.Kind() == reflect.Interface && !inner.IsNil() {
				inner = inner.Elem()
			}
			if inner.Kind() == reflect.Slice && inner.IsNil() {
				v.SetMapIndex(k, reflect.MakeSlice(inner.Type(), 0, 0))
				continue
			}
			normalizeValue(mv, depth+1)
		}
	}
}

// IsKnownCode 判断 code 是否属于 03 §3.2 稳定清单（防误判普通文本前缀）。
func IsKnownCode(code ErrorCode) bool {
	switch code {
	case ErrGeneric, ErrBadArgument, ErrUnknownInstance,
		ErrPathViolation, ErrPluginUnavailable, ErrSdkVersionMismatch,
		ErrServiceNotAvailable, ErrConnectFailed, ErrTimeout,
		ErrCredentialNotFound, ErrCancelled, ErrPluginCrashed:
		return true
	}
	return false
}
