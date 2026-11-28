package types

import (
	"bytes"
	"encoding/gob"
	"errors"
	"testing"
)

// TestDecodeWireError ADR-017：net/rpc 只传错误文本，宿主必须能把它还原为
// 结构化 code（否则插件侧 code 全部退化为 GENERIC，03 §3 / 08 §4 映射失效）。
func TestDecodeWireError(t *testing.T) {
	cases := []struct {
		in   error
		code ErrorCode
		msg  string
	}{
		{errors.New("CONNECT_FAILED: dial tcp: refused"), ErrConnectFailed, "dial tcp: refused"},
		{errors.New("SERVICE_NOT_AVAILABLE: db.write not implemented"), ErrServiceNotAvailable, "db.write not implemented"},
		{errors.New("PATH_VIOLATION: escaping root"), ErrPathViolation, "escaping root"},
		{errors.New("BAD_ARGUMENT: --sql required"), ErrBadArgument, "--sql required"},
		// 未知前缀 → GENERIC（不猜）
		{errors.New("plugin x: handshake failed"), ErrGeneric, "plugin x: handshake failed"},
		{errors.New("dial tcp 127.0.0.1:1: connect: connection refused"), ErrGeneric, "dial tcp 127.0.0.1:1: connect: connection refused"},
	}
	for _, c := range cases {
		got := DecodeWireError(c.in)
		pe, ok := got.(*PluginError)
		if !ok {
			t.Errorf("%q: got %T, want *PluginError", c.in, got)
			continue
		}
		if pe.Code != c.code {
			t.Errorf("%q: code=%s want %s", c.in, pe.Code, c.code)
		}
		if pe.Message != c.msg {
			t.Errorf("%q: msg=%q want %q", c.in, pe.Message, c.msg)
		}
	}
}

// TestDecodeWireErrorPassthrough 已是 *PluginError 时不重复解包。
func TestDecodeWireErrorPassthrough(t *testing.T) {
	orig := E(ErrTimeout, "slow")
	got := DecodeWireError(orig)
	if got != error(orig) {
		t.Errorf("must return the same pointer")
	}
	if DecodeWireError(nil) != nil {
		t.Error("nil → nil")
	}
}

// TestPluginErrorWireFormat wire 文本格式 = `<CODE>: <message>`（编码/解码同源）。
func TestPluginErrorWireFormat(t *testing.T) {
	if got := E(ErrBadArgument, "bad").Error(); got != "BAD_ARGUMENT: bad" {
		t.Errorf("wire format=%q", got)
	}
	if got := (&PluginError{Code: ErrTimeout}).Error(); got != "TIMEOUT: " {
		t.Errorf("no-message format=%q (分隔符必须保留，否则宿主无法识别裸 code)", got)
	}
}

// TestIsKnownCode 只有稳定清单内的 code 才被信任。
func TestIsKnownCode(t *testing.T) {
	if !IsKnownCode(ErrServiceNotAvailable) {
		t.Error("SERVICE_NOT_AVAILABLE must be known")
	}
	if IsKnownCode("NOT_A_CODE") {
		t.Error("unknown code must not be trusted")
	}
}

// TestNormalizeJSONEmptySlices gob 把零长切片还原成 nil，对 agent 就是 JSON null；
// NormalizeJSON 必须在解码点把它变回空数组（03 §2.3 字段集恒定）。
func TestNormalizeJSONEmptySlices(t *testing.T) {
	src := QueryResult{Columns: []string{"body"}, Rows: [][]any{}} // 0 行结果集
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&src); err != nil {
		t.Fatal(err)
	}
	var out QueryResult
	if err := gob.NewDecoder(&buf).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Rows != nil {
		t.Skip("gob 保留了空切片，本环境无需规整")
	}
	NormalizeJSON(&out)
	if out.Rows == nil || len(out.Rows) != 0 {
		t.Errorf("rows must be empty slice, got %#v", out.Rows)
	}
	if len(out.Columns) != 1 {
		t.Errorf("columns must be preserved, got %#v", out.Columns)
	}
	// 非结构体/非指针入参不得 panic
	NormalizeJSON(nil)
	NormalizeJSON("x")
	var s string
	NormalizeJSON(&s)
}
