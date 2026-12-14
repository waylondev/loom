package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// codeOf 取错误的类别（本地工具）：测试只关心"归到哪个码"，不关心文本。
func codeOf(err error) types.ErrorCode { return types.FromError(err).Code }

// TestBuildClientDSN DSN 缺失/非法 → BAD_ARGUMENT（exit 2），不是"连不上"。
func TestBuildClientDSN(t *testing.T) {
	if _, _, err := buildClient(types.ConnConfig{}); err == nil {
		t.Fatal("空 dsn 必须报错")
	} else if codeOf(err) != types.ErrBadArgument {
		t.Fatalf("空 dsn: code=%v want BAD_ARGUMENT", codeOf(err))
	}
	// 端口不是数字：调用方拼错了，归 BAD_ARGUMENT（ADR-076 的同一原则）。
	if _, _, err := buildClient(types.ConnConfig{DSN: "mongodb://127.0.0.1:notaport/db"}); err == nil {
		t.Fatal("非法 URI 必须报错")
	} else if codeOf(err) != types.ErrBadArgument {
		t.Fatalf("非法 URI: code=%v (%v) want BAD_ARGUMENT", codeOf(err), err)
	}
}

// TestBuildClientDefaultDatabase DSN 里的库名就是默认库（与其它驱动的 DSN 语义一致），
// instance.config.database 显式给出时优先。
func TestBuildClientDefaultDatabase(t *testing.T) {
	_, db, err := buildClient(types.ConnConfig{DSN: "mongodb://127.0.0.1:27017/loom_ci"})
	if err != nil {
		t.Fatalf("buildClient: %v", err)
	}
	if db != "loom_ci" {
		t.Errorf("默认库=%q want loom_ci（URI 的 path）", db)
	}
	_, db, err = buildClient(types.ConnConfig{
		DSN:    "mongodb://127.0.0.1:27017/loom_ci",
		Params: map[string]string{"database": "override"},
	})
	if err != nil {
		t.Fatalf("buildClient: %v", err)
	}
	if db != "override" {
		t.Errorf("默认库=%q want override（config 优先于 URI）", db)
	}
}

// TestToBSONNumberTypes：数字类型按 ExtJSON 规则还原——用户写 1 就落整型，
// 写 1.5 就落 double。自己把 map[string]any 转 BSON 只能拿到 float64，
// 那会把每个整数静默存成 double。
func TestToBSONNumberTypes(t *testing.T) {
	v, err := toBSON(`{"n":1,"big":2147483648,"f":1.5}`)
	if err != nil {
		t.Fatalf("toBSON: %v", err)
	}
	d, ok := v.(bson.D)
	if !ok {
		t.Fatalf("want bson.D, got %T", v)
	}
	typesOf := map[string]string{}
	values := map[string]any{}
	for _, e := range d {
		typesOf[e.Key] = fmt.Sprintf("%T", e.Value)
		values[e.Key] = e.Value
	}
	if typesOf["n"] != "int32" {
		t.Errorf("n 的类型=%s want int32", typesOf["n"])
	}
	if typesOf["big"] != "int64" {
		t.Errorf("big 的类型=%s want int64", typesOf["big"])
	}
	if typesOf["f"] != "float64" {
		t.Errorf("f 的类型=%s want float64", typesOf["f"])
	}
	if values["f"] != 1.5 {
		t.Errorf("f 的值=%v want 1.5", values["f"])
	}
}

// TestToBSONRejectsBrokenJSON：坏 JSON 是调用方写错 → BAD_ARGUMENT，带驱动原文。
func TestToBSONRejectsBrokenJSON(t *testing.T) {
	_, err := toBSON(`{"a": }`)
	if err == nil {
		t.Fatal("坏 JSON 必须报错")
	}
	if codeOf(err) != types.ErrBadArgument {
		t.Fatalf("code=%v want BAD_ARGUMENT", codeOf(err))
	}
}

// TestDocsParamShape pipeline / documents 的元素必须是对象：
// 给一个标量数组是形状错，不能当成"合法管道"交给服务端。
// 空数组的语义按 key 分：pipeline 空 = 全表（MongoDB 接受），documents 空 = 无可写
// （ADR-118），所以 required 与 allowEmpty 分开判。
func TestDocsParamShape(t *testing.T) {
	if _, err := docsParam(map[string]any{"pipeline": []any{}}, "pipeline", true, true); err != nil {
		t.Errorf("空 pipeline 在 MongoDB 里等于全表，不该由插件拒绝: %v", err)
	}
	if _, err := docsParam(map[string]any{"documents": []any{}}, "documents", true, false); err == nil {
		t.Error("空 documents 应报错")
	}
	if _, err := docsParam(map[string]any{}, "pipeline", true, true); err == nil {
		t.Error("完全没给 pipeline 仍应报错")
	}
	if _, err := docsParam(map[string]any{"pipeline": []any{"[1,2]"}}, "pipeline", true, true); err == nil {
		t.Error("标量元素必须报错")
	} else if codeOf(err) != types.ErrBadArgument {
		t.Errorf("标量元素: code=%v want BAD_ARGUMENT", codeOf(err))
	}
	got, err := docsParam(map[string]any{"pipeline": []any{`{"$match":{"a":1}}`, `{"$limit":2}`}}, "pipeline", true, true)
	if err != nil {
		t.Fatalf("合法 pipeline: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("pipeline 段数=%d want 2", len(got))
	}
	// 宿主对 array 入参传下来的是字符串元素；map 元素（直连场景）也要能接。
	got, err = docsParam(map[string]any{"documents": []any{map[string]any{"a": 1}}}, "documents", true, false)
	if err != nil || len(got) != 1 {
		t.Fatalf("map 元素: n=%d err=%v", len(got), err)
	}
}

// TestNormBinaryIsB64Tagged：二进制出 {"$b64":"..."}，与 pg/mysql/file/oracle 同一口径
// （ADR-099）：裸 base64 串无法与文本区分，agent 看不出这是字节还是字面量。
func TestNormBinaryIsB64Tagged(t *testing.T) {
	got, ok := norm(bson.Binary{Subtype: 0, Data: []byte{0x00, 0xFF}}).(map[string]any)
	if !ok || got[types.B64Key] != "AP8=" {
		t.Fatalf("binary=%v want {$b64:AP8=}", got)
	}
	id := bson.NewObjectID()
	mm, ok := norm(bson.M{"_id": id, "t": bson.DateTime(0), "d": bson.D{{Key: "x", Value: int32(1)}}}).(map[string]any)
	if !ok {
		t.Fatal("want map")
	}
	if mm["_id"] != id.Hex() {
		t.Errorf("ObjectID=%v want hex %s", mm["_id"], id.Hex())
	}
	if _, ok := mm["t"].(string); !ok {
		t.Errorf("DateTime=%T want string(RFC3339)", mm["t"])
	}
	inner, ok := mm["d"].(types.OrderedObject)
	if !ok || len(inner.Fields) != 1 || inner.Fields[0].Key != "x" || inner.Fields[0].Value != int32(1) {
		t.Errorf("嵌套 bson.D=%v", mm["d"])
	}
}

// TestNormDocKeepsFieldOrder：Mongo 文档是有序的，信封里字段顺序必须与库里一致——
// 解成 Go map 再进 JSON 会被 encoding/json 按键名重排（ADR-099：不替用户重写形状）。
func TestNormDocKeepsFieldOrder(t *testing.T) {
	d := bson.D{
		{Key: "z", Value: int32(1)},
		{Key: "a", Value: int32(2)},
		{Key: "m", Value: bson.D{{Key: "y", Value: int32(3)}, {Key: "b", Value: int32(4)}}},
	}
	raw, err := json.Marshal(norm(d))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"z":1,"a":2,"m":{"y":3,"b":4}}`
	if string(raw) != want {
		t.Fatalf("信封顺序=%s want %s", raw, want)
	}
}

// TestClassify 只按驱动类型/错误号定类别（ADR-076）：文本不同不改变类别。
func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want types.ErrorCode
	}{
		{"unauthorized-13", mongo.CommandError{Code: 13, Message: "not authorized on db to execute command"}, types.ErrAuthorizationFailed},
		{"auth-18", mongo.CommandError{Code: 18, Message: "Authentication failed."}, types.ErrConnectFailed},
		{"dup-key", mongo.WriteException{WriteErrors: mongo.WriteErrors{{Code: 11000, Message: "E11000 duplicate key"}}}, types.ErrGeneric},
		{"semantic", mongo.CommandError{Code: 2, Message: "unknown top level operator: $bogus"}, types.ErrGeneric},
		{"ctx", fmt.Errorf("find: %w", context.DeadlineExceeded), types.ErrTimeout},
		{"plain", errors.New("boom"), types.ErrGeneric},
	}
	for _, c := range cases {
		if got := classify(c.err, false); got != c.want {
			t.Errorf("%s: code=%v want %v", c.name, got, c.want)
		}
	}
	// 建连阶段的非网络错误归 5：那时"跑没跑起来"才是 agent 要知道的事。
	if got := classify(errors.New("topology closed"), true); got != types.ErrConnectFailed {
		t.Errorf("connect phase: %v want CONNECT_FAILED", got)
	}
}

// TestSanitize 只抹掉 URI 里的口令，其余原文逐字保留（I4）。
func TestSanitize(t *testing.T) {
	in := `server selection error: mongodb://loom:s3cret@127.0.0.1:27017/db?appName=x`
	got := sanitize(in)
	if strings.Contains(got, "s3cret") {
		t.Fatalf("口令未脱敏: %s", got)
	}
	if !strings.HasPrefix(got, "server selection error: mongodb://***@") {
		t.Fatalf("前缀被改动: %s", got)
	}
	const plain = "server selection error: context deadline exceeded"
	if got := sanitize(plain); got != plain {
		t.Errorf("无凭据时被改写: %s", got)
	}
}

// TestManifestCoversInvoke 声明与实现双向对账：
// 声明的每个能力都自述入参/出参，schema 里没有幽灵能力。
func TestManifestCoversInvoke(t *testing.T) {
	m := buildManifest()
	if len(m.Capabilities) == 0 {
		t.Fatal("capabilities 为空")
	}
	for _, cap := range m.Capabilities {
		if !strings.HasPrefix(cap, kind+".") || strings.Count(cap, ".") != 1 {
			t.Errorf("%s: 能力名必须是 %s.<name>（ADR-013）", cap, kind)
		}
		if _, ok := m.ConfigSchemas[cap]; !ok {
			t.Errorf("%s: 缺 config_schemas（agent 只能盲调）", cap)
		}
		if _, ok := m.OutputSchemas[cap]; !ok {
			t.Errorf("%s: 缺 output_schemas（ADR-041 要求自述出参）", cap)
		}
	}
	for cap := range m.ConfigSchemas {
		if !contains(m.Capabilities, cap) {
			t.Errorf("config_schemas 声明了 %s 但 capabilities 里没有", cap)
		}
	}
	for cap := range m.OutputSchemas {
		if !contains(m.Capabilities, cap) {
			t.Errorf("output_schemas 声明了 %s 但 capabilities 里没有", cap)
		}
	}
	for _, cap := range m.WriteCapabilities {
		if !contains(m.Capabilities, cap) {
			t.Errorf("write_capabilities 里的 %s 没在 capabilities 里", cap)
		}
	}
	for name, raw := range m.ConfigSchemas {
		var probe map[string]any
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Errorf("%s: config_schemas 不是合法 JSON 对象: %v", name, err)
		}
	}
}

// TestInvokeDispatch 每个声明的能力都走得到自己的分支（未实现的分支回 SERVICE_NOT_AVAILABLE）。
func TestInvokeDispatch(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	for _, cap := range buildManifest().Capabilities {
		_, err := i.Invoke(context.Background(), "nope", cap, map[string]any{})
		if err == nil {
			t.Fatalf("%s: 期望报错（无连接）", cap)
		}
		if codeOf(err) == types.ErrServiceNotAvailable {
			t.Errorf("%s: 没有实现（分派漏了这个能力）", cap)
		}
	}
	if _, err := i.Invoke(context.Background(), "nope", "db.nosuch", map[string]any{}); codeOf(err) != types.ErrServiceNotAvailable {
		t.Errorf("未声明能力应回 SERVICE_NOT_AVAILABLE，得到 %v", err)
	}
}

// TestWriteRequiresFilter 缺 filter 的写请求必须被拒：这不是策略，是"没有匹配
// 条件的写"这个请求本身缺参数——要动整个集合就显式写 `{}`，让意图落在参数里。
func TestWriteRequiresFilter(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	for _, op := range []string{"update", "delete"} {
		_, err := i.write(context.Background(), "nope", map[string]any{
			"collection": "c", "op": op, "database": "d",
		})
		if err == nil || codeOf(err) != types.ErrBadArgument {
			t.Errorf("op=%s 缺 filter: err=%v want BAD_ARGUMENT", op, err)
		}
	}
	_, err := i.write(context.Background(), "nope", map[string]any{
		"collection": "c", "op": "bogus", "database": "d",
	})
	if err == nil || codeOf(err) != types.ErrBadArgument {
		t.Errorf("未知 op: err=%v want BAD_ARGUMENT", err)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// 死端口原先被报成 TIMEOUT(6)：插件自己的拓扑选择窗口到点，而宿主 ctx 还没到死线。
// 归因必须落在"连不上"（ADR-092）。
func TestConnectErrWithCtx(t *testing.T) {
	code := func(err error) types.ErrorCode {
		pe := types.FromError(err)
		if pe == nil {
			return ""
		}
		return pe.Code
	}
	sse := fmt.Errorf("server selection error: context deadline exceeded: %w", context.DeadlineExceeded)
	if got := code(connectErrWithCtx(context.Background(), sse)); got != types.ErrConnectFailed {
		t.Fatalf("宿主未到死线 → 期望 CONNECT_FAILED，得到 %v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := code(connectErrWithCtx(ctx, sse)); got != types.ErrCancelled {
		t.Fatalf("宿主已撤 → 期望 CANCELLED，得到 %v", got)
	}
	if got := code(connectErrWithCtx(context.Background(), &net.DNSError{Err: "no such host", Name: "x"})); got != types.ErrConnectFailed {
		t.Fatalf("DNS 失败 → 期望 CONNECT_FAILED，得到 %v", got)
	}
}

// docParam 是 filter/projection/sort 的唯一入口：顶层必须是对象。放过去一个 `[]`
// 等于"无过滤条件"（读全表）、`sort: []` 等于排序静默失效（ADR-120）。
func TestDocParamRequiresObject(t *testing.T) {
	cases := []struct {
		in  any
		bad bool
	}{
		{`{"a":1}`, false},
		{`{}`, false},
		{`[]`, true},
		{`null`, true},
		{`5`, true},
		{`"str"`, true},
		{map[string]any{"a": 1}, false},
		{[]any{1, 2}, true},
	}
	for _, c := range cases {
		got, err := docParam(map[string]any{"filter": c.in}, "filter")
		if c.bad {
			if err == nil {
				t.Fatalf("in=%v 应被拒，got %v", c.in, got)
			}
			if !strings.Contains(err.Error(), "必须是 JSON 对象") {
				t.Fatalf("in=%v 文案应说明必须是对象，got %q", c.in, err.Error())
			}
			continue
		}
		if err != nil {
			t.Fatalf("in=%v 应放行，got err=%v", c.in, err)
		}
	}
	// 缺省仍表示"不限"；但**显式空串**不是"没给"（ADR-122）：
	// 读路径上空串等于"无条件"（全表），得让调用方显式写 {}。
	if got, err := docParam(map[string]any{"filter": nil}, "filter"); err != nil || got != nil {
		t.Fatalf("缺省应视作不限，got %v err=%v", got, err)
	}
	for _, in := range []any{"", "   "} {
		if _, err := docParam(map[string]any{"filter": in}, "filter"); err == nil ||
			!strings.Contains(err.Error(), "不能为空") {
			t.Fatalf("in=%q 应报空值，got err=%v", in, err)
		}
	}
}
