package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/gob"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path"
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
	root       string // POSIX 化的绝对目录 = 会话 cwd = instance root（插件前缀因此为 ""）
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
		root:       path.Clean("/" + filepath.ToSlash(dir)),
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
		"root":     ts.root,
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
		"path": ts.root + "/sub/hello.txt",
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
		"path":      ts.root + "/sub/hello.txt",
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
	if rd["truncated"].(bool) {
		t.Error("must not truncate")
	}

	// 列
	lsres, err := i.Invoke(context.Background(), "demo", "file.list", map[string]any{
		"path": ts.root + "/sub",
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
		"path": ts.root + "/sub/hello.txt",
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
		"path": ts.root + "/big.txt",
		"data": "0123456789",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	rdres, err := i.Invoke(context.Background(), "demo", "file.open", map[string]any{
		"path":      ts.root + "/big.txt",
		"max_bytes": int64(4),
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	rd := rdres.(map[string]any)
	data, _ := base64.StdEncoding.DecodeString(rd["data"].(string))
	if string(data) != "0123" || !rd["truncated"].(bool) {
		t.Fatalf("data=%q truncated=%v", data, rd["truncated"])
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
		"path": ts.root + "/page.txt",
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
			"path":      ts.root + "/page.txt",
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
		if !rd["truncated"].(bool) {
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
		"path": ts.root,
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
			"root": ts.root, "host_key": wrong,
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
		"path": ts.root + "/meta.txt", "data": "abc",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}

	lsres, err := i.Invoke(context.Background(), "demo", "file.list", map[string]any{"path": ts.root})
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

	stres, err := i.Invoke(context.Background(), "demo", "file.stat", map[string]any{"path": ts.root + "/meta.txt"})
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
		"path": ts.root + "/a.txt", "data": "x",
	}); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := i.Invoke(context.Background(), "demo", "file.mkdir", map[string]any{"path": ts.root + "/deep/nested"}); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stres, err := i.Invoke(context.Background(), "demo", "file.stat", map[string]any{"path": ts.root + "/deep/nested"})
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if !stres.(map[string]any)["is_dir"].(bool) {
		t.Errorf("mkdir 后 stat 不是目录: %v", stres)
	}

	if _, err := i.Invoke(context.Background(), "demo", "file.rename", map[string]any{
		"from": ts.root + "/a.txt", "to": ts.root + "/deep/b.txt",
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
	// 两种入参形态都要落到同一个权限位（ADR-108）：八进制 600 与十进制 384。
	if runtime.GOOS != "windows" {
		for _, in := range []int64{0o600, 600} {
			if _, err := i.Invoke(context.Background(), "demo", "file.chmod", map[string]any{
				"path": ts.root + "/deep/b.txt", "mode": in,
			}); err != nil {
				t.Fatalf("chmod(mode=%d): %v", in, err)
			}
			st, err := i.Invoke(context.Background(), "demo", "file.stat", map[string]any{"path": ts.root + "/deep/b.txt"})
			if err != nil {
				t.Fatalf("stat after chmod: %v", err)
			}
			if got := st.(map[string]any)["mode"].(int64); got != 0o600 {
				t.Errorf("chmod(mode=%d) 后 mode=%o (want 600)", in, got)
			}
		}
	}
}

// TestRemotePrefix 纯函数：cwd → root 的三种关系各回到该有的前缀。
// 这条逻辑是 v0.1.2 之后的真实修复点：SFTP 请求路径由服务端按**会话 cwd** 解释，
// 而 root 是我们声明的边界——两者不必然相同（home 下的子目录 / chroot）。
// TestFileModeParam 权限位的两种写法都要落到同一个值（ADR-108）：
// 人写八进制的 600/644/0755，机器写十进制的 384/420/493。
func TestFileModeParam(t *testing.T) {
	cases := []struct {
		in   any
		want int64
		ok   bool
	}{
		{int64(600), 0o600, true}, // 八进制自然写法（曾经被当成十进制 600 拒掉）
		{int64(644), 0o644, true},
		{int64(755), 0o755, true},
		{int64(384), 0o600, true}, // 含 8 → 十进制
		{int64(493), 0o755, true}, // 含 9 → 十进制
		{"600", 0o600, true},      // JSON 字符串同义
		{"0755", 0o755, true},
		{"0o644", 0o644, true},
		{float64(600), 0o600, true}, // JSON 数字统一是 float64
		{int64(1000), 0, false},     // 越界
		{"hello", 0, false},
		{nil, 0, false},
	}
	for _, c := range cases {
		got, ok := fileModeParam(map[string]any{"mode": c.in}, "mode")
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("fileModeParam(%#v)=(%o,%v) want (%o,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// TestRemotePrefix 覆盖 root 与会话 cwd 的四种关系。
func TestRemotePrefix(t *testing.T) {
	cases := []struct{ cwd, root, want string }{
		{"/home/loom", "/home/loom/upload", "upload"}, // 真实服务端：home 下的子目录
		{"/home/loom", "/home/loom", ""},              // cwd 就是 root
		{"/", "/upload", "upload"},                    // chroot 会话：cwd "/"
		{"/home/loom", "/data/x", "/data/x"},          // 不在 cwd 之下 → 回退绝对路径
		{"C:\\Users\\x", "C:/Users/x", ""},            // Windows 反斜杠归一化后恒等
	}
	for _, c := range cases {
		if got := remotePrefix(c.cwd, c.root); got != c.want {
			t.Errorf("remotePrefix(%q,%q)=%q want %q", c.cwd, c.root, got, c.want)
		}
	}
}

// TestSFTPRootIsSubdirOfSessionCwd 真线协议：root 与会话 cwd 不同时能力仍然可用。
// 之前插件只发相对路径（隐含假设 cwd==root），真实 sshd 上全部能力报
// "file does not exist" / "permission denied"（CI e2e-file 首次运行即暴露，09 §8.31）。
func TestSFTPRootIsSubdirOfSessionCwd(t *testing.T) {
	ts := startServer(t)
	jail := filepath.Join(ts.dir, "jail")
	if err := os.MkdirAll(jail, 0o755); err != nil {
		t.Fatal(err)
	}
	root := path.Clean("/" + filepath.ToSlash(jail))
	i := connect(t, ts, map[string]string{"root": root})

	if _, err := i.Invoke(context.Background(), "demo", "file.write", map[string]any{
		"path": root + "/sub/hello.txt", "data": "jailed",
	}); err != nil {
		t.Fatalf("write under sub-root: %v", err)
	}
	onDisk := filepath.Join(jail, "sub", "hello.txt")
	if b, err := os.ReadFile(onDisk); err != nil || string(b) != "jailed" {
		t.Fatalf("文件没落在 root 内：%v %q（cwd 与 root 不同时前缀算错了）", err, string(b))
	}
	// 越界仍然拒绝
	if _, err := i.Invoke(context.Background(), "demo", "file.list", map[string]any{
		"path": ts.root,
	}); err != nil {
		if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrPathViolation {
			t.Errorf("root 之外应 PATH_VIOLATION，得到 %v", err)
		}
	} else {
		t.Error("root 之外的路径应当被拒绝")
	}
}

// startServerPubKey 起一个**只认公钥**的真实 sshd（同一个真线协议 + sftp.NewServer jail），
// 用来验 `private_key` 这条认证路径——CI 的 e2e-file 用的是 atmoz/sftp 的口令认证，
// 私钥路径此前只有"读文件失败/解析失败"的负向断言，没有一次真的用私钥登进去。
func startServerPubKey(t *testing.T, authorized ssh.PublicKey) *testServer {
	t.Helper()
	dir := t.TempDir()
	signer := newSigner(t)
	want := authorized.Marshal()

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == "loom" && bytes.Equal(key.Marshal(), want) {
				return nil, nil
			}
			return nil, fmt.Errorf("unknown public key for %q", c.User())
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
		root:       path.Clean("/" + filepath.ToSlash(dir)),
		hostKeyB64: base64.StdEncoding.EncodeToString(ssh.MarshalAuthorizedKey(signer.PublicKey())),
	}
}

// writeOpenSSHKey 把私钥写成 OpenSSH PEM（与用户 `ssh-keygen -t ed25519` 的产物同形）。
func writeOpenSSHKey(t *testing.T, dir string) (string, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	p := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(p, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	pubKey, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return p, pubKey
}

// TestSFTPPrivateKeyAuth 私钥认证端到端：只给 private_key（不给口令）也能登进真 sshd 并干活。
func TestSFTPPrivateKeyAuth(t *testing.T) {
	keyDir := t.TempDir()
	keyPath, pubKey := writeOpenSSHKey(t, keyDir)
	ts := startServerPubKey(t, pubKey)
	i := connect(t, ts, map[string]string{"password": "", "private_key": keyPath})

	if _, err := i.Invoke(context.Background(), "demo", "file.mkdir", map[string]any{
		"path": ts.root + "/bykey",
	}); err != nil {
		t.Fatalf("mkdir with private key: %v", err)
	}
	if st, err := os.Stat(filepath.Join(ts.dir, "bykey")); err != nil || !st.IsDir() {
		t.Fatalf("服务端没建出目录: %v", err)
	}
}

// TestSFTPPrivateKeyRejected 私钥不匹配 → CONNECT_FAILED（服务端真的拒了，不是本地短路）。
func TestSFTPPrivateKeyRejected(t *testing.T) {
	_, serverPub := writeOpenSSHKey(t, t.TempDir())
	ts := startServerPubKey(t, serverPub)
	// 客户端用另一把钥匙
	clientKeyPath, _ := writeOpenSSHKey(t, t.TempDir())

	i := &impl{conns: map[string]*conn{}}
	host, port, err := net.SplitHostPort(ts.addr)
	if err != nil {
		t.Fatal(err)
	}
	err = i.Connect(context.Background(), "demo", types.ConnConfig{Params: map[string]string{
		"host": host, "port": port, "user": "loom", "root": ts.root,
		"private_key": clientKeyPath,
	}})
	if err == nil {
		t.Fatal("错钥匙不该连上")
	}
	if pe, ok := err.(*types.PluginError); !ok || pe.Code != types.ErrConnectFailed {
		t.Fatalf("应 CONNECT_FAILED，实得 %#v", err)
	}
}
