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
// TLS / mTLS 模式（验证 ca_file 与 client_cert/client_key）：
//
//	TLS=1 ADDR=127.0.0.1:18443 go run ./testdata/http-e2e/main.go
//	TLS=1 MTLS=1 ADDR=127.0.0.1:18444 go run ./testdata/http-e2e/main.go
//
// 启动时打印自签证书/私钥落盘路径（CERT_DIR，默认当前目录），
// 供 config 里的 `ca_file` / `client_cert` / `client_key` 直接引用。
//
// 端点：/json（回显 query）、/echo（回显 method/content-type/body）、
// /auth（回显 Authorization / PRIVATE-TOKEN / api_key 三种投递位置）、
// /missing（固定 404，用于验证"错误状态码是数据不是错误"）。
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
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
			"peerCert":    peerCommonName(r),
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

	srv := &http.Server{Addr: addr, Handler: mux}
	if os.Getenv("TLS") == "1" {
		certFile, keyFile := writeSelfSigned(addr)
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		pair, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "load cert:", err)
			os.Exit(1)
		}
		cfg.Certificates = []tls.Certificate{pair}
		if os.Getenv("MTLS") == "1" {
			cfg.ClientAuth = tls.RequireAnyClientCert
		}
		srv.TLSConfig = cfg
		fmt.Println("listening on https://" + addr + " cert=" + certFile + " key=" + keyFile)
		if err := srv.ListenAndServeTLS("", ""); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	fmt.Println("listening on http://" + addr)
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func peerCommonName(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	return r.TLS.PeerCertificates[0].Subject.CommonName
}

// writeSelfSigned 生成一张 127.0.0.1 的自签证书（含 clientAuth 用途，便于同一对
// 证书同时当服务端证书与 mTLS 客户端证书），返回落盘路径。
//
// 文件名带端口：同时起多个 TLS 服务时不能互相覆盖证书（否则 ca_file 指到别人的证书，
// 症状是 "x509: ECDSA verification failure" 这种看似证书本身坏了的报错）。
func writeSelfSigned(addr string) (certFile, keyFile string) {
	dir := os.Getenv("CERT_DIR")
	if dir == "" {
		dir = "."
	}
	suffix := strings.NewReplacer(":", "_", "/", "_").Replace(addr)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "loom-http-e2e"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	certFile = filepath.Join(dir, "e2e-cert-"+suffix+".pem")
	keyFile = filepath.Join(dir, "e2e-key-"+suffix+".pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return certFile, keyFile
}
