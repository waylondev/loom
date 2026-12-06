// 参数绑定：db.query / db.write 的 params 入参 → 驱动参数列表（ADR-082）。
//
// 为什么放共享面而不是四个 SQL 驱动各写一遍：
//
//	"JSON 值怎么变成 database/sql 的 args"只有一份答案——整数不能被解析成 float64
//	（否则 PG 会把 `id = $1` 判成 float8 与 integer 的比较），嵌套值不能被偷偷
//	stringify（那是替调用方决定语义）。四处各写一遍必然漂移，与本仓库
//	"同一事实一处表达"的口径冲突；SDK 已经是宿主与插件共享的唯一类型源。
//
// 口径（边界都是刻意的）：
//   - 入参是 **JSON 数组文本**：`[1,"a",null,true]`。顺序即占位符顺序。
//   - 只绑定**标量**：string / number / boolean / null。整数按 int64、其余按 float64；
//     嵌套数组/对象一律 BAD_ARGUMENT 并给出做法——不同驱动对数组/文档字面量的绑定
//     语义并不一致（pg array vs jsonb vs 驱动自己不支持），插件替它猜就是撒谎。
//   - 占位符语法**随驱动**（PG `$1`、MySQL/SQLite `?`、Oracle `:1`）：原样交给驱动，
//     插件不改写、不换算——借驱动自己的语法（§2.4），与"SQL 原样下发"同一条原则。
//   - 参数个数与占位符个数不符：不在这里预检，交给驱动原文报出（I4 零加工）。
//     预检需要解析 SQL 方言，那是驱动的事，做一半的预检只会误伤合法语句。
package types

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// ParamName 是 params 入参在能力入参 schema 里的固定键名。
//
// 与 database/sql 的 `args ...any` 对应；四个 SQL 驱动共用，Mongo/Redis 不声明
// （它们的"参数"是 ExtJSON 过滤文档与命令串，没有可绑定的位置位）。
const ParamName = "params"

// BindArgs 把能力入参里的 params（JSON 数组文本）解析成驱动参数列表。
//
// 缺省、空串、空白 → (nil, nil)：没有参数就是没有参数，空数组同理。
// 返回值的元素顺序与 SQL 里占位符出现顺序一致。
func BindArgs(v any) ([]any, error) {
	if v == nil {
		return nil, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, E(ErrBadArgument,
			fmt.Sprintf("params 必须是 JSON 数组文本，收到 %T", v))
	}
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}

	// UseNumber：默认解码会把所有数字压成 float64，19 位大整数直接丢精度，
	// 而 `WHERE id = $1` 拿到 float64 在 PG 里是类型错——精度问题必须先在这里解决。
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var raw []any
	if err := dec.Decode(&raw); err != nil {
		return nil, E(ErrBadArgument, "params 不是合法 JSON 数组: "+err.Error())
	}
	// 尾部多余内容（`[1] x`、`[1][2]`）必须报错：只看第一个值就放行等于静默丢输入。
	if _, err := dec.Token(); err != io.EOF {
		return nil, E(ErrBadArgument, "params 在 JSON 数组之后还有多余内容")
	}

	out := make([]any, len(raw))
	for i, el := range raw {
		switch t := el.(type) {
		case nil:
			out[i] = nil
		case string:
			out[i] = t
		case bool:
			out[i] = t
		case json.Number:
			if n, err := t.Int64(); err == nil {
				out[i] = n
				continue
			}
			f, err := t.Float64()
			if err != nil {
				return nil, E(ErrBadArgument,
					fmt.Sprintf("params[%d] 的数值 %s 无法解析", i, t.String()))
			}
			out[i] = f
		case []any:
			return nil, E(ErrBadArgument,
				fmt.Sprintf("params[%d] 是嵌套数组：只绑定标量（string/number/boolean/null）；"+
					"需要传数组/文档字面量时，请自行序列化成字符串并让 SQL 侧做转换", i))
		case map[string]any:
			return nil, E(ErrBadArgument,
				fmt.Sprintf("params[%d] 是嵌套对象：只绑定标量（string/number/boolean/null）；"+
					"需要传数组/文档字面量时，请自行序列化成字符串并让 SQL 侧做转换", i))
		default:
			return nil, E(ErrBadArgument,
				fmt.Sprintf("params[%d] 的类型 %T 不受支持", i, el))
		}
	}
	return out, nil
}
