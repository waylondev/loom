package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// ---- 进程内真实 SSH + SFTP 服务端（真线协议，无 mock） ----
//
// pkg/sftp 的 NewServer 面向**子系统流**（不是整条 TCP）：因此这里用
// x/crypto/ssh 起一个最小 sshd，session/subsystem=sftp 时把 channel 交给
// sftp.NewServer(WithServerWorkingDirectory(dir)) 做服务端 jail。

type testServer struct {
	addr       string
	dir        string
	hostKeyB64 string
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func startServer(t *testing.T) *testServer {
	t.Helper()
	dir := t.TempDir()
	signer := newSigner(t)

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "loom" && string(pass) == "secret" {
				return nil, nil
			}
			return nil, fmt.Errorf("invalid credentials")
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSH(nc, cfg, dir)
		}
	}()

	return &testServer{
		addr:       ln.Addr().String(),
		dir:        dir,
		hostKeyB64: base64.StdEncoding.EncodeToString(ssh.MarshalAuthorizedKey(signer.PublicKey())),
	}
}

// serveSSH 处理一条 SSH 连接：只接受 session/subsystem=sftp。
func serveSSH(nc net.Conn, cfg *ssh.ServerConfig, dir string) {
	defer nc.Close()
	_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close()
			for req := range chReqs {
				if req.Type != "subsystem" || len(req.Payload) < 4 || string(req.Payload[4:]) != "sftp" {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				srv, serr := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(dir))
				if serr != nil {
					return
				}
				_ = srv.Serve()
				_ = srv.Close()
				return
			}
		}()
	}
}

// connect 用插件自己的 Connect 建立会话。
func connect(t *testing.T, ts *testServer, extra map[string]string) *impl {
	t.Helper()
	host, port, err := net.SplitHostPort(ts.addr)
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]string{
		"host":     host,
		"port":     port,
		"user":     "loom",
		"password": "secret",
		"root":     "/srv/uploads",
	}
	for k, v := range extra {
		params[k] = v
	}
	i := &impl{conns: map[string]*conn{}}
	err = i.Connect(context.Background(), "demo", types.ConnConfig{Params: params})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = i.Close(context.Background(), "demo") })
	return i
}

// TestSFTPRoundTrip 真线协议端到端：写 → 读 → 列 → 删。
func TestSFTPRoundTrip(t *testing.T) {
	ts := startServer(t)
	i := connect(t, ts, nil)

	// 写（服务端 jail 内相对路径）
	wres, err := i.Write(context.Background(), types.FileWriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads/sub/hello.txt",
		Data:            []byte("hello sftp"),
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if wres.Affected != len("hello sftp") {
		t.Errorf("affected=%d", wres.Affected)
	}
	// 真的落到服务端工作目录
	onDisk := filepath.Join(ts.dir, "sub", "hello.txt")
	if b, err := os.ReadFile(onDisk); err != nil || string(b) != "hello sftp" {
		t.Fatalf("server-side file: %v %q", err, string(b))
	}

	// 读
	rd, err := i.Open(context.Background(), types.OpenRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads/sub/hello.txt",
		MaxBytes:        1024,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if string(rd.Data) != "hello sftp" {
		t.Errorf("data=%q", rd.Data)
	}
	if rd.Trunc {
		t.Error("must not truncate")
	}

	// 列
	ls, err := i.List(context.Background(), types.ListRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads/sub",
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(ls.Entries) != 1 || ls.Entries[0].Name != "hello.txt" || ls.Entries[0].IsDir {
		t.Fatalf("entries=%+v", ls.Entries)
	}

	// 删
	if _, err := i.Delete(context.Background(), types.DeleteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads/sub/hello.txt",
	}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(onDisk); !os.IsNotExist(err) {
		t.Errorf("file should be gone: %v", err)
	}
}

// TestSFTPTruncate 读取截断（05 §3.6）。
func TestSFTPTruncate(t *testing.T) {
	ts := startServer(t)
	i := connect(t, ts, nil)
	if _, err := i.Write(context.Background(), types.FileWriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads/big.txt",
		Data:            []byte("0123456789"),
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	rd, err := i.Open(context.Background(), types.OpenRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads/big.txt",
		MaxBytes:        4,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if string(rd.Data) != "0123" || !rd.Trunc {
		t.Fatalf("data=%q trunc=%v", rd.Data, rd.Trunc)
	}
}

// TestSFTPOffsetPagination 分块续读：任意大小的文件都能靠 offset 读完（ADR-033）。
//
// 这是"能力天花板"的回归守卫——单块上限存在，但通过翻页能取到文件的每一字节。
func TestSFTPOffsetPagination(t *testing.T) {
	ts := startServer(t)
	i := connect(t, ts, nil)
	const content = "0123456789"
	if _, err := i.Write(context.Background(), types.FileWriteRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads/page.txt",
		Data:            []byte(content),
	}); err != nil {
		t.Fatalf("write: %v", err)
	}

	// 按 4 字节一块翻页，把整个文件拼回来
	var got []byte
	var off int64
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		rd, err := i.Open(context.Background(), types.OpenRequest{
			InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
			Path:            "/srv/uploads/page.txt",
			Offset:          off,
			MaxBytes:        4,
		})
		if err != nil {
			t.Fatalf("open(offset=%d): %v", off, err)
		}
		if rd.Offset != off {
			t.Errorf("offset echo = %d, want %d", rd.Offset, off)
		}
		got = append(got, rd.Data...)
		if !rd.Trunc {
			break
		}
		off += int64(len(rd.Data))
	}
	if string(got) != content {
		t.Fatalf("paged content = %q, want %q", got, content)
	}
}

// TestSFTPRootEscapeRejected 插件侧纵深防御：绝对路径不得越过 root。
func TestSFTPRootEscapeRejected(t *testing.T) {
	ts := startServer(t)
	// 即便宿主被绕过（这里直接调插件），插件也必须拒绝 root 外路径
	i := connect(t, ts, nil)
	_, err := i.Open(context.Background(), types.OpenRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/etc/passwd",
		MaxBytes:        128,
	})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrPathViolation {
		t.Fatalf("code=%v (want PATH_VIOLATION)", err)
	}
}

// TestSFTPHostKeyPinning 配置 host_key 后必须严格校验（未配置时才退化）。
func TestSFTPHostKeyPinning(t *testing.T) {
	ts := startServer(t)
	// 正确主机密钥 → 连接成功
	i := connect(t, ts, map[string]string{"host_key": ts.hostKeyB64})
	if _, err := i.List(context.Background(), types.ListRequest{
		InstanceRequest: types.InstanceRequest{InstanceID: "demo"},
		Path:            "/srv/uploads",
	}); err != nil {
		t.Fatalf("list with pinned host key: %v", err)
	}

	// 错误主机密钥 → 连接失败（防 MITM）
	wrong := base64.StdEncoding.EncodeToString(ssh.MarshalAuthorizedKey(newSigner(t).PublicKey()))
	host, port, _ := net.SplitHostPort(ts.addr)
	i2 := &impl{conns: map[string]*conn{}}
	err := i2.Connect(context.Background(), "demo", types.ConnConfig{
		Params: map[string]string{
			"host": host, "port": port, "user": "loom", "password": "secret",
			"root": "/srv/uploads", "host_key": wrong,
		},
	})
	if err == nil {
		t.Fatal("wrong host key must fail")
	}
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrConnectFailed {
		t.Errorf("code=%v (want CONNECT_FAILED)", err)
	}
}

// TestSFTPMissingCredentials 无认证材料 → CREDENTIAL_NOT_FOUND（fail-closed）。
func TestSFTPMissingCredentials(t *testing.T) {
	i := &impl{conns: map[string]*conn{}}
	err := i.Connect(context.Background(), "demo", types.ConnConfig{
		Params: map[string]string{"host": "127.0.0.1", "user": "loom", "root": "/"},
	})
	pe, ok := err.(*types.PluginError)
	if !ok || pe.Code != types.ErrCredentialNotFound {
		t.Fatalf("code=%v (want CREDENTIAL_NOT_FOUND)", err)
	}
}

// TestManifestContract file 插件 manifest 契约（无 SQL 能力 → 不声明 sql_param）。
func TestManifestContract(t *testing.T) {
	m := manifestJSON()
	if m.Kind != "file" || m.Driver != "sftp" {
		t.Errorf("kind/driver=%s/%s", m.Kind, m.Driver)
	}
	if len(m.Capabilities) != 4 {
		t.Errorf("capabilities=%v", m.Capabilities)
	}
	for _, c := range m.Capabilities {
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("%q missing config_schemas (ADR-016)", c)
		}
	}
}
