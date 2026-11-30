package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/gob"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/waylondev/loom/sdk/types"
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
	wres, err := i.Invoke(context.Background(), "demo", "file.write", map[string]any{
		"path": "/srv/uploads/sub/hello.txt",
		"data": "hello sftp",
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	if wres.(map[string]any)["affected"] != len("hello sftp") {
		t.Errorf("affected=%v", wres.(map[string]any)["affected"])
	}
	// 真的落到服务端工作目录
	onDisk := filepath.Join(ts.dir, "sub", "hello.txt")
	if b, err := os.ReadFile(onDisk); err != nil || string(b) != "hello sftp" {
		t.Fatalf("server-side file: %v %q", err, string(b))
	}

	// 读
	rdres, err := i.Invoke(context.Background(), "demo", "file.open", map[string]any{
		"path":      "/srv/uploads/sub/hello.txt",
		"max_bytes": int64(1024),
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	rd := rdres.(map[string]any)
	data, _ := base64.StdEncoding.DecodeString(rd["data"].(string))
	if string(data) != "hello sftp" {
		t.Errorf("data=%q", data)
	}
	if rd["trunc"].(bool) {
		t.Error("must not truncate")
	}

	// 列
	lsres, err := i.Invoke(context.Background(), "demo", "file.list", map[string]any{
		"path": "/srv/uploads/sub",
	})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries := lsres.(map[string]any)["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["name"] != "hello.txt" || entries[0].(map[string]any)["is_dir"].(bool) {
		t.Fatalf("entries=%+v", entries)
	}

	// 删
	if _, err := i.Invoke(context.Background(), "demo", "file.delete", map[string]any{
		"path": "/srv/uploads/sub/hello.txt",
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
	if _, err := i.Invoke(context.Background(), "demo", "file.write", map[string]any{
		"path": "/srv/uploads/big.txt",
		"data": "0123456789",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	rdres, err := i.Invoke(context.Background(), "demo", "file.open", map[string]any{
		"path":      "/srv/uploads/big.txt",
		"max_bytes": int64(4),
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	rd := rdres.(map[string]any)
	data, _ := base64.StdEncoding.DecodeString(rd["data"].(string))
	if string(data) != "0123" || !rd["trunc"].(bool) {
		t.Fatalf("data=%q trunc=%v", data, rd["trunc"])
	}
}

// TestSFTPOffsetPagination 分块续读：任意大小的文件都能靠 offset 读完（ADR-033）。
//
// 这是"能力天花板"的回归守卫——单块上限存在，但通过翻页能取到文件的每一字节。
func TestSFTPOffsetPagination(t *testing.T) {
	ts := startServer(t)
	i := connect(t, ts, nil)
	const content = "0123456789"
	if _, err := i.Invoke(context.Background(), "demo", "file.write", map[string]any{
		"path": "/srv/uploads/page.txt",
		"data": content,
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
		rdres, err := i.Invoke(context.Background(), "demo", "file.open", map[string]any{
			"path":      "/srv/uploads/page.txt",
			"offset":    off,
			"max_bytes": int64(4),
		})
		if err != nil {
			t.Fatalf("open(offset=%d): %v", off, err)
		}
		rd := rdres.(map[string]any)
		if rd["offset"] != off {
			t.Errorf("offset echo = %v, want %d", rd["offset"], off)
		}
		data, _ := base64.StdEncoding.DecodeString(rd["data"].(string))
		got = append(got, data...)
		if !rd["trunc"].(bool) {
			break
		}
		off += int64(len(data))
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
	_, err := i.Invoke(context.Background(), "demo", "file.open", map[string]any{
		"path":      "/etc/passwd",
		"max_bytes": int64(128),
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
	if _, err := i.Invoke(context.Background(), "demo", "file.list", map[string]any{
		"path": "/srv/uploads",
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
	if len(m.Capabilities) != 8 {
		t.Errorf("capabilities=%v", m.Capabilities)
	}
	// rename 两个路径参数都在 root 内（ADR-045：一条能力可声明多个边界参数）。
	seenFrom, seenTo := false, false
	for _, b := range m.Boundaries {
		if b.Capability == "file.rename" && b.Param == "from" && b.Source == "root" {
			seenFrom = true
		}
		if b.Capability == "file.rename" && b.Param == "to" && b.Source == "root" {
			seenTo = true
		}
	}
	if !seenFrom || !seenTo {
		t.Errorf("rename 的 from/to 都要声明 root 边界：%+v", m.Boundaries)
	}
	for _, c := range m.Capabilities {
		if _, ok := m.ConfigSchemas[c]; !ok {
			t.Errorf("%q missing config_schemas (ADR-016)", c)
		}
		if _, ok := m.OutputSchemas[c]; !ok {
			t.Errorf("%q missing output_schemas (ADR-041)", c)
		}
	}
}

// ---- 出参 wire 安全 + 结构变更能力（2026-11-30） ----

// assertGobSafe 证明出参能被 gob 编码，即"能真的跨 RPC 回到宿主"。
// 为什么非测不可：time.Time 这类结构体塞进 map[string]any 时，本地断言全绿，
// 只有 gob 编码端会报 "type not registered for interface: time.Time"，宿主侧只看到
// "reading body unexpected EOF"（v0.1.2 的 mq 出参就栽在这里）。
func assertGobSafe(t *testing.T, v any) {
	t.Helper()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		t.Fatalf("出参无法跨 wire: %v（结构体需映射成 JSON 友好值，04 §4.2）", err)
	}
}

func TestListAndStatModTimeIsWireSafe(t *testing.T) {
	ts := startServer(t)
	i := connect(t, ts, nil)
	if _, err := i.Invoke(context.Background(), "demo", "file.write", map[string]any{
		"path": "/srv/uploads/meta.txt", "data": "abc",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}

	lsres, err := i.Invoke(context.Background(), "demo", "file.list", map[string]any{"path": "/srv/uploads"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	assertGobSafe(t, lsres)
	entries := lsres.(map[string]any)["entries"].([]any)
	if len(entries) == 0 {
		t.Fatal("entries 为空")
	}
	mt, ok := entries[0].(map[string]any)["mod_time"].(string)
	if !ok || mt == "" {
		t.Fatalf("list mod_time=%v（want 非空 RFC3339 字符串）", entries[0])
	}
	if _, err := time.Parse(time.RFC3339Nano, mt); err != nil {
		t.Errorf("list mod_time 不是 RFC3339Nano: %q (%v)", mt, err)
	}

	stres, err := i.Invoke(context.Background(), "demo", "file.stat", map[string]any{"path": "/srv/uploads/meta.txt"})
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	assertGobSafe(t, stres)
	st := stres.(map[string]any)
	if st["size"].(int64) != 3 || st["name"].(string) != "meta.txt" {
		t.Errorf("stat=%v", st)
	}
	if _, err := time.Parse(time.RFC3339Nano, st["mod_time"].(string)); err != nil {
		t.Errorf("stat mod_time 不是 RFC3339Nano: %q (%v)", st["mod_time"], err)
	}
}

func TestStructureOpsOnRealServer(t *testing.T) {
	ts := startServer(t)
	i := connect(t, ts, nil)
	if _, err := i.Invoke(context.Background(), "demo", "file.write", map[string]any{
		"path": "/srv/uploads/a.txt", "data": "x",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := i.Invoke(context.Background(), "demo", "file.mkdir", map[string]any{"path": "/srv/uploads/deep/nested"}); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stres, err := i.Invoke(context.Background(), "demo", "file.stat", map[string]any{"path": "/srv/uploads/deep/nested"})
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if !stres.(map[string]any)["is_dir"].(bool) {
		t.Errorf("mkdir 后 stat 不是目录: %v", stres)
	}

	if _, err := i.Invoke(context.Background(), "demo", "file.rename", map[string]any{
		"from": "/srv/uploads/a.txt", "to": "/srv/uploads/deep/b.txt",
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ts.dir, "a.txt")); !os.IsNotExist(err) {
		t.Errorf("rename 后旧路径仍在: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(ts.dir, "deep", "b.txt")); err != nil || string(b) != "x" {
		t.Fatalf("rename 后新路径内容: %v %q", err, string(b))
	}

	// chmod 的语义依赖宿主 OS：Windows 上 POSIX 权限位不可用，只在类 Unix 上断言。
	if runtime.GOOS != "windows" {
		if _, err := i.Invoke(context.Background(), "demo", "file.chmod", map[string]any{
			"path": "/srv/uploads/deep/b.txt", "mode": int64(0o600),
		}); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		st, err := i.Invoke(context.Background(), "demo", "file.stat", map[string]any{"path": "/srv/uploads/deep/b.txt"})
		if err != nil {
			t.Fatalf("stat after chmod: %v", err)
		}
		if got := st.(map[string]any)["mode"].(int64); got != 0o600 {
			t.Errorf("mode=%o (want 600)", got)
		}
	}
}
