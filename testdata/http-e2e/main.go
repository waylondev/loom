// loom http:raw 的端到端验证用最小服务器（仅本机 127.0.0.1，不参与发布）。
//
// 放在 testdata/ 下是刻意的：go 工具链忽略名为 testdata 的目录，因此它不被
// `go build ./...` / `go vet ./...` / `go test ./...` 加载，不会污染宿主门禁。
//
// 用法（手工验证，非 CI 门禁）：
//
//	ADDR=127.0.0.1:18080 go run ./testdata/http-e2e/main.go
//	LOOM_E2E_TOKEN=tok-abc-123 loom http get --instance api --path /auth
//
// 端点：/json（回显 query）、/echo（回显 method/content-type/body）、
// /auth（回显 Authorization / PRIVATE-TOKEN / api_key 三种投递位置）、
// /missing（固定 404，用于验证"错误状态码是数据不是错误"）。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
)

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":    true,
			"path":  r.URL.Path,
			"query": r.URL.RawQuery,
		})
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"method":      r.Method,
			"contentType": r.Header.Get("Content-Type"),
			"body":        string(body),
		})
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"authorization": r.Header.Get("Authorization"),
			"privateToken":  r.Header.Get("PRIVATE-TOKEN"),
			"apiKey":        r.URL.Query().Get("api_key"),
		})
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("no such thing"))
	})

	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:18080"
	}
	fmt.Println("listening on", addr)
	_ = http.ListenAndServe(addr, mux)
}
