package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waylondev/loom/plugins/grpc/testserver"
	"github.com/waylondev/loom/sdk/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

// ---- 命名 ----

func TestCapabilityNameNormalization(t *testing.T) {
	cases := map[string]string{
		"echo.v1|Echo|Say": "echo_v1_echo_say",
		"|Svc|Do":          "svc_do",
		"a.b|C|D":          "a_b_c_d",
		"x-y.z|S|M":        "x_y_z_s_m",
	}
	for in, want := range cases {
		parts := strings.Split(in, "|")
		if got := capabilityName(parts[0], parts[1], parts[2]); got != want {
			t.Fatalf("capabilityName(%q) = %q，want %q", in, got, want)
		}
	}
}

func TestKebab(t *testing.T) {
	if got := kebab("page_size"); got != "page-size" {
		t.Fatalf("kebab = %q", got)
	}
}

// ---- 声明 --reflect ----

// specFromTestServer 走反射抓一份声明，返回声明 + 描述符集路径。
func specFromTestServer(t *testing.T) (declaration, string) {
	t.Helper()
	srv, err := testserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	out := filepath.Join(t.TempDir(), "echo.pb")
	idx, err := specFromReflection(srv.Addr, false, "", nil, out)
	if err != nil {
		t.Fatalf("反射失败: %v", err)
	}
	decl, err := buildDeclaration(idx)
	if err != nil {
		t.Fatalf("声明失败: %v", err)
	}
	return decl, idx.File
}

func TestDeclarationShape(t *testing.T) {
	decl, setPath := specFromTestServer(t)

	if _, ok := decl.Capabilities["grpc.echo_v1_echo_say"]; !ok {
		t.Fatalf("缺少 grpc.echo_v1_echo_say，实际 %v", keys(decl.Capabilities))
	}
	if _, ok := decl.Capabilities["grpc.echo_v1_echo_fail"]; !ok {
		t.Fatalf("缺少 grpc.echo_v1_echo_fail，实际 %v", keys(decl.Capabilities))
	}
	// 服务端流：能力化（有界采集），入参必须带 max_messages。
	watch, ok := decl.Capabilities["grpc.echo_v1_echo_watch"]
	if !ok {
		t.Fatalf("服务端流应能力化，实际 %v", keys(decl.Capabilities))
	}
	wprops := watch.Input["properties"].(map[string]any)
	if _, ok := wprops["max_messages"]; !ok {
		t.Fatalf("服务端流必须暴露 --max-messages，实际 %v", sortedKeys(wprops))
	}
	// 一元方法不该出现 max_messages（那是流才有的旋钮）。
	if _, ok := decl.Capabilities["grpc.echo_v1_echo_say"].Input["properties"].(map[string]any)["max_messages"]; ok {
		t.Fatalf("一元方法的入参不该有 max_messages")
	}
	// 没有客户端流/双向流的方法，skipped 应为空——但也绝不能"静默消失"
	// （有的话必须出现在这里；本 testserver 没注册，所以断空）。
	if len(decl.Skipped) != 0 {
		t.Fatalf("本 testserver 没有客户端流，skipped 应为空，实际 %+v", decl.Skipped)
	}
	if decl.SpecFile != setPath || decl.SpecSHA256 == "" {
		t.Fatalf("description 应带绝对路径与摘要，实际 %q %q", decl.SpecFile, decl.SpecSHA256)
	}
	if decl.InstanceConfig["spec"] != setPath {
		t.Fatalf("instance_config.spec 应为绝对路径，实际 %q", decl.InstanceConfig["spec"])
	}
	if !filepath.IsAbs(decl.SpecFile) {
		t.Fatalf("spec_file 必须是绝对路径（会被抄进 config.spec 按 cwd 解析），实际 %q", decl.SpecFile)
	}

	in := decl.Capabilities["grpc.echo_v1_echo_say"].Input
	props := in["properties"].(map[string]any)
	for _, want := range []string{"name", "count", "ratio", "debug", "request", "metadata"} {
		if _, ok := props[want]; !ok {
			t.Fatalf("入参缺少 %q，实际 %v", want, sortedKeys(props))
		}
	}
	// 非标量字段不展开成 flag（走 --request）。
	for _, notWant := range []string{"tags", "nested"} {
		if _, ok := props[notWant]; ok {
			t.Fatalf("%q 是 repeated/message，不该展开成 flag", notWant)
		}
	}
	if decl.Capabilities["grpc.echo_v1_echo_say"].Write != true {
		t.Fatal("gRPC 没有读写动词，审计分类必须保守取写")
	}
}

// TestSpecFileRoundTrip：反射落盘 → 重新读文件 → 声明逐字相同（摘要必须稳定）。
func TestSpecFileRoundTrip(t *testing.T) {
	decl, setPath := specFromTestServer(t)
	idx, err := loadDescriptorSet(setPath)
	if err != nil {
		t.Fatal(err)
	}
	again, err := buildDeclaration(idx)
	if err != nil {
		t.Fatal(err)
	}
	if again.SpecSHA256 != decl.SpecSHA256 {
		t.Fatalf("同一份描述符集两次摘要不同：%s vs %s", again.SpecSHA256, decl.SpecSHA256)
	}
	a, _ := json.Marshal(decl.Capabilities)
	b, _ := json.Marshal(again.Capabilities)
	if string(a) != string(b) {
		t.Fatalf("声明不稳定：\n%s\n%s", a, b)
	}
}

// ---- 调用 ----

func newTestInstance(t *testing.T, addr, setPath string) *instance {
	t.Helper()
	in, err := newInstance(types.ConnConfig{Params: map[string]string{
		"url":  addr,
		"spec": setPath,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.conn.Close() })
	return in
}

func TestInvokeScalarFlags(t *testing.T) {
	decl, setPath := specFromTestServer(t)
	srv, err := testserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	_ = decl

	in := newTestInstance(t, srv.Addr, setPath)
	md, ok := in.methods["grpc.echo_v1_echo_say"]
	if !ok {
		t.Fatalf("能力索引里没有 grpc.echo_v1_echo_say，实际 %v", keys(in.methods))
	}
	res, err := in.call(context.Background(), md, map[string]any{
		"name":  "王怡彤",
		"count": float64(7),
		"ratio": 0.5,
		"debug": true,
	})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	out := res.(map[string]any)
	if out["status_code"].(int32) != 0 {
		t.Fatalf("status_code 应为 0，实际 %v", out["status_code"])
	}
	if !strings.Contains(out["response"].(string), `"hi 王怡彤|||0.5|true||0|0|0||0"`) {
		t.Fatalf("响应不符：%s", out["response"])
	}
	if !strings.Contains(out["response"].(string), `"count":7`) {
		t.Fatalf("count 没进消息：%s", out["response"])
	}
	if mdOut, _ := out["metadata"].(map[string]string); mdOut["x-server"] != "loom-test" {
		t.Fatalf("header 应回显到 metadata，实际 %v", out["metadata"])
	}
}

func TestInvokeRequestJSON(t *testing.T) {
	_, setPath := specFromTestServer(t)
	srv, err := testserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	in := newTestInstance(t, srv.Addr, setPath)
	md := in.methods["grpc.echo_v1_echo_say"]
	res, err := in.call(context.Background(), md, map[string]any{
		"request": `{"name":"n","tags":["a","b"],"nested":{"tag":"t"},"count":2}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	body := res.(map[string]any)["response"].(string)
	if !strings.Contains(body, `"hi n|a,b|t|0|false||0|0|0||0"`) {
		t.Fatalf("--request 没还原成消息：%s", body)
	}
}

// TestRequestAndFlagConflict：两条路同时走必须报错（不静默合并）。
func TestRequestAndFlagConflict(t *testing.T) {
	_, setPath := specFromTestServer(t)
	srv, err := testserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	in := newTestInstance(t, srv.Addr, setPath)
	md := in.methods["grpc.echo_v1_echo_say"]
	_, err = in.call(context.Background(), md, map[string]any{
		"request": `{"name":"n"}`,
		"name":    "o",
	})
	if err == nil || !strings.Contains(err.Error(), "不能同时给") {
		t.Fatalf("应报 BAD_ARGUMENT，实际 %v", err)
	}
}

// TestNonOKStatusIsData：服务端回了话的失败是 result.status_code，不是 error。
func TestNonOKStatusIsData(t *testing.T) {
	_, setPath := specFromTestServer(t)
	srv, err := testserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	in := newTestInstance(t, srv.Addr, setPath)
	md := in.methods["grpc.echo_v1_echo_fail"]
	res, err := in.call(context.Background(), md, map[string]any{"name": "x"})
	if err != nil {
		t.Fatalf("服务端 NOT_FOUND 不该变成 error: %v", err)
	}
	out := res.(map[string]any)
	if out["status_code"].(int32) != 5 { // codes.NotFound
		t.Fatalf("status_code 应为 5，实际 %v", out["status_code"])
	}
	if !strings.Contains(out["status_message"].(string), "no such echo") {
		t.Fatalf("status_message 应原文透传，实际 %v", out["status_message"])
	}
	if out["response"].(string) != "" {
		t.Fatalf("非 OK 时 response 应为空串，实际 %q", out["response"])
	}
	if mdOut, _ := out["metadata"].(map[string]string); mdOut["x-fail"] != "not-found" {
		t.Fatalf("trailer 应回显，实际 %v", out["metadata"])
	}
}

// TestUnavailableIsError：连不上是 error（CONNECT_FAILED），不是一条 status_code。
func TestUnavailableIsError(t *testing.T) {
	_, setPath := specFromTestServer(t)
	in, err := newInstance(types.ConnConfig{Params: map[string]string{
		"url":  "127.0.0.1:1", // 保证没人监听
		"spec": setPath,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer in.conn.Close()
	md := in.methods["grpc.echo_v1_echo_say"]
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 用取消把失败钉在"根本没连上"，避免真等满一个网络超时
	if _, err := in.call(ctx, md, map[string]any{"name": "x"}); err == nil {
		t.Fatal("连不上必须是 error")
	} else if code(err) != string(types.ErrCancelled) && code(err) != string(types.ErrConnectFailed) {
		t.Fatalf("应归到 CANCELLED/CONNECT_FAILED，实际 %v", err)
	}
}

// TestSpecSHA256Mismatch：声明与描述符集不是同一份 → 连接期就说清楚。
func TestSpecSHA256Mismatch(t *testing.T) {
	_, setPath := specFromTestServer(t)
	_, err := newInstance(types.ConnConfig{Params: map[string]string{
		"url":         "127.0.0.1:9",
		"spec":        setPath,
		"spec_sha256": "deadbeef",
	}})
	if err == nil || !strings.Contains(err.Error(), "不是同一份") {
		t.Fatalf("摘要不符应报错，实际 %v", err)
	}
}

// TestDeclareRejectsCapabilityCollision：两个服务归一后同名 → 声明期拒（ADR-126 同一条）。
func TestDeclareRejectsCapabilityCollision(t *testing.T) {
	fdp := testserver.DescriptorFile()
	// 复制一份服务，包名换成 echo_v1、服务名 Echo → 归一后同样得到 echo_v1_echo_*。
	dup := proto.Clone(fdp).(*descriptorpb.FileDescriptorProto)
	dup.Name = proto.String("echo/v1/dup.proto")
	dup.Package = proto.String("echo_v1")
	dup.Service[0].Name = proto.String("Echo")
	dup.MessageType = nil // 复用原文件的消息类型（同包无关，只要 TypeName 指得到）
	dup.Dependency = []string{testserver.FileName}

	set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{fdp, dup}}
	raw, err := proto.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := indexFromSetBytes(raw)
	if err != nil {
		t.Fatalf("建索引失败（描述符应自洽）: %v", err)
	}
	if _, err := buildDeclaration(idx); err == nil || !strings.Contains(err.Error(), "归一后都叫") {
		t.Fatalf("能力名撞车必须报错，实际 %v", err)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	out := keys(m)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// code 取错误的线协议码（types.PluginError 的字段，不是方法）。
func code(err error) string {
	if pe, ok := err.(*types.PluginError); ok {
		return string(pe.Code)
	}
	return ""
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// ---- 类型边界（ADR-129）：越界不许静默改值 ----

// 这四个字段只为"flag 层能不能精确表达"存在：int32 越界、uint64 负数、float32 溢出、
// 以及枚举名 / bytes(base64) 的正向路径。断言落点是对端回显的数字，不是"没报错"。
func TestScalarRangeFailClosed(t *testing.T) {
	_, setPath := specFromTestServer(t)
	srv, err := testserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	in := newTestInstance(t, srv.Addr, setPath)
	md := in.methods["grpc.echo_v1_echo_say"]

	cases := []struct {
		name  string
		param map[string]any
		want  string
	}{
		{"int32 上溢", map[string]any{"small": float64(5000000000)}, "超出 int32 范围"},
		{"int32 下溢", map[string]any{"small": float64(-5000000000)}, "超出 int32 范围"},
		{"uint64 负数", map[string]any{"big": float64(-1)}, "不能为负"},
		{"float32 溢出", map[string]any{"small-ratio": float64(1e300)}, "超出 float32 范围"},
	}
	for _, c := range cases {
		_, err := in.call(context.Background(), md, c.param)
		if err == nil {
			t.Fatalf("%s：应 BAD_ARGUMENT，实际成功（flag 会静默改值）", c.name)
		}
		if pe, ok := err.(*types.PluginError); ok {
			if pe.Code != types.ErrBadArgument {
				t.Fatalf("%s：错误码 %s，want BAD_ARGUMENT", c.name, pe.Code)
			}
			if !strings.Contains(pe.Message, c.want) {
				t.Fatalf("%s：message 应含 %q，实际 %q", c.name, c.want, pe.Message)
			}
		}
	}
}

func TestEnumAndBytesFlags(t *testing.T) {
	_, setPath := specFromTestServer(t)
	srv, err := testserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	in := newTestInstance(t, srv.Addr, setPath)
	md := in.methods["grpc.echo_v1_echo_say"]

	res, err := in.call(context.Background(), md, map[string]any{
		"state": "PAUSED", // 枚举名 → 数字 2
		"blob":  "AAEC",   // bytes: base64 → 0x000102
		"small": float64(2147483647),
		"big":   int64(9223372036854775807),
	})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	text := res.(map[string]any)["response"].(string)
	if !strings.Contains(text, "2147483647|9223372036854775807|2|000102|") {
		t.Fatalf("枚举/bytes/边界值没按预期发出：%s", text)
	}

	// 枚举写错必须报错（不许当成 0 发出去）。
	if _, err := in.call(context.Background(), md, map[string]any{"state": "NOPE"}); err == nil {
		t.Fatal("非法枚举值应 BAD_ARGUMENT")
	}
	// 非 base64 同样报错。
	if _, err := in.call(context.Background(), md, map[string]any{"blob": "!!"}); err == nil {
		t.Fatal("非法 base64 应 BAD_ARGUMENT")
	}
}

// TestInstanceConfigTypoFailClosed：`config:` 里拼错的键必须报错（ADR-131）。
// 静默忽略的后果不是"少一个配置项"，而是 `spec_sha256` 拼错 = 漂移检测没开。
func TestInstanceConfigTypoFailClosed(t *testing.T) {
	_, err := newInstance(types.ConnConfig{
		Params: map[string]string{"url": "127.0.0.1:1", "max_recv_byte": "1024"},
	})
	if err == nil {
		t.Fatal("拼错的键应 BAD_ARGUMENT")
	}
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("错误码应为 BAD_ARGUMENT，实际 %v", err)
	}
	if !strings.Contains(pe.Message, "max_recv_byte") || !strings.Contains(pe.Message, "max_recv_bytes") {
		t.Fatalf("message 应同时点出拼错的键与认识的键，实际 %q", pe.Message)
	}
	if _, err := newInstance(types.ConnConfig{
		Params: map[string]string{"url": "127.0.0.1:1", "max_recv_bytes": "1024"},
	}); err != nil {
		t.Fatalf("正确配置不该失败: %v", err)
	}
}
