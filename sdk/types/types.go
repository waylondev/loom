// Package types 定义宿主与插件间共享的线协议类型（gob 传输，ADR-007）。
// 这是唯一的类型源：宿主与插件都依赖本模块，禁止各自复制导致漂移。
//
// **元驱动能力模型（ADR-041）**：本模块只承载「协议级」契约——路由键、连接
// 描述符、通用 Invoke 信封、错误协议、握手常量。**能力级**（具体某个能力
// 的请求/响应形状）不再是编译期 struct，而是由插件 manifest 自述的 JSON Schema
// （入参 config_schemas + 出参 output_schemas），运行时经通用 Invoke 以
// map[string]any 承载、按 schema 校验。宿主/SDK 不再为每个能力硬编码类型。
package types

import (
	"encoding/gob"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// 信封 result 里的 JSON 原生值（对象/数组）要跨进程经 gob 传输，
// gob 对 interface{} 内的复合类型要求显式注册，否则报
// "type not registered for interface: []interface {}"。
// 在共享类型面注册一次：宿主与插件都 import 本包，两端名字必然一致（ADR-039）。
//
// 元驱动（ADR-041）下，能力入参统一为 map[string]any、出参为任意 JSON 值，
// map[string]any / []any 是最高频的 interface 载体，必须在此注册。
func init() {
	gob.Register(map[string]any{})
	gob.Register([]any{})
	// []byte 也是合法的 JSON 值载体（二进制按 03 §2.3 由信封侧转 base64）。
	// 与上面两种容器同理：作为 interface 里的具体类型，不注册就无法上 wire。
	gob.Register([]byte{})
	// 有序对象同理：BSON 文档是有序的，落到 Go map 再进 JSON 会被按键名重排，
	// 所以信封里需要一种"带顺序的 object"载体（ADR-099）。
	gob.Register(OrderedObject{})
	gob.Register(Field{})
	RegisterWireStruct(OrderedObject{})
}

// Field 是有序对象里的一对键值。
type Field struct {
	Key   string
	Value any
}

// OrderedObject 是保留字段顺序的 JSON 对象。
//
// 存在的唯一理由：JSON 的 object 在 Go 里默认落成 map，encoding/json 输出时按键名排序，
// 顺序就丢了；而 BSON 文档、以及很多服务端返回本来就是有序的。这里按原序序列化，
// 不重排、不合并、不改名（ADR-099：宿主不替用户重写形状）。
//
// 形状上是 struct（校验层按 reflect.Struct 认作 object），JSON 上就是普通对象。
type OrderedObject struct {
	Fields []Field
}

func (o OrderedObject) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, f := range o.Fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(f.Key)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		v, err := json.Marshal(f.Value)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}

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

// ---- 通用 Invoke（ADR-041 元驱动能力模型的核心） ----

// InvokeRequest 是通用能力调用请求。宿主不再为每个能力写强类型 RPC 方法，
// 而是把「能力名 + 参数」装进同一个信封，插件侧按 capability 分派。
type InvokeRequest struct {
	InstanceRequest
	// Capability 是能力名（如 "db.query"、"cache.get"）。
	Capability string `json:"capability"`
	// Params 是能力入参（map 形态，键名与插件 manifest 的入参 schema 一致）。
	Params map[string]any `json:"params"`
}

// InvokeResult 是通用能力调用结果。Result 是任意 JSON 友好值（对象/数组/标量），
// 其形状由插件 manifest 的 output_schemas 自述，宿主只搬运、不解释。
type InvokeResult struct {
	Result any `json:"result"`
}

// EmptyResult 是无需返回数据的能力的占位结果。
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
	// ErrAuthorizationFailed：**目标系统拒绝了这个身份做这件事**（ADR-066）。
	// 与 CONNECT_FAILED 的区别：连接与身份认证都成功了，是权限不够；
	// 与 GENERIC 的区别：agent 据此可以走"换身份/降操作/请人授权"，而不是"重试"。
	ErrAuthorizationFailed ErrorCode = "AUTHORIZATION_FAILED"
	ErrTimeout             ErrorCode = "TIMEOUT"
	ErrCredentialNotFound  ErrorCode = "CREDENTIAL_NOT_FOUND"
	ErrCancelled           ErrorCode = "CANCELLED"
	ErrPluginCrashed       ErrorCode = "PLUGIN_CRASHED"

	// ErrManifestMismatch：plugin.yaml（构建期声明）与二进制内 manifest（运行期
	// 唯一事实源）对同一个插件的身份/能力面说法不一致（ADR-048）。
	ErrManifestMismatch ErrorCode = "MANIFEST_MISMATCH"
)

// PluginError 是插件返回错误的统一封装（03 §3.2 code 词汇表）。
// 宿主把内部错误包装为 PluginError 再写入信封 error。
type PluginError struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`

	// Partial 是**失败前已经发生的事实的读数**（ADR-105）：只用于"目标系统接受了
	// 一部分、随后失败"的场景（典型是多语句写中途撞约束）。字段值必须来自目标系统
	// 自己的计数（SQLite total_changes 差值、PG 已完成的 CommandComplete），取不到就
	// 不填——不猜、不拿"可能已写入"当事实。
	Partial map[string]any `json:"partial,omitempty"`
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

// EPartial 构造"带部分生效读数"的错误（ADR-105）。
// partial 只在能读到真实计数时给；读不到就不要用这个构造函数。
func EPartial(code ErrorCode, msg string, partial map[string]any) error {
	return &PluginError{Code: code, Message: msg, Partial: partial}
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

// ---- 错误码的线协议编码（ADR-017 / ADR-101） ----
//
// net/rpc（gob）只能传 error 的**文本**（server 端 `err.Error()` → client 端
// `errors.New(...)`），具体类型会在跨进程时蒸发。若不额外编码，插件侧
// `CONNECT_FAILED` / `SERVICE_NOT_AVAILABLE` / `PATH_VIOLATION` 等结论一律
// 退化为 GENERIC（退出码 1），03 §3 / 08 §4 的 code→exit 映射就失效。
//
// 约定（ADR-101 起）：SDK 把 *PluginError 编成 **单行 JSON** 作为 error 文本，
// 宿主 client 侧用 DecodeWireError 还原。为什么不是 `<CODE>: <message>` 前缀：
// message 里本身就可能出现冒号（`dial tcp 127.0.0.1:5432`），前缀解析会把
// `dial tcp 127.0.0.1` 误当 code → 静默退化成 GENERIC；且文本前缀装不下
// 任何额外字段。JSON 自带边界，插件无需感知，照旧 `return types.E(code, msg)`。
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

	// 现行形态：SDK 侧的 JSON 编码。
	if strings.HasPrefix(msg, "{") {
		var pe PluginError
		if json.Unmarshal([]byte(msg), &pe) == nil {
			if !IsKnownCode(pe.Code) {
				pe.Code = ErrGeneric
			}
			if pe.Message == "" && pe.Code == ErrGeneric {
				// 不是我们的信封（例如目标系统返回的 JSON 报错原文），原样保留
				return &PluginError{Code: ErrGeneric, Message: msg}
			}
			// 保留 Partial（ADR-105）：它是"失败前已发生的事实"的读数，
			// 在这里重建一个只带 code/message 的新对象就会把它丢掉。
			return &pe
		}
	}

	// 旧形态（0.2.x 插件）：`<CODE>: <message>`。保留是为了让手工装的旧包
	// 报错仍然可读，而不是把整段文本塞进 GENERIC——它不改变判定口径。
	if i := strings.Index(msg, wireSep); i > 0 {
		if code := ErrorCode(msg[:i]); IsKnownCode(code) {
			return &PluginError{Code: code, Message: msg[i+len(wireSep):]}
		}
	}
	return &PluginError{Code: ErrGeneric, Message: msg}
}

// wireErr 是 *PluginError 的**线协议载体**：net/rpc 只传 error 文本，
// 这里让文本本身就是 JSON（ADR-101）。
//
// 为什么不改 PluginError.Error()：同一份 Error() 还用于日志与信封 message，
// 那些地方要的是人能读的 `CODE: msg`；编码只在跨进程这一刻发生。
type wireErr struct{ pe *PluginError }

func (w *wireErr) Error() string {
	b, err := json.Marshal(w.pe)
	if err != nil { // 理论上不可达：两个字符串字段
		return string(w.pe.Code) + wireSep + w.pe.Message
	}
	return string(b)
}

func (w *wireErr) Unwrap() error { return w.pe }

// Wire 把任意 error 规整并以 JSON 形态返回，供 SDK 在 RPC 返回值上使用。
func Wire(err error) error {
	if err == nil {
		return nil
	}
	return &wireErr{pe: FromError(err)}
}

// ---- 线协议值规整（gob 只认已注册的具体类型） ----

// Canonical 把任意 JSON 友好值规整为线协议可编码的形状：
// 对象 → map[string]any、数组/切片 → []any，标量原样。
//
// 为什么 SDK 必须做这一步：gob 对 interface{} 里的**具体类型**要求显式注册
// （见包内 init），任何未注册的复合类型都会让**编码端**直接失败：
//
//	gob: type not registered for interface: [][]interface {}
//
// 宿主看到的却是 RPC 层的 `reading body unexpected EOF`，再被解成 GENERIC——
// 一个完全合法的 JSON 结果（db.query 的 rows 就是二维数组）就这么丢了，且错误
// 文本与真实原因毫无关系。能力出参的契约是"任意 JSON 值"（04 §4.2），所以
// 规整是 SDK 的承诺，不该变成每个插件的记忆负担（"rows 记得拼成 []any，
// 别用 [][]any"这种要求，正是 §1.1 零号原则要消灭的天花板）。
//
// 只重建 map 与 slice 两类容器：标量（int/int64/float64/bool/string…）原样保留
// ——改数值类型会改变宿主/插件既有断言；[]byte 原样保留（已在 init 注册）。
// 结构体不在规整范围：能力出参的契约里没有 struct，遇到即由 gob 如实报错，
// 不在这里替插件"翻译"成 map（那会掩盖插件一侧的类型错误）。
func Canonical(v any) (any, error) { return canonicalValue(reflect.ValueOf(v), 0, "$") }

func canonicalValue(v reflect.Value, depth int, path string) (any, error) {
	if depth > maxNormalizeDepth || !v.IsValid() {
		return nil, nil
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if v.IsNil() {
			return nil, nil
		}
		return canonicalValue(v.Elem(), depth+1, path)
	case reflect.Map:
		if v.IsNil() {
			return nil, nil
		}
		out := make(map[string]any, v.Len())
		iter := v.MapRange()
		for iter.Next() {
			// JSON 对象的键恒为字符串；非字符串键按文本取（plugin 若返回
			// map[int]x，这里也只是让它能上 wire，不猜业务语义）。
			k := fmt.Sprint(iter.Key().Interface())
			val, err := canonicalValue(iter.Value(), depth+1, path+"."+k)
			if err != nil {
				return nil, err
			}
			out[k] = val
		}
		return out, nil
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 { // []byte（含命名类型）
			if v.IsNil() {
				return nil, nil
			}
			b := make([]byte, v.Len())
			copy(b, v.Bytes())
			return b, nil
		}
		if v.IsNil() {
			return nil, nil
		}
		out := make([]any, v.Len())
		for i := 0; i < v.Len(); i++ {
			val, err := canonicalValue(v.Index(i), depth+1, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			out[i] = val
		}
		return out, nil
	case reflect.Array:
		out := make([]any, v.Len())
		for i := 0; i < v.Len(); i++ {
			val, err := canonicalValue(v.Index(i), depth+1, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			out[i] = val
		}
		return out, nil
	case reflect.Struct:
		// 结构体上不了 wire——gob 对 interface 里的具体类型要求两端都注册过，
		// 未注册的结构体在**编码端**才失败，宿主只看到 `reading body unexpected EOF`，
		// 结果与错误一起丢（09 §8.19 / §8.29 两次真机事故）。
		// 所以在这里提前判死，并说清楚该改成什么（04 §4.2）。
		if _, ok := wireStructs[v.Type()]; ok {
			return v.Interface(), nil
		}
		return nil, fmt.Errorf("%s 是 %s：结构体不能上 wire；按 04 §4.2 摊成 JSON 原生值"+
			"（时间用 RFC3339 字符串、库结构体取其标量字段）；确有必要新增载体类型时只能加在 sdk/types 并登记 wireStructs",
			path, v.Type().String())
	default:
		return v.Interface(), nil
	}
}

// wireStructs 是"允许以结构体形态上 wire"的白名单。
//
// 只有在 sdk/types 里定义、并在 init 里 gob.Register 过的载体类型才能进这里——
// 两侧共用同一份 sdk，"能上 wire"的判定才有一处事实源。插件不得自造类型塞进来。
var wireStructs = map[reflect.Type]bool{}

// RegisterWireStruct 登记一个可上 wire 的结构体载体（仅限 sdk/types 内部使用）。
func RegisterWireStruct(v any) { wireStructs[reflect.TypeOf(v)] = true }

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
		ErrServiceNotAvailable, ErrConnectFailed, ErrAuthorizationFailed, ErrTimeout,
		ErrCredentialNotFound, ErrCancelled, ErrPluginCrashed, ErrManifestMismatch:
		return true
	}
	return false
}
