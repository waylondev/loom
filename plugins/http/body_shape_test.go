// ADR-138：请求体三种形态（原文 / urlencoded / multipart）的验收。
//
// 为什么必须走真实服务端：multipart 的正确性不是"我拼了一串字节"，而是**对端能按
// RFC 7578 解出来**——boundary、Content-Disposition 的引号转义、文件段的名字与类型，
// 任何一处写错，服务端要么解不出字段、要么把文件当文本。单测只断言自己拼的字节，
// 会把这些错全放过；所以这里一律 httptest 真解一遍。
package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	loomtest "github.com/waylondev/loom/sdk/testing"
	"github.com/waylondev/loom/sdk/types"
)

// newBodyServer 起一个"把收到的请求体解回来再回显"的服务端。
func newBodyServer(t *testing.T) (*httptest.Server, *bodyCapture) {
	t.Helper()
	got := &bodyCapture{}
	mux := http.NewServeMux()
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		received, _ := io.ReadAll(r.Body)
		got.raw = received
		r.Body = io.NopCloser(strings.NewReader(string(received)))
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			got.err = err.Error()
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"not multipart"}`))
			return
		}
		got.fields = map[string][]string(r.MultipartForm.Value)
		got.files = map[string]string{}
		for name, fhs := range r.MultipartForm.File {
			for _, fh := range fhs {
				f, oerr := fh.Open()
				if oerr != nil {
					got.err = oerr.Error()
					continue
				}
				b, _ := io.ReadAll(f)
				_ = f.Close()
				got.files[name] = fh.Filename + "|" + fh.Header.Get("Content-Type") + "|" + string(b)
			}
		}
		got.contentType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/form", func(w http.ResponseWriter, r *http.Request) {
		received, _ := io.ReadAll(r.Body)
		got.raw = received
		r.Body = io.NopCloser(strings.NewReader(string(received)))
		_ = r.ParseForm()
		got.fields = map[string][]string(r.Form)
		got.contentType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, got
}

type bodyCapture struct {
	contentType string
	fields      map[string][]string
	files       map[string]string
	raw         []byte
	err         string
}

func newHarness(t *testing.T, baseURL string, extra map[string]string) (*loomtest.Host, context.Context) {
	t.Helper()
	h := loomtest.New(map[string]any{"*": &impl{insts: map[string]*instance{}}})
	ctx := context.Background()
	params := map[string]string{"base_url": baseURL}
	for k, v := range extra {
		params[k] = v
	}
	if err := h.Connect(ctx, "t", types.ConnConfig{Params: params}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return h, ctx
}

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("写临时文件: %v", err)
	}
	return p
}

func TestMultipartUploadRealServer(t *testing.T) {
	srv, got := newBodyServer(t)
	h, ctx := newHarness(t, srv.URL, nil)
	p := writeTempFile(t, "hello.txt", "loom-multipart-body")

	res, err := h.Invoke(ctx, "t", "http.send", map[string]any{
		"method": "POST",
		"path":   "/upload",
		"multipart": map[string]any{
			"note":   "hi",
			"upload": map[string]any{"file": p},
		},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got.err != "" {
		t.Fatalf("服务端解 multipart 失败: %s", got.err)
	}
	if !strings.HasPrefix(got.contentType, "multipart/form-data; boundary=") {
		t.Fatalf("Content-Type 不是 multipart: %q", got.contentType)
	}
	if vals := got.fields["note"]; len(vals) != 1 || vals[0] != "hi" {
		t.Fatalf("文本段丢失/错值: %v", got.fields)
	}
	want := "hello.txt|text/plain; charset=utf-8|loom-multipart-body"
	if fileGot := got.files["upload"]; fileGot != want {
		t.Fatalf("文件段不对：\n want %q\n got  %q", want, fileGot)
	}
	// 信封侧：status 是数据、请求体不回显。
	obj := res.(map[string]any)
	if obj["status"].(int) != 200 {
		t.Fatalf("status 未照实返回: %v", obj["status"])
	}
}

func TestMultipartFileNameAndContentTypeOverrides(t *testing.T) {
	srv, got := newBodyServer(t)
	h, ctx := newHarness(t, srv.URL, nil)
	p := writeTempFile(t, "data.bin", "abc")

	_, err := h.Invoke(ctx, "t", "http.send", map[string]any{
		"method": "POST",
		"path":   "/upload",
		"multipart": map[string]any{
			"attachment": map[string]any{
				"file":         p,
				"filename":     "报告.bin",
				"content_type": "application/x-custom",
			},
		},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	want := "报告.bin|application/x-custom|abc"
	if got := got.files["attachment"]; got != want {
		t.Fatalf("filename/content_type 覆盖没生效：\n want %q\n got  %q", want, got)
	}
}

func TestFormUrlencodedRealServer(t *testing.T) {
	srv, got := newBodyServer(t)
	h, ctx := newHarness(t, srv.URL, nil)

	_, err := h.Invoke(ctx, "t", "http.send", map[string]any{
		"method": "POST",
		"path":   "/form",
		"form":   map[string]any{"b": "2", "a": []any{"x y", "z&w"}},
	})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if got.contentType != "application/x-www-form-urlencoded" {
		t.Fatalf("Content-Type 不对: %q", got.contentType)
	}
	if vals := got.fields["a"]; len(vals) != 2 || vals[0] != "x y" || vals[1] != "z&w" {
		t.Fatalf("数组值编解码不对: %v", got.fields)
	}
	// 键按字典序编码：同一入参得到同一字节串（body_bytes 可对账）。
	if rawBody := string(got.raw); rawBody != "a=x+y&a=z%26w&b=2" {
		t.Fatalf("编码顺序不对: %q", rawBody)
	}
}

func TestBodyShapeConflictsFailClosed(t *testing.T) {
	srv, _ := newBodyServer(t)
	h, ctx := newHarness(t, srv.URL, nil)
	p := writeTempFile(t, "a.txt", "x")

	cases := map[string]map[string]any{
		"body 与 multipart 同给": {"method": "POST", "path": "/upload",
			"body": `{"a":1}`, "multipart": map[string]any{"f": map[string]any{"file": p}}},
		"body 与 form 同给": {"method": "POST", "path": "/form", "body": "a=1", "form": map[string]any{"a": "1"}},
		"form 与 multipart": {"method": "POST", "path": "/form",
			"form": map[string]any{"a": "1"}, "multipart": map[string]any{"f": "x"}},
		"multipart 又给 content_type": {"method": "POST", "path": "/upload",
			"multipart": map[string]any{"f": "x"}, "content_type": "multipart/form-data"},
		"form 又给 content_type": {"method": "POST", "path": "/form",
			"form": map[string]any{"a": "1"}, "content_type": "application/json"},
		"文件不存在": {"method": "POST", "path": "/upload",
			"multipart": map[string]any{"f": map[string]any{"file": filepath.Join(t.TempDir(), "nope.bin")}}},
		"文件对象拼错键": {"method": "POST", "path": "/upload",
			"multipart": map[string]any{"f": map[string]any{"file": p, "fileName": "x"}}},
		"值是对象但不是 file 形态": {"method": "POST", "path": "/upload",
			"multipart": map[string]any{"f": map[string]any{"path": p}}},
	}
	for name, params := range cases {
		if _, err := h.Invoke(ctx, "t", "http.send", params); err == nil {
			t.Errorf("%s：应当失败却成功了", name)
		} else if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrBadArgument {
			t.Errorf("%s：错误码应为 BAD_ARGUMENT，实际 %v", name, err)
		}
	}
}

func TestGetRejectsRequestBodyShapes(t *testing.T) {
	srv, _ := newBodyServer(t)
	h, ctx := newHarness(t, srv.URL, nil)

	for _, params := range []map[string]any{
		{"path": "/form", "form": map[string]any{"a": "1"}},
		{"path": "/upload", "multipart": map[string]any{"f": "x"}},
	} {
		if _, err := h.Invoke(ctx, "t", "http.get", params); err == nil {
			t.Fatalf("http.get 应拒绝请求体: %v", params)
		}
	}
}

func TestDryRunReportsExactBodyBytes(t *testing.T) {
	srv, got := newBodyServer(t)
	h, ctx := newHarness(t, srv.URL, nil)
	p := writeTempFile(t, "hello.txt", "0123456789")

	mp := map[string]any{"note": "hi", "upload": map[string]any{"file": p}}
	dry, err := h.Invoke(ctx, "t", "http.send",
		map[string]any{"method": "POST", "path": "/upload", "multipart": mp, "dry_run": true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	obj := dry.(map[string]any)
	if obj["sent"].(bool) || len(got.raw) != 0 {
		t.Fatalf("dry-run 发了网络（服务端收到 %d 字节）", len(got.raw))
	}
	if obj["body_kind"] != "multipart" {
		t.Fatalf("body_kind 不对: %v", obj["body_kind"])
	}
	planned := obj["body_bytes"].(int)

	// 真发一次：实际字节数必须与预演一致（boundary 长度固定，字节数稳定）。
	if _, err := h.Invoke(ctx, "t", "http.send",
		map[string]any{"method": "POST", "path": "/upload", "multipart": mp}); err != nil {
		t.Fatalf("真实发送: %v", err)
	}
	if len(got.raw) != planned {
		t.Fatalf("预演 %d 字节，实发 %d 字节（body_bytes 不对账）", planned, len(got.raw))
	}
}

func TestSpecDerivedBodyShapes(t *testing.T) {
	mux := http.NewServeMux()
	var seen string
	var receivedBody []byte
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		received, _ := io.ReadAll(r.Body)
		receivedBody = received
		r.Body = io.NopCloser(strings.NewReader(string(received)))
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			seen = "bad: " + err.Error()
			w.WriteHeader(400)
			return
		}
		seen = r.MultipartForm.Value["name"][0]
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/plain", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 两个 operation：一个声明 requestBody（multipart），一个没有 body。
	spec := `openapi: 3.0.3
info: {title: body, version: "1"}
paths:
  /upload:
    post:
      operationId: uploadThing
      requestBody:
        content:
          multipart/form-data:
            schema: {type: object}
      responses: {"200": {description: ok}}
  /plain:
    get:
      operationId: plainThing
      responses: {"200": {description: ok}}
`
	idx, err := loadSpec(writeSpec(t, spec))
	if err != nil {
		t.Fatalf("loadSpec: %v", err)
	}
	decl, err := idx.declare()
	if err != nil {
		t.Fatalf("declare: %v", err)
	}
	// 声明面必须把 form/multipart 露出来（否则宿主按 additionalProperties:false 拒收）。
	props := decl.Capabilities["http.upload_thing"].Input["properties"].(map[string]any)
	for _, k := range []string{"form", "multipart"} {
		if _, ok := props[k]; !ok {
			t.Fatalf("有 requestBody 的能力缺 %q 旋钮: %v", k, props)
		}
	}
	plainProps := decl.Capabilities["http.plain_thing"].Input["properties"].(map[string]any)
	if _, ok := plainProps["multipart"]; ok {
		t.Fatalf("没有 requestBody 的能力不该有 multipart 旋钮")
	}

	// spec 派生的能力在插件侧按能力名查表：Connect 时给 spec 路径就够（声明装载是宿主的事）。
	h, ctx := newHarness(t, srv.URL, map[string]string{"spec": idx.File})
	if _, err := h.Invoke(ctx, "t", "http.upload_thing", map[string]any{
		"multipart": map[string]any{"name": "loom"},
	}); err != nil {
		t.Fatalf("spec 派生能力发 multipart: %v", err)
	}
	_ = receivedBody
	if seen != "loom" {
		t.Fatalf("服务端没解出字段: %q", seen)
	}
	// 没有 requestBody 的 operation：拒绝而不是静默丢弃。
	if _, err := h.Invoke(ctx, "t", "http.plain_thing",
		map[string]any{"multipart": map[string]any{"f": "x"}}); err == nil {
		t.Fatalf("没有 requestBody 的 operation 应拒绝 --multipart")
	}
}

// TestBodyKindInOutputSchema 把 body_kind 钉在出参 schema 上：新增键必须写进声明，
// 否则 TestOutputSchemasMatchInvoke 之外的"按 schema 泛化的 agent"会读到一个没声明的键。
func TestBodyKindInOutputSchema(t *testing.T) {
	var sch map[string]any
	if err := json.Unmarshal(httpOutputSchema, &sch); err != nil {
		t.Fatalf("output schema 不可解析: %v", err)
	}
	props := sch["properties"].(map[string]any)
	if _, ok := props["body_kind"]; !ok {
		t.Fatalf("出参 schema 缺 body_kind")
	}
}
