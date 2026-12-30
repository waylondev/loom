package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/gob"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/waylondev/loom/sdk/types"
)

// writeSelfSignedPair 生成一对自签证书/私钥文件（仅用于单测的参数映射，不参与生产路径）。
func writeSelfSignedPair(t *testing.T, dir, name string) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPath = filepath.Join(dir, name+".crt")
	keyPath = filepath.Join(dir, name+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}

// newTestImpl 构造测试用 impl。
func newTestImpl(t *testing.T) *impl {
	t.Helper()
	return &impl{conn: map[string]*engine{}}
}

// testDSN 起一个真实 Redis 协议服务端（miniredis 仅作**测试服务端**，ADR-024：
// 生产路径一律走官方 go-redis 客户端，插件不内置任何替代后端）。
func testDSN(t *testing.T) string {
	t.Helper()
	srv := miniredis.RunT(t)
	return "redis://" + srv.Addr() + "/0"
}

// connect 建立真实连接（DSN 指向测试服务端）。
func connect(t *testing.T, i *impl, instance string) {
	t.Helper()
	if err := i.Connect(context.Background(), instance, types.ConnConfig{
		DSN: testDSN(t),
	}); err != nil {
		t.Fatalf("Connect(%s): %v", instance, err)
	}
}

// query 便捷封装：走 Invoke("db.query")，返回 map 结果。
func query(t *testing.T, i *impl, instance, cmd string) map[string]any {
	t.Helper()
	res, err := i.Invoke(context.Background(), instance, "db.query", map[string]any{"sql": cmd})
	if err != nil {
		t.Fatalf("db.query %q: %v", cmd, err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("db.query %q: want map result, got %T", cmd, res)
	}
	return m
}

// writeRes 走 Invoke("db.write") 并返回完整出参（affected + commands 是两件事，ADR-106）。
func writeRes(t *testing.T, i *impl, instance, cmd string) map[string]any {
	t.Helper()
	res, err := i.Invoke(context.Background(), instance, "db.write", map[string]any{"sql": cmd})
	if err != nil {
		t.Fatalf("db.write %q: %v", cmd, err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("db.write %q: want map result, got %T", cmd, res)
	}
	return m
}

// write 便捷封装：返回 affected（整数回复之和）。
func write(t *testing.T, i *impl, instance, cmd string) int {
	t.Helper()
	return writeRes(t, i, instance, cmd)["affected"].(int)
}

// rowsOf 从 query 结果里取 rows，转成 [][]any 视图供断言书写。
// 出参里的真实形状是 `[]any`（每行也是 `[]any`）——与 sdk/types 注册的 gob 类型一致；
// 若这里又断言 `[][]any`，就等于把"不可编码的形状"写进测试（09 §8.19）。
func rowsOf(m map[string]any) [][]any {
	rows, _ := m["rows"].([]any)
	out := make([][]any, 0, len(rows))
	for _, r := range rows {
		row, _ := r.([]any)
		out = append(out, row)
	}
	return out
}

// TestConnectRequiresDSN DSN 缺失 → BAD_ARGUMENT（fail-closed，不静默起替代后端）。
func TestConnectRequiresDSN(t *testing.T) {
	i := newTestImpl(t)
	err := i.Connect(context.Background(), "demo", types.ConnConfig{})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("empty dsn must be BAD_ARGUMENT, got %v", err)
	}
}

// TestConnectUnreachable 不可达地址 → CONNECT_FAILED（真实拨号，不降级）。
func TestConnectUnreachable(t *testing.T) {
	i := newTestImpl(t)
	err := i.Connect(context.Background(), "demo", types.ConnConfig{
		DSN: "redis://127.0.0.1:1/0",
	})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrConnectFailed {
		t.Fatalf("unreachable dsn must be CONNECT_FAILED, got %v", err)
	}
}

// TestRoundTrip 真实协议往返：SET → GET → KEYS → TYPE → DBSIZE（走官方 go-redis）。
func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo")

	if m := writeRes(t, i, "demo", "SET foo bar"); m["commands"] != 1 || m["affected"] != 0 {
		t.Fatalf("SET: commands=%v affected=%v, want 1/0", m["commands"], m["affected"])
	}
	res := query(t, i, "demo", "GET foo")
	if res["row_count"] != 1 || len(rowsOf(res)) != 1 {
		t.Fatalf("GET result shape: %+v", res)
	}
	row0 := rowsOf(res)[0]
	if v, _ := row0[0].(string); v != "bar" {
		t.Fatalf("GET foo = %v, want bar", row0[0])
	}
	// 重复 SET → 覆盖
	write(t, i, "demo", "SET foo baz")
	res2 := query(t, i, "demo", "GET foo")
	if v, _ := rowsOf(res2)[0][0].(string); v != "baz" {
		t.Fatalf("GET foo after re-SET = %v, want baz", rowsOf(res2)[0][0])
	}
	// KEYS / TYPE / DBSIZE
	kres := query(t, i, "demo", "KEYS *")
	if kres["row_count"] != 1 || len(rowsOf(kres)) != 1 {
		t.Fatalf("KEYS result: %+v", kres)
	}
	if v, _ := rowsOf(kres)[0][0].(string); v != "foo" {
		t.Fatalf("KEYS * should yield foo, got %v", rowsOf(kres)[0][0])
	}
	ty := query(t, i, "demo", "TYPE foo")
	if v, _ := rowsOf(ty)[0][0].(string); v != "string" {
		t.Fatalf("TYPE foo = %v, want string", rowsOf(ty)[0][0])
	}
	db := query(t, i, "demo", "DBSIZE")
	if v, _ := rowsOf(db)[0][0].(int64); v != 1 {
		t.Fatalf("DBSIZE = %v, want 1", rowsOf(db)[0][0])
	}
	_ = i.Close(ctx, "demo")
}

// TestGetMissingKeyIsNil 不存在的键 → 一行 nil（不是错误）。
func TestGetMissingKeyIsNil(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo")
	res := query(t, i, "demo", "GET nope")
	if len(rowsOf(res)) != 1 || rowsOf(res)[0][0] != nil {
		t.Fatalf("GET missing key = %+v, want [[nil]]", rowsOf(res))
	}
	_ = i.Close(ctx, "demo")
}

// TestQuotedValues 命令行引号：含空格的值不被切碎（tokenize）。
func TestQuotedValues(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo")
	write(t, i, "demo", `SET greeting "hello world"`)
	res := query(t, i, "demo", "GET greeting")
	if v, _ := rowsOf(res)[0][0].(string); v != "hello world" {
		t.Fatalf("GET greeting = %q, want %q", rowsOf(res)[0][0], "hello world")
	}
	// 未闭合引号 → BAD_ARGUMENT
	_, err := i.Invoke(ctx, "demo", "db.write", map[string]any{"sql": `SET bad "unterminated`})
	if err == nil {
		t.Fatal("unterminated quote must fail")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("unterminated quote must be BAD_ARGUMENT, got %v", err)
	}
}

// TestWriteMultiLineAffected 多行命令逐行执行（与 redis-cli 批模式一致）：
// commands = 条数；affected = 整数回复之和（SET 回 OK → 0，DEL 3 个键 → 3，ADR-106）。
func TestWriteMultiLineAffected(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo")
	if m := writeRes(t, i, "demo", "SET a 1\nSET b 2\nSET c 3"); m["commands"] != 3 || m["affected"] != 0 {
		t.Fatalf("多行 SET: commands=%v affected=%v, want 3/0", m["commands"], m["affected"])
	}
	res := query(t, i, "demo", "DBSIZE")
	if v, _ := rowsOf(res)[0][0].(int64); v != 3 {
		t.Fatalf("DBSIZE = %v, want 3", rowsOf(res)[0][0])
	}
	if got := write(t, i, "demo", "DEL a b c"); got != 3 {
		t.Fatalf("DEL 三个键 affected = %d, want 3（删掉的是 3 个键，不是 1 条命令）", got)
	}
	if v, _ := rowsOf(query(t, i, "demo", "DBSIZE"))[0][0].(int64); v != 0 {
		t.Fatalf("DEL 后 DBSIZE = %v, want 0", v)
	}
	_ = i.Close(ctx, "demo")
}

// TestWildcardInstance 通配实例注册：未连接 → UNKNOWN_INSTANCE；连接后命中（ADR-012）。
func TestWildcardInstance(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	_, err := i.connFor("demo")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("connFor(demo) before connect should be UNKNOWN_INSTANCE, got %v", err)
	}
	connect(t, i, "demo")
	e, err := i.connFor("demo")
	if err != nil {
		t.Fatalf("connFor after connect: %v", err)
	}
	if e.cli == nil {
		t.Fatal("engine client nil")
	}
	_ = i.Close(ctx, "demo")
}

// TestSchemaKeys schema 返回键列表（05 §1.3 db.schema 语义）。
func TestSchemaKeys(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	connect(t, i, "demo")
	for _, cmd := range []string{"SET a 1", "SET b 2"} {
		write(t, i, "demo", cmd)
	}
	res, err := i.Invoke(ctx, "demo", "db.schema", map[string]any{})
	if err != nil {
		t.Fatalf("db.schema: %v", err)
	}
	m := res.(map[string]any)
	tables := m["tables"].([]any)
	if len(tables) != 2 {
		t.Fatalf("schema tables = %d, want 2 (a,b): %+v", len(tables), tables)
	}
	seen := map[string]bool{}
	for _, tb := range tables {
		tm := tb.(map[string]any)
		seen[tm["name"].(string)] = true
		if tm["kind"] != "key" {
			t.Errorf("table %s kind = %q, want key", tm["name"], tm["kind"])
		}
	}
	if !seen["a"] || !seen["b"] {
		t.Fatalf("schema missing keys: %+v", seen)
	}
	_ = i.Close(ctx, "demo")
}

// TestUnknownInstance 未连接实例 → UNKNOWN_INSTANCE。
func TestUnknownInstance(t *testing.T) {
	ctx := context.Background()
	i := newTestImpl(t)
	_, err := i.connFor("ghost")
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("connFor(ghost) expected UNKNOWN_INSTANCE, got %v", err)
	}
	_, err = i.Invoke(ctx, "ghost", "db.query", map[string]any{"sql": "GET k"})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrUnknownInstance {
		t.Fatalf("Invoke(ghost) expected UNKNOWN_INSTANCE, got %v", err)
	}
}

// TestParseRedisDSN DSN 形态：URL / 裸 host:port / 空 / 多地址。
func TestParseRedisDSN(t *testing.T) {
	opt, addrs, err := parseRedisDSN("redis://:secret@127.0.0.1:6390/2")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	if opt.Addr != "127.0.0.1:6390" || opt.Password != "secret" || opt.DB != 2 {
		t.Fatalf("parsed = %+v", opt)
	}
	if addrs != nil {
		t.Fatalf("单地址不应产出 addrs: %v", addrs)
	}
	opt, _, err = parseRedisDSN("127.0.0.1:6379")
	if err != nil || opt.Addr != "127.0.0.1:6379" {
		t.Fatalf("bare addr parsed = %+v, err=%v", opt, err)
	}
	if _, _, err := parseRedisDSN("  "); err == nil {
		t.Fatal("empty dsn must error")
	}
	if _, _, err := parseRedisDSN("redis://bad url"); err == nil {
		t.Fatal("invalid url must error")
	}

	// 多地址：userinfo/库号照旧由 ParseURL 解析，地址表单独给出。
	opt, addrs, err = parseRedisDSN("rediss://app:apppass@h1:6379,h2:6379,h3:6379/0")
	if err != nil {
		t.Fatalf("multi addr: %v", err)
	}
	if opt.Addr != "h1:6379" || opt.Username != "app" || opt.Password != "apppass" {
		t.Fatalf("multi addr parsed = %+v", opt)
	}
	if len(addrs) != 3 || addrs[2] != "h3:6379" {
		t.Fatalf("addrs = %v", addrs)
	}
	if opt.TLSConfig == nil {
		t.Fatal("rediss:// 必须带 TLSConfig")
	}
	// 裸多地址无法承载凭证语义 → 明确报错，不退化成"只连第一个"。
	if _, _, err := parseRedisDSN("h1:6379,h2:6379"); err == nil {
		t.Fatal("bare multi addr must error")
	}
}

// TestBuildClientTLS params.tls / tls_ca 的映射（纯函数，不拨号）。
func TestBuildClientTLS(t *testing.T) {
	// 未写 tls + rediss:// → 开 TLS（沿用 DSN 语义）
	if _, _, err := buildClient(types.ConnConfig{DSN: "rediss://127.0.0.1:6390/0"}); err != nil {
		t.Fatalf("rediss default: %v", err)
	}
	// tls 非法值 → BAD_ARGUMENT
	_, _, err := buildClient(types.ConnConfig{
		DSN: "rediss://127.0.0.1:6390/0", Params: map[string]string{"tls": "maybe"},
	})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("tls=maybe expected BAD_ARGUMENT, got %v", err)
	}
	// tls_ca 指向不存在的文件 → BAD_ARGUMENT
	_, _, err = buildClient(types.ConnConfig{
		DSN: "rediss://127.0.0.1:6390/0", Params: map[string]string{"tls_ca": "/no/such/ca.pem"},
	})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("missing tls_ca expected BAD_ARGUMENT, got %v", err)
	}
	// cluster=true 但没有多地址 → BAD_ARGUMENT（不静默退化成单机）
	_, _, err = buildClient(types.ConnConfig{
		DSN: "redis://127.0.0.1:6379/0", Params: map[string]string{"cluster": "true"},
	})
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("cluster without multi addrs expected BAD_ARGUMENT, got %v", err)
	}
}

// TestBuildClientMTLS 钉住 tls_cert / tls_key（客户端证书、双向认证）的参数映射：
// 成对给出才装配证书；只给一半、或文件读不出来，一律 BAD_ARGUMENT——不猜、不静默降级。
func TestBuildClientMTLS(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeSelfSignedPair(t, dir, "client")

	cli, _, err := buildClient(types.ConnConfig{
		DSN:    "rediss://127.0.0.1:6390/0",
		Params: map[string]string{"tls_cert": certPath, "tls_key": keyPath},
	})
	if err != nil {
		t.Fatalf("client cert pair: %v", err)
	}
	if cli == nil {
		t.Fatal("client cert pair: nil client")
	}

	tcfg, _, err := tlsFromParams(map[string]string{"tls_cert": certPath, "tls_key": keyPath})
	if err != nil {
		t.Fatalf("tlsFromParams: %v", err)
	}
	if tcfg == nil || len(tcfg.Certificates) != 1 {
		t.Fatalf("client certificate not loaded: %+v", tcfg)
	}

	// 只给 cert、不给 key → BAD_ARGUMENT（不能猜另一半）
	if _, _, err := buildClient(types.ConnConfig{
		DSN:    "rediss://127.0.0.1:6390/0",
		Params: map[string]string{"tls_cert": certPath},
	}); err == nil {
		t.Fatal("tls_cert without tls_key: expected BAD_ARGUMENT")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("tls_cert without tls_key: expected BAD_ARGUMENT, got %v", err)
	}

	// 文件不存在 → BAD_ARGUMENT（原文来自 crypto/tls）
	if _, _, err := buildClient(types.ConnConfig{
		DSN:    "rediss://127.0.0.1:6390/0",
		Params: map[string]string{"tls_cert": filepath.Join(dir, "nope.crt"), "tls_key": keyPath},
	}); err == nil {
		t.Fatal("missing tls_cert file: expected error")
	} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
		t.Fatalf("missing tls_cert file: expected BAD_ARGUMENT, got %v", err)
	}
}

// TestResultWireEncodable 钉住一条此前没写下来的出参契约：插件返回值必须能过 RPC 的 gob 编码。
//
// 背景（09 §8.19）：sdk/types 只注册 `map[string]any` 与 `[]any` 两种具体类型。插件若把
// `[][]any` / `[]string` 直接塞进 map 的 interface{} 值，gob 会报
// "type not registered for interface"，宿主侧只能看到 "reading body unexpected EOF"，
// 能力结果与错误原文一起消失。插件单测直接调 Invoke、绕过了这条编码路径，
// 于是要到真实后端 E2E 才炸。这里显式编码一次，把门禁前移到单测。
func TestResultWireEncodable(t *testing.T) {
	i := newTestImpl(t)
	connect(t, i, "demo")
	if got := write(t, i, "demo", "SET wire v"); got != 0 {
		t.Fatalf("write SET affected = %d, want 0（SET 只有 OK，无计数；ADR-106）", got)
	}
	for _, cmd := range []string{"GET wire", "GET wire-no-such-key", "KEYS *"} {
		res := query(t, i, "demo", cmd)
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(res); err != nil {
			t.Fatalf("%q 出参无法 gob 编码（RPC 阶段会退化成 reading body unexpected EOF）: %v", cmd, err)
		}
		var back map[string]any
		if err := gob.NewDecoder(&buf).Decode(&back); err != nil {
			t.Fatalf("%q 出参 gob 解码失败: %v", cmd, err)
		}
	}
}

// TestNextPage 钉住翻页游标契约：分片内游标归零即换下一片，最后一片原地不动。
// 这条不变量的唯一表达点就是 nextPage——散回 scan 里就又变成"调用方自己推"。
func TestNextPage(t *testing.T) {
	cases := []struct {
		node, shards int
		next         uint64
		wantNode     int
		wantCursor   int64
	}{
		{0, 3, 0, 1, 0},       // 第 0 片扫完 → 换第 1 片
		{1, 3, 0, 2, 0},       // 第 1 片扫完 → 换第 2 片
		{2, 3, 0, 2, 0},       // 最后一片扫完 → 原地（done=true）
		{0, 3, 4096, 0, 4096}, // 分片内还有下一页
		{0, 1, 0, 0, 0},       // 单机：恒 0/0
	}
	for _, c := range cases {
		n, cur := nextPage(c.node, c.next, c.shards)
		if n != c.wantNode || cur != c.wantCursor {
			t.Fatalf("nextPage(node=%d,next=%d,shards=%d) = (%d,%d), want (%d,%d)",
				c.node, c.next, c.shards, n, cur, c.wantNode, c.wantCursor)
		}
	}
}

// TestScanPages 用游标把键翻完（SCAN 是分批原语，pattern/COUNT 只是提示）。
func TestScanPages(t *testing.T) {
	i := newTestImpl(t)
	connect(t, i, "r")
	for _, k := range []string{"a1", "a2", "b1"} {
		if _, err := i.Invoke(context.Background(), "r", "db.write", map[string]any{"sql": "SET " + k + " 1"}); err != nil {
			t.Fatalf("SET %s: %v", k, err)
		}
	}
	got := map[string]bool{}
	cursor := int64(0)
	for hop := 0; hop < 20; hop++ {
		res, err := i.Invoke(context.Background(), "r", "db.scan", map[string]any{
			"pattern": "a*", "cursor": cursor, "count": 1,
		})
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		m := res.(map[string]any)
		for _, k := range m["keys"].([]any) {
			got[k.(string)] = true
		}
		next, _ := m["next_cursor"].(int64) // 单机只有一片：next_cursor == cursor
		if nextNode, _ := m["next_node"].(int64); nextNode != 0 {
			t.Fatalf("单机 next_node = %v, want 0", nextNode)
		}
		if next == 0 {
			cursor = 0
			break
		}
		cursor = next
	}
	if len(got) != 2 || !got["a1"] || !got["a2"] {
		t.Fatalf("pattern a* 应只剩 a1/a2，实际 %v", got)
	}
	// 单机实例的 node/nodes 恒定（集群语义只对 Cluster 生效，不静默忽略 node）
	res, err := i.Invoke(context.Background(), "r", "db.scan", map[string]any{"pattern": "*"})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	m := res.(map[string]any)
	if m["node"] != 0 || m["nodes"] != 1 {
		t.Fatalf("单机 node/nodes = %v/%v, want 0/1", m["node"], m["nodes"])
	}
	if _, err := i.Invoke(context.Background(), "r", "db.scan", map[string]any{"node": 1}); err == nil {
		t.Fatal("单机传 node=1 必须报错，不能静默忽略")
	}
}

// TestPipelinePerCommand 一次往返执行多条命令，逐条回报（一条失败不影响其余）。
func TestPipelinePerCommand(t *testing.T) {
	i := newTestImpl(t)
	connect(t, i, "r")
	res, err := i.Invoke(context.Background(), "r", "db.pipeline", map[string]any{
		"sql": "SET p 1\nGET p\nGET missing\nSET s abc\nINCR s",
	})
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	m := res.(map[string]any)
	if m["count"].(int) != 5 || m["failed"].(int) != 1 {
		t.Fatalf("count/failed=%v/%v want 5/1", m["count"], m["failed"])
	}
	items := m["results"].([]any)
	get := items[1].(map[string]any)
	if get["ok"] != true || get["value"] != "1" {
		t.Fatalf("GET p 应回 \"1\"：%+v", get)
	}
	missing := items[2].(map[string]any)
	if missing["ok"] != true || missing["value"] != nil {
		t.Fatalf("GET 空键应回 ok=true value=nil：%+v", missing)
	}
	bad := items[4].(map[string]any)
	if bad["ok"] != false {
		t.Fatalf("INCR 非数字应 ok=false：%+v", bad)
	}
	if msg, _ := bad["error"].(string); msg == "" {
		t.Fatalf("失败项必须带原始报错：%+v", bad)
	}
}

// TestManifestRedisCapabilities 新增能力的入参/出参 schema 都要自述（ADR-016/041）。
func TestManifestRedisCapabilities(t *testing.T) {
	m := manifestJSON()
	for _, c := range m.Capabilities {
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("%q missing config_schemas", c)
		}
		if _, ok := m.OutputSchemas[c]; !ok {
			t.Errorf("%q missing output_schemas", c)
		}
	}
	if len(m.Capabilities) != 5 {
		t.Errorf("capabilities=%v", m.Capabilities)
	}
}

// TestClassifyConnect 连接层判定用驱动类型（ADR-076）。
func TestClassifyConnect(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
	pe := classify(dial).(*types.PluginError)
	if pe.Code != types.ErrConnectFailed {
		t.Errorf("net.OpError → %s，期望 CONNECT_FAILED", pe.Code)
	}
	if pe.Message != dial.Error() {
		t.Errorf("message 被改写为 %q", pe.Message)
	}
	// deadline 也满足 net.Error（Timeout()==true），但那是宿主时钟到了 → TIMEOUT，不是连不上。
	deadline := fmt.Errorf("GET: %w", context.DeadlineExceeded)
	if got := classify(deadline).(*types.PluginError).Code; got != types.ErrTimeout {
		t.Errorf("DeadlineExceeded → %s，期望 TIMEOUT", got)
	}
	// 取消不是超时（ADR-079）。旧代码把 Canceled 落到 GENERIC，两者同码不同义。
	if got := classify(fmt.Errorf("GET: %w", context.Canceled)).(*types.PluginError).Code; got != types.ErrCancelled {
		t.Errorf("Canceled → %s，期望 CANCELLED", got)
	}
}

// redisErr 是**服务端错误**的测试替身：go-redis 用 `redis.Error`（error + RedisError()）
// 区分"服务器返回的错误"与本地错误，原型类型在其 internal 包里，测试侧只需满足接口。
type redisErr string

func (e redisErr) Error() string { return string(e) }
func (e redisErr) RedisError()   {}

// 编译期断言：替身必须真的是服务端错误类型（redis.Error 接口）。
var _ redis.Error = redisErr("")

// TestTrimTablesCap 断言 db.schema 信封上限（ADR-102）：
// 超限按表截断、首表无论多大必留、总数如实、未超限不标截断。
func TestTrimTablesCap(t *testing.T) {
	big := strings.Repeat("x", schemaCapBytes/4)
	mk := func(names ...string) []any {
		out := make([]any, 0, len(names))
		for _, n := range names {
			out = append(out, map[string]any{
				"name":    n,
				"columns": []any{map[string]any{"name": "c", "type": big}},
			})
		}
		return out
	}

	// 4 张约 256 KiB 的表：只装得下 3 张，第 4 张必须被省略。
	kept, total, cut := trimTables(mk("t1", "t2", "t3", "t4"))
	if !cut || total != 4 || len(kept) != 3 {
		t.Fatalf("want kept=3 total=4 cut=true, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}

	// 未超限：不标截断。
	kept, total, cut = trimTables(mk("a"))
	if len(kept) != 1 || total != 1 || cut {
		t.Fatalf("no cut expected, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}

	// 空 schema：不崩、不标截断。
	kept, total, cut = trimTables(nil)
	if len(kept) != 0 || total != 0 || cut {
		t.Fatalf("empty schema, got kept=%d total=%d cut=%v", len(kept), total, cut)
	}
}

// TestSchemaDeclaresTruncated db.schema 出参必须声明 truncated 并列入 required。
func TestSchemaDeclaresTruncated(t *testing.T) {
	out := string(manifestJSON().OutputSchemas["db.schema"])
	if !strings.Contains(out, `"truncated"`) || !strings.Contains(out, `["tables", "truncated"]`) {
		t.Fatalf("db.schema output schema must declare truncated, got %s", out)
	}
}

// TestTokenizeRejectsNestedQuotes（ADR-105）：`SET k "{"uid":1}"` 会被旧实现
// 静默剥成 `{uid:1}` 写进 Redis；现在必须 fail-closed，并保持合法写法可用。
func TestTokenizeRejectsNestedQuotes(t *testing.T) {
	if _, err := tokenize(`SET k "{"uid":1}"`); err == nil {
		t.Fatal("嵌套引号必须报错，不能静默吞字符")
	}
	// 合法写法：整体单引号 / 内部转义。
	got, err := tokenize(`SET k '{"uid":1}'`)
	if err != nil || len(got) != 3 || got[2] != `{"uid":1}` {
		t.Fatalf("单引号写法应可用: %v %v", got, err)
	}
	got, err = tokenize(`SET k "{\"uid\":1}"`)
	if err != nil || len(got) != 3 || got[2] != `{"uid":1}` {
		t.Fatalf("转义写法应可用: %v %v", got, err)
	}
	// 未闭合引号仍报错。
	if _, err := tokenize(`SET k "abc`); err == nil {
		t.Fatal("未闭合引号必须报错")
	}
}

// 分离式凭据（ADR-141 的 login 场景）：DSN 只有地址，口令/用户名从 params 补。
func TestBuildClientSplitCredentials(t *testing.T) {
	c, addr, err := buildClient(types.ConnConfig{
		DSN:    "redis://127.0.0.1:6379/0",
		Params: map[string]string{"password": "s3cr3t", "user": "acluser"},
	})
	if err != nil {
		t.Fatalf("buildClient: %v", err)
	}
	defer func() { _ = c.Close() }()
	rc, ok := c.(*redis.Client)
	if !ok {
		t.Fatalf("单机应给 *redis.Client，得到 %T", c)
	}
	if rc.Options().Password != "s3cr3t" || rc.Options().Username != "acluser" {
		t.Errorf("凭据没补进来: user=%q pass=%q", rc.Options().Username, rc.Options().Password)
	}
	if addr != "127.0.0.1:6379" {
		t.Errorf("addr=%q", addr)
	}
	// DSN 自带口令 → DSN 赢
	c2, _, err := buildClient(types.ConnConfig{
		DSN: "redis://:fromdsn@127.0.0.1:6379/0", Params: map[string]string{"password": "fromstore"},
	})
	if err != nil {
		t.Fatalf("buildClient: %v", err)
	}
	defer func() { _ = c2.Close() }()
	if c2.(*redis.Client).Options().Password != "fromdsn" {
		t.Errorf("DSN 口令必须优先: %q", c2.(*redis.Client).Options().Password)
	}
}
