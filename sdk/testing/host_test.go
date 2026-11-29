package testing

import (
	"context"
	"errors"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
)

// fakeDB 是只读 db 插件（未实现 DBWrite，验证 N13 写二分）。
type fakeDB struct{}

func (f *fakeDB) Connect(ctx context.Context, id string, cfg types.ConnConfig) error { return nil }
func (f *fakeDB) Query(ctx context.Context, req types.QueryRequest) (*types.QueryResult, error) {
	return &types.QueryResult{Columns: []string{"x"}, Rows: [][]any{{1}}, RowCount: 1}, nil
}
func (f *fakeDB) Schema(ctx context.Context, req types.SchemaRequest) (*types.SchemaResult, error) {
	return &types.SchemaResult{Tables: []types.Table{{Name: "t"}}}, nil
}
func (f *fakeDB) Close(ctx context.Context, id string) error { return nil }

// rwDB 是读+写 db 插件。
type rwDB struct{ fakeDB }

func (r *rwDB) Write(ctx context.Context, req types.WriteRequest) (*types.WriteResult, error) {
	return &types.WriteResult{Affected: 2}, nil
}

// TestReadOnlyBisect 验证读/写二分：只实现读接口的插件，HasDBWrite=false，
// Write 调用返回 SERVICE_NOT_AVAILABLE（N13）。
func TestReadOnlyBisect(t *testing.T) {
	h := New(map[string]any{"*": &fakeDB{}})
	if !h.HasDBQuery() {
		t.Fatal("HasDBQuery should be true")
	}
	if h.HasDBWrite() {
		t.Fatal("HasDBWrite should be false for read-only impl")
	}
	_, err := h.Write(context.Background(), types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "i"}, SQL: "INSERT ...",
	})
	var pe *types.PluginError
	if !errors.As(err, &pe) || pe.Code != types.ErrServiceNotAvailable {
		t.Fatalf("want SERVICE_NOT_AVAILABLE, got %v", err)
	}
}

// TestWildcardRouting 验证通配实例路由：注册 "*" 后任意 instanceID 都能命中。
func TestWildcardRouting(t *testing.T) {
	h := New(map[string]any{"*": &fakeDB{}})
	res, err := h.Query(context.Background(), types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "arbitrary"}, SQL: "SELECT 1",
	})
	if err != nil {
		t.Fatalf("Query via wildcard: %v", err)
	}
	if res.RowCount != 1 {
		t.Fatalf("unexpected row_count: %d", res.RowCount)
	}
}

// TestExactMatchPriority 验证精确匹配优先于通配（ADR-012）。
func TestExactMatchPriority(t *testing.T) {
	h := New(map[string]any{
		"*":    &fakeDB{},
		"real": &rwDB{},
	})
	// "real" 命中精确实现（可写），其余走通配（只读）
	if !h.HasDBWrite() {
		t.Fatal("HasDBWrite should be true (rwDB registered)")
	}
	if _, err := h.Write(context.Background(), types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "real"}, SQL: "UPDATE ...",
	}); err != nil {
		t.Fatalf("Write via exact match: %v", err)
	}
	// 通配实例没有写实现 → SERVICE_NOT_AVAILABLE
	if _, err := h.Write(context.Background(), types.WriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "other"}, SQL: "UPDATE ...",
	}); err == nil {
		t.Fatal("expected SERVICE_NOT_AVAILABLE for wildcard read-only instance")
	}
}

// TestUnknownInstance 验证未挂载的 instance → UNKNOWN_INSTANCE。
// 只有精确实现（无通配）时，查别的 instanceID 才是未知实例。
func TestUnknownInstance(t *testing.T) {
	h := New(map[string]any{"only": &fakeDB{}})
	if err := h.Connect(context.Background(), "nope", types.ConnConfig{}); err == nil {
		t.Fatal("expected error for unknown instance")
	}
	// 精确命中的 instance 能连上
	if err := h.Connect(context.Background(), "only", types.ConnConfig{}); err != nil {
		t.Fatalf("Connect exact: %v", err)
	}
}

// TestSchema 验证 schema 透传。
func TestSchema(t *testing.T) {
	h := New(map[string]any{"*": &fakeDB{}})
	res, err := h.Schema(context.Background(), types.SchemaRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "i"},
	})
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	if len(res.Tables) != 1 || res.Tables[0].Name != "t" {
		t.Fatalf("unexpected schema: %+v", res)
	}
}

// TestEmptyHost 验证空 host：能力探测全 false，调用返回未实现/未知实例。
func TestEmptyHost(t *testing.T) {
	h := New(map[string]any{})
	if h.HasDBQuery() || h.HasDBWrite() || h.HasMQConsume() || h.HasFileRead() {
		t.Fatal("empty host should report no capabilities")
	}
	if _, err := h.Query(context.Background(), types.QueryRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "i"},
	}); err == nil {
		t.Fatal("expected error on empty host")
	}
}
