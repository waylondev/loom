package main

import (
	"context"
	"testing"
)

// 纯单测：不拉起 go-plugin，直接测 impl 的 get/set/del 语义（元驱动 Invoke 分派）。
// 覆盖：set 后 get 命中、get 缺失键 found=false、del 删除、del 二次删 deleted=false、空键报错。

func newTestImpl() *impl {
	return &impl{store: map[string]any{}}
}

func invoke(i *impl, capability string, params map[string]any) (map[string]any, error) {
	res, err := i.Invoke(context.Background(), "mem", capability, params)
	if err != nil {
		return nil, err
	}
	return res.(map[string]any), nil
}

func TestCacheSetGet(t *testing.T) {
	i := newTestImpl()
	if _, err := invoke(i, "cache.set", map[string]any{"key": "k", "value": "v"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	got, err := invoke(i, "cache.get", map[string]any{"key": "k"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got["found"] != true || got["value"] != "v" {
		t.Fatalf("get k: found=%v value=%v, want found=true value=v", got["found"], got["value"])
	}
}

func TestCacheGetMissing(t *testing.T) {
	i := newTestImpl()
	got, err := invoke(i, "cache.get", map[string]any{"key": "missing"})
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	if got["found"] != false {
		t.Fatalf("get missing: found=%v, want false", got["found"])
	}
}

func TestCacheDel(t *testing.T) {
	i := newTestImpl()
	if _, err := invoke(i, "cache.set", map[string]any{"key": "k", "value": 1}); err != nil {
		t.Fatalf("set: %v", err)
	}
	d1, err := invoke(i, "cache.del", map[string]any{"key": "k"})
	if err != nil {
		t.Fatalf("del: %v", err)
	}
	if d1["deleted"] != true {
		t.Fatalf("del existing: deleted=%v, want true", d1["deleted"])
	}
	d2, err := invoke(i, "cache.del", map[string]any{"key": "k"})
	if err != nil {
		t.Fatalf("del again: %v", err)
	}
	if d2["deleted"] != false {
		t.Fatalf("del again: deleted=%v, want false", d2["deleted"])
	}
}

func TestCacheEmptyKey(t *testing.T) {
	i := newTestImpl()
	if _, err := invoke(i, "cache.get", map[string]any{"key": ""}); err == nil {
		t.Fatalf("get empty key: want error")
	}
	if _, err := invoke(i, "cache.set", map[string]any{"key": "", "value": "x"}); err == nil {
		t.Fatalf("set empty key: want error")
	}
	if _, err := invoke(i, "cache.del", map[string]any{"key": ""}); err == nil {
		t.Fatalf("del empty key: want error")
	}
}
