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
