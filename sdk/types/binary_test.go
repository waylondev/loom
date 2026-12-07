package types

import "testing"

func TestIsBinaryColumnType(t *testing.T) {
	yes := []string{"BLOB", "blob", "bytea", "BYTEA", "RAW(16)", " raw ", "LONG RAW", "LONGBLOB", "VARBINARY", "TINYBLOB", "IMAGE", "BINARY"}
	for _, s := range yes {
		if !IsBinaryColumnType(s) {
			t.Errorf("IsBinaryColumnType(%q) = false, want true", s)
		}
	}
	no := []string{"", "TEXT", "VARCHAR(16)", "int4", "NUMBER", "JSONB", "GEOMETRY", "BLOBX", "CLOB", "TIMESTAMPTZ"}
	for _, s := range no {
		if IsBinaryColumnType(s) {
			t.Errorf("IsBinaryColumnType(%q) = true, want false", s)
		}
	}
}

func TestEncodeBytes(t *testing.T) {
	// 四个字节里有 NUL、0xFF、0x80——正是"直接当字符串会被 JSON 编码器吃掉"的那类值。
	if got := EncodeBytes([]byte{0x00, 0xFF, 0x80, 0xFE}); got != "AP+A/g==" {
		t.Fatalf("EncodeBytes = %q, want AP+A/g==", got)
	}
	if got := EncodeBytes(nil); got != "" {
		t.Fatalf("EncodeBytes(nil) = %q, want empty", got)
	}
}

// TestBinaryValueRoundTrip 出参形态与入参形态同构：读出的对象可以原样写回去。
func TestBinaryValueRoundTrip(t *testing.T) {
	raw := []byte{0x00, 0xFF, 0x80, 0xFE}
	v := BinaryValue(raw)
	b, ok := DecodeBinaryValue(v)
	if !ok || string(b) != string(raw) {
		t.Fatalf("BinaryValue → DecodeBinaryValue 往返失败: %#v", v)
	}
	args, err := BindArgs(`[{"$b64":"AP+A/g=="}]`)
	if err != nil {
		t.Fatalf("入参形态与出参不同构: %v", err)
	}
	if string(args[0].([]byte)) != string(raw) {
		t.Fatalf("入参解出的字节 = %v，期望 00 ff 80 fe", args[0])
	}
	// 普通对象不是二进制：形状不对就不猜。
	if _, ok := DecodeBinaryValue(map[string]any{"k": "v"}); ok {
		t.Fatal("普通对象被当成了二进制")
	}
	if _, ok := DecodeBinaryValue("AP+A/g=="); ok {
		t.Fatal("裸字符串被当成了二进制")
	}
}

func TestIsBinaryValue(t *testing.T) {
	invalid := []byte{0x00, 0xFF}
	if !IsBinaryValue("BLOB", invalid) || !IsBinaryValue("", invalid) {
		t.Fatal("BLOB 与无类型名的非法 UTF-8 都应按二进制出")
	}
	// 驱动说是文本：尊重声明，不因为字节恰好不是 UTF-8 就改形态（那种数据是脏数据）。
	if IsBinaryValue("TEXT", invalid) {
		t.Fatal("TEXT 列不应被当二进制")
	}
	if IsBinaryValue("", []byte("plain")) {
		t.Fatal("无类型名的合法 UTF-8 应按文本出")
	}
}

func TestColumnTypeName(t *testing.T) {
	cts := []any{"BLOB", 1, nil}
	if got := ColumnTypeName(cts, 0); got != "BLOB" {
		t.Fatalf("got %q", got)
	}
	if got := ColumnTypeName(cts, 1); got != "" {
		t.Fatalf("非字符串应给空串，got %q", got)
	}
	if got := ColumnTypeName(cts, 9); got != "" {
		t.Fatalf("越界应给空串，got %q", got)
	}
}
