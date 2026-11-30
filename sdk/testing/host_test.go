package testing

import (
	"context"
	"errors"
	"testing"

	"github.com/waylondev/loom/sdk/types"
)

// fakeDB 是一个 Handler 实现：只实现 db.query / db.schema，不实现 db.write。
// 验证「能力未实现 → SERVICE_NOT_AVAILABLE」由实现自身决定（元驱动下无编译期二分）。
type fakeDB struct{}

func (f *fakeDB) Connect(ctx context.Context, id string, cfg types.ConnConfig) error { return nil }
func (f *fakeDB) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	switch capability {
	case "db.query":
		return map[string]any{
			"columns":   []any{"x"},
			"rows":      []any{[]any{float64(1)}},
			"row_count": float64(1),
		}, nil
	case "db.schema":
		return map[string]any{
			"tables": []any{map[string]any{"name": "t"}},
		}, nil
	default:
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
}
func (f *fakeDB) Close(ctx context.Context, id string) error { return nil }

// rwDB 是实现了 db.write 的 Handler（能力是否实现由 case 决定，非接口）。
type rwDB struct{ fakeDB }

func (r *rwDB) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	if capability == "db.write" {
		return map[string]any{"affected": float64(2)}, nil
	}
	return r.fakeDB.Invoke(ctx, instanceID, capability, params)
}

// TestCapabilityDispatch 验证按 capability 分派（元驱动核心）。
func TestCapabilityDispatch(t *testing.T) {
	h := New(map[string]any{"*": &fakeDB{}})
	res, err := h.Invoke(context.Background(), "i", "db.query", map[string]any{"sql": "SELECT 1"})
	if err != nil {
		t.Fatalf("Invoke db.query: %v", err)
	}
	m, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("want map result, got %T", res)
	}
	if m["row_count"] != float64(1) {
		t.Fatalf("unexpected row_count: %v", m["row_count"])
	}
}

// TestUnimplementedCapability 验证未实现的能力 → SERVICE_NOT_AVAILABLE。
func TestUnimplementedCapability(t *testing.T) {
	h := New(map[string]any{"*": &fakeDB{}})
	_, err := h.Invoke(context.Background(), "i", "db.write", map[string]any{"sql": "INSERT"})
	var pe *types.PluginError
	if !errors.As(err, &pe) || pe.Code != types.ErrServiceNotAvailable {
		t.Fatalf("want SERVICE_NOT_AVAILABLE, got %v", err)
	}
}

// TestWildcardRouting 验证通配实例路由：注册 "*" 后任意 instanceID 都能命中。
func TestWildcardRouting(t *testing.T) {
	h := New(map[string]any{"*": &fakeDB{}})
	if _, err := h.Invoke(context.Background(), "arbitrary", "db.query", map[string]any{"sql": "SELECT 1"}); err != nil {
		t.Fatalf("Invoke via wildcard: %v", err)
	}
}

// TestExactMatchPriority 验证精确匹配优先于通配（ADR-012）。
func TestExactMatchPriority(t *testing.T) {
	h := New(map[string]any{
		"*":    &fakeDB{},
		"real": &rwDB{},
	})
	// "real" 命中精确实现（支持 db.write），其余走通配（不支持）
	if _, err := h.Invoke(context.Background(), "real", "db.write", map[string]any{"sql": "UPDATE"}); err != nil {
		t.Fatalf("db.write via exact match: %v", err)
	}
	// 通配实例没有 db.write → SERVICE_NOT_AVAILABLE
	if _, err := h.Invoke(context.Background(), "other", "db.write", map[string]any{"sql": "UPDATE"}); err == nil {
		t.Fatal("expected SERVICE_NOT_AVAILABLE for wildcard impl without db.write")
	}
}

// TestUnknownInstance 验证未挂载的 instance → UNKNOWN_INSTANCE。
func TestUnknownInstance(t *testing.T) {
	h := New(map[string]any{"only": &fakeDB{}})
	if err := h.Connect(context.Background(), "nope", types.ConnConfig{}); err == nil {
		t.Fatal("expected error for unknown instance")
	}
	if err := h.Connect(context.Background(), "only", types.ConnConfig{}); err != nil {
		t.Fatalf("Connect exact: %v", err)
	}
}

// TestEmptyHost 验证空 host：调用返回 UNKNOWN_INSTANCE。
func TestEmptyHost(t *testing.T) {
	h := New(map[string]any{})
	if h.HasHandler() {
		t.Fatal("empty host should report no handler")
	}
	if _, err := h.Invoke(context.Background(), "i", "db.query", map[string]any{}); err == nil {
		t.Fatal("expected error on empty host")
	}
}
