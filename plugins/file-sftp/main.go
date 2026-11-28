// Command loom-plugin-file-sftp 是 SFTP 文件插件（M3 第一方驱动）。
//
// 能力：file.list / file.open / file.write / file.delete（manifest 不声明 guard.sql_param：
// file 能力无 SQL 文法；root 边界由宿主 guard 做语法层校验，05 §1.7）。
//
// 安全模型（05 §1.5/§1.7）：
//   - SFTP 协议层**没有**"只读连接"开关，因此写保护是：宿主 paths 策略（第一道）+
//     插件内 `WriteAllowed==false` 拒绝写（第二道）+ 服务端 chroot/jail（唯一物理防线，
//     文档 MUST：§3.4）；
//   - 插件把宿主归一化后的绝对路径**折回 root 相对路径**再发给服务端，使服务端 jail
//     的工作目录语义生效（避免绝对路径直通）。
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/loom-cli/loom-sdk/plugin"
	"github.com/loom-cli/loom-sdk/types"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	kind       = "file"
	driver     = "sftp"
	version    = "0.1.0"
	sdkVersion = "0.1.0"
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"`
	Guard         guardDecl                  `json:"guard"`
}

type guardDecl struct {
	SQLParam string `json:"sql_param"`
	Dialect  string `json:"dialect,omitempty"`
}

// conn 是单 instance 的 SFTP 会话。
type conn struct {
	ssh          *ssh.Client
	client       *sftp.Client
	root         string // 远端根（instance config root）
	writeAllowed bool
}

// impl 是 file 能力实现（通配实例 "*"；per-instance 会话表自管，ADR-010）。
type impl struct {
	mu    sync.Mutex
	conns map[string]*conn
}

// Connect 建立 per-instance SFTP 会话（幂等可重入）。
//
// 连接参数（ADR-018：instance.config 平面化进 Params）：
//
//	host / port / user / root   基本寻址
//	password / private_key      认证（私钥路径，推荐；password 亦可经 credentials）
//	host_key                    可选：base64 的 authorized_keys 单行，配置后校验收端主机密钥
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	p := cfg.Params
	host := p["host"]
	if host == "" {
		// 兼容 dsn 形态 "user@host:port"（instance config 的 dsn 键）
		host = cfg.DSN
	}
	if host == "" {
		return types.E(types.ErrBadArgument, "file-sftp: host 必须配置（instance config host 或 dsn）")
	}
	port := p["port"]
	if port == "" {
		port = "22"
	}
	user := p["user"]
	if user == "" {
		user = os.Getenv("USERNAME")
		if user == "" {
			user = "anonymous"
		}
	}
	root := p["root"]
	if root == "" {
		root = "/"
	}

	auths := []ssh.AuthMethod{}
	if keyPath := p["private_key"]; keyPath != "" {
		b, err := os.ReadFile(keyPath)
		if err != nil {
			return types.E(types.ErrCredentialNotFound, "file-sftp: 读取 private_key 失败: "+err.Error())
		}
		signer, err := ssh.ParsePrivateKey(b)
		if err != nil {
			return types.E(types.ErrCredentialNotFound, "file-sftp: 解析 private_key 失败: "+err.Error())
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if pw := p["password"]; pw != "" {
		auths = append(auths, ssh.Password(pw))
	}
	if len(auths) == 0 {
		return types.E(types.ErrCredentialNotFound,
			"file-sftp: 需要 private_key 或 password（credentials 解析后经 ConnConfig.Params 传入）")
	}

	hostKeyCb, err := hostKeyCallback(p["host_key"])
	if err != nil {
		return err
	}
	sc := &ssh.ClientConfig{
		User:            user,
		Auth:            auths,
		HostKeyCallback: hostKeyCb,
		Timeout:         cfg.Timeout,
	}
	addr := host
	if !strings.Contains(addr, ":") {
		addr = host + ":" + port
	}
	sshCl, err := ssh.Dial("tcp", addr, sc)
	if err != nil {
		return types.E(types.ErrConnectFailed, "file-sftp: ssh dial "+addr+" 失败: "+err.Error())
	}
	cl, err := sftp.NewClient(sshCl)
	if err != nil {
		_ = sshCl.Close()
		return types.E(types.ErrConnectFailed, "file-sftp: sftp 子系统握手失败: "+err.Error())
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conns[instanceID]; ok {
		_ = old.client.Close()
		_ = old.ssh.Close()
	}
	i.conns[instanceID] = &conn{
		ssh:          sshCl,
		client:       cl,
		root:         path.Clean("/" + strings.ReplaceAll(root, "\\", "/")),
		writeAllowed: cfg.WriteAllowed,
	}
	return nil
}

// hostKeyCallback 配置了 host_key 则严格校验；未配置时退化为不校验并说明风险。
//
// 生产必须配置（或在服务端侧用 chroot + 只读角色收敛影响面，05 §3.4）。
func hostKeyCallback(b64 string) (ssh.HostKeyCallback, error) {
	if b64 == "" {
		return ssh.InsecureIgnoreHostKey(), nil
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, "file-sftp: host_key 不是合法 base64: "+err.Error())
	}
	pk, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, "file-sftp: host_key 解析失败: "+err.Error())
	}
	return ssh.FixedHostKey(pk), nil
}

// get 取 instance 会话（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) get(instanceID string) (*conn, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.conns[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "file-sftp: no session for instance "+instanceID)
	}
	return c, nil
}

// rel 把宿主归一化后的绝对路径折回 root 相对路径（并二次拒绝越界）。
//
// 宿主已做语法层校验（05 §1.7）；这里是插件侧纵深防御——恶意/异常输入不得
// 借绝对路径直通服务端（远端 root 之外的路径）。
func (c *conn) rel(p string) (string, error) {
	pp := path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	if pp == c.root {
		return ".", nil
	}
	prefix := c.root
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if !strings.HasPrefix(pp, prefix) {
		return "", types.E(types.ErrPathViolation,
			"file-sftp: path 越界（root="+c.root+" target="+pp+"，05 §1.7）")
	}
	rel := strings.TrimPrefix(pp, prefix)
	if rel == "" || strings.HasPrefix(rel, "..") {
		return "", types.E(types.ErrPathViolation, "file-sftp: path 越界: "+pp)
	}
	return rel, nil
}

// List 列目录。
func (i *impl) List(ctx context.Context, req types.ListRequest) (*types.ListResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(req.Path)
	if err != nil {
		return nil, err
	}
	infos, err := c.client.ReadDir(rel)
	if err != nil {
		return nil, fsErr("list", req.Path, err)
	}
	out := &types.ListResult{Entries: []types.Entry{}}
	for _, fi := range infos {
		out.Entries = append(out.Entries, types.Entry{
			Name:    fi.Name(),
			IsDir:   fi.IsDir(),
			Size:    fi.Size(),
			ModTime: fi.ModTime(),
		})
	}
	return out, nil
}

// Open 读文件（内容截断到 MaxBytes，05 §3.6）。
func (i *impl) Open(ctx context.Context, req types.OpenRequest) (*types.ReadResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(req.Path)
	if err != nil {
		return nil, err
	}
	f, err := c.client.Open(rel)
	if err != nil {
		return nil, fsErr("open", req.Path, err)
	}
	defer f.Close()

	limit := int64(req.MaxBytes)
	if limit <= 0 {
		limit = 1 << 20 // 05 §3.6 默认 1MB
	}
	// 多读 1 字节用于判定截断
	buf, rerr := io.ReadAll(io.LimitReader(f, limit+1))
	if rerr != nil {
		return nil, fsErr("read", req.Path, rerr)
	}
	res := &types.ReadResult{}
	if int64(len(buf)) > limit {
		res.Data = buf[:limit]
		res.Trunc = true
	} else {
		res.Data = buf
	}
	return res, nil
}

// Write 写文件（宿主策略已放行；WriteAllowed=false 时拒绝，05 §1.5）。
func (i *impl) Write(ctx context.Context, req types.FileWriteRequest) (*types.WriteResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if !c.writeAllowed {
		return nil, types.E(types.ErrReadOnlyViolation,
			"file-sftp: write denied (WriteAllowed=false; SFTP 无连接级只读，依赖策略+插件双重校验)")
	}
	rel, err := c.rel(req.Path)
	if err != nil {
		return nil, err
	}
	if dir := path.Dir(rel); dir != "." && dir != "/" {
		_ = c.client.MkdirAll(dir)
	}
	f, err := c.client.Create(rel)
	if err != nil {
		return nil, fsErr("create", req.Path, err)
	}
	n, werr := f.Write(req.Data)
	cerr := f.Close()
	if werr != nil {
		return nil, fsErr("write", req.Path, werr)
	}
	if cerr != nil {
		return nil, fsErr("close", req.Path, cerr)
	}
	return &types.WriteResult{Affected: n}, nil
}

// Delete 删除文件。
func (i *impl) Delete(ctx context.Context, req types.DeleteRequest) (*types.EmptyResult, error) {
	c, err := i.get(req.InstanceID)
	if err != nil {
		return nil, err
	}
	if !c.writeAllowed {
		return nil, types.E(types.ErrReadOnlyViolation,
			"file-sftp: delete denied (WriteAllowed=false)")
	}
	rel, err := c.rel(req.Path)
	if err != nil {
		return nil, err
	}
	if err := c.client.Remove(rel); err != nil {
		return nil, fsErr("delete", req.Path, err)
	}
	return &types.EmptyResult{}, nil
}

// Close 关闭 per-instance 会话。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if c, ok := i.conns[instanceID]; ok {
		_ = c.client.Close()
		_ = c.ssh.Close()
		delete(i.conns, instanceID)
	}
	return nil
}

// fsErr 把文件系统错误规整为稳定 code。
func fsErr(op, p string, err error) error {
	if os.IsNotExist(err) {
		return types.E(types.ErrGeneric, "file-sftp: "+op+" "+p+": not found")
	}
	return types.E(types.ErrGeneric, "file-sftp: "+op+" "+p+" 失败: "+err.Error())
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		b, err := json.Marshal(manifestJSON())
		if err != nil {
			fmt.Fprintln(os.Stderr, "manifest marshal:", err)
			os.Exit(1)
		}
		fmt.Println(string(b))
		return
	}
	plugin.Serve(plugin.Meta{Kind: kind, Driver: driver, Version: version, SDKVersion: sdkVersion},
		map[string]any{"*": &impl{conns: map[string]*conn{}}})
}

// manifestJSON 是 manifest 的唯一来源。
func manifestJSON() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
			"file.list", "file.open", "file.write", "file.delete",
		},
		ConfigSchemas: map[string]json.RawMessage{
			"file.list": json.RawMessage(`{
				"type": "object",
				"properties": { "path": { "type": "string", "description": "root 内目录路径" } },
				"additionalProperties": false
			}`),
			"file.open": json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"properties": {
					"path":      { "type": "string", "description": "root 内文件路径" },
					"max_bytes": { "type": "integer", "minimum": 1, "maximum": 16777216, "default": 1048576 }
				},
				"additionalProperties": false
			}`),
			"file.write": json.RawMessage(`{
				"type": "object",
				"required": ["path", "data"],
				"properties": {
					"path": { "type": "string" },
					"data": { "type": "string", "maxLength": 16777216 }
				},
				"additionalProperties": false
			}`),
			"file.delete": json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"properties": { "path": { "type": "string" } },
				"additionalProperties": false
			}`),
		},
		// file 能力无 SQL 文法：guard.sql_param 留空（04 §3 条款 5：无 SQL 的能力不需声明）
		Guard: guardDecl{},
	}
}
