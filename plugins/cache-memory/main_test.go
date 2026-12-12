package main

import (
	"context"
	"strings"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// 纯单测：不拉起 go-plugin，直接测 impl 的 get/set/del 语义（元驱动 Invoke 分派）。
//
// ADR-104 之后这一层的契约变了：**写入不再是"看起来成功"**。
//   - set / del：一律 SERVICE_NOT_AVAILABLE（exit 4），因为进程内 map 不跨调用；
//   - get：恒 found:false（"这里什么都没有"是事实，不是"存过又丢了"）；
//   - 空键：仍是 BAD_ARGUMENT，参数错误优先于"后端不可用"。
// 这组断言就是"不许再回 ok:true"的守门人。

func newTestImpl() *impl {
	return &impl{store: map[string]any{}}
}

func invoke(i *impl, capability string, params map[string]any) (any, error) {
	return i.Invoke(context.Background(), "mem", capability, params)
}

func TestCacheGetMissing(t *testing.T) {
	i := newTestImpl()
	res, err := invoke(i, "cache.get", map[string]any{"key": "missing"})
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	got := res.(map[string]any)
	if got["found"] != false {
		t.Fatalf("get missing: found=%v, want false", got["found"])
	}
}

func TestCacheSetRefusesInsteadOfLying(t *testing.T) {
	i := newTestImpl()
	_, err := invoke(i, "cache.set", map[string]any{"key": "k", "value": "v"})
	if err == nil {
		t.Fatalf("cache.set must not report success: the in-process store cannot survive the call")
	}
	if code := types.FromError(err).Code; code != types.ErrServiceNotAvailable {
		t.Fatalf("cache.set error code = %s, want %s", code, types.ErrServiceNotAvailable)
	}
	if msg := err.Error(); !strings.Contains(msg, "one plugin process per call") {
		t.Fatalf("cache.set message must explain why: %q", msg)
	}
}

func TestCacheDelRefuses(t *testing.T) {
	i := newTestImpl()
	_, err := invoke(i, "cache.del", map[string]any{"key": "k"})
	if err == nil {
		t.Fatalf("cache.del must not report success")
	}
	if code := types.FromError(err).Code; code != types.ErrServiceNotAvailable {
		t.Fatalf("cache.del error code = %s, want %s", code, types.ErrServiceNotAvailable)
	}
}

func TestCacheEmptyKeyIsBadArgument(t *testing.T) {
	i := newTestImpl()
	for _, cap := range []string{"cache.get", "cache.set", "cache.del"} {
		params := map[string]any{"key": ""}
		if cap == "cache.set" {
			params["value"] = "x"
		}
		_, err := invoke(i, cap, params)
		if err == nil {
			t.Fatalf("%s empty key: want error", cap)
		}
		if code := types.FromError(err).Code; code != types.ErrBadArgument {
			t.Fatalf("%s empty key: code=%s, want BAD_ARGUMENT", cap, code)
		}
	}
}
