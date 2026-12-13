// Command loom-plugin-file-sftp 是 SFTP 文件插件（M3 第一方驱动）。
//
// 能力：file.list / file.open / file.write / file.delete / file.stat / file.rename / file.mkdir / file.chmod。
//
// 边界模型：
//   - root 边界由宿主做语法层归一化（instance 的 root 字段）；
//   - 权限由 SFTP 账号与服务端 chroot/jail 决定（唯一物理防线）——
//     插件与宿主都不做二次授权判定；
//   - 插件把宿主归一化后的绝对路径**折回 root 相对路径**再发给服务端，使服务端 jail
//     的工作目录语义生效（避免绝对路径直通）。
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
	"golang.org/x/crypto/ssh"
)

const (
	kind       = "file"
	driver     = "sftp"
	version    = "0.3.3"
	sdkVersion = types.SDKVersion // ADR-041：元驱动能力模型（Handler + 通用 Invoke）
)

// manifest 与 internal/registry.Manifest 的 json 标签一致（04 §3）。
type manifest struct {
	Kind          string                     `json:"kind"`
	Driver        string                     `json:"driver"`
	Version       string                     `json:"version"`
	SDKVersion    string                     `json:"sdk_version"`
	Capabilities  []string                   `json:"capabilities"`
	ConfigSchemas map[string]json.RawMessage `json:"config_schemas,omitempty"` // ADR-016：能力 → draft-07 入参 schema
	OutputSchemas map[string]json.RawMessage `json:"output_schemas,omitempty"` // ADR-041：能力 → draft-07 出参 schema
	// ADR-043：写路径与声明式边界由插件自述（宿主只做机制）。
	WriteCapabilities []string        `json:"write_capabilities,omitempty"`
	Boundaries        []manifestBound `json:"boundaries,omitempty"`
}

// manifestBound 是 manifest 里的一条边界声明（ADR-043）；结构与宿主 registry.Boundary 对齐。
type manifestBound struct {
	Capability string `json:"capability,omitempty"`
	Param      string `json:"param"`
	Source     string `json:"source"`
}

// conn 是单 instance 的 SFTP 会话。
//
// prefix 是"会话初始目录 → instance root"的路径前缀：SFTP 的请求路径由服务端
// 按会话 cwd 解释，而 root 只是我们对 instance 的边界声明，两者不必然相同
// （真实服务端 cwd 常是用户 home，root 是 home 下的子目录；chroot 场景 cwd 是 "/"）。
// 因此每条能力的路径都必须是 prefix + root 内相对路径，不能光用相对路径。
type conn struct {
	ssh    *ssh.Client
	client *sftp.Client
	root   string // 远端根（instance config root）
	prefix string // 从会话 cwd 到 root 的前缀（""=cwd 就是 root；绝对=无法相对化时回退）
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
		return types.E(types.ErrBadArgument, "host 必须配置（instance config host 或 dsn）")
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
			return types.E(types.ErrCredentialNotFound, err.Error())
		}
		signer, err := ssh.ParsePrivateKey(b)
		if err != nil {
			return types.E(types.ErrCredentialNotFound, err.Error())
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if pw := p["password"]; pw != "" {
		auths = append(auths, ssh.Password(pw))
	}
	if len(auths) == 0 {
		return types.E(types.ErrCredentialNotFound,
			"需要 private_key 或 password（credentials 解析后经 ConnConfig.Params 传入）")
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
		return types.E(types.ErrConnectFailed, err.Error())
	}
	cl, err := sftp.NewClient(sshCl)
	if err != nil {
		_ = sshCl.Close()
		return types.E(types.ErrConnectFailed, err.Error())
	}
	// 会话 cwd 决定服务端如何解释请求路径；取不到就 fail-closed——
	// 猜一个 cwd 会让后续每条能力都跑在"可能越界"的路径上（I8 同理）。
	wd, werr := cl.Getwd()
	if werr != nil {
		_ = cl.Close()
		_ = sshCl.Close()
		return types.E(types.ErrConnectFailed, werr.Error())
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conns[instanceID]; ok {
		_ = old.client.Close()
		_ = old.ssh.Close()
	}
	rootClean := path.Clean("/" + strings.ReplaceAll(root, "\\", "/"))
	i.conns[instanceID] = &conn{
		ssh:    sshCl,
		client: cl,
		root:   rootClean,
		prefix: remotePrefix(wd, rootClean),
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
		return nil, types.E(types.ErrBadArgument, err.Error())
	}
	pk, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, err.Error())
	}
	return ssh.FixedHostKey(pk), nil
}

// get 取 instance 会话（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) get(instanceID string) (*conn, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.conns[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no session for instance "+instanceID)
	}
	return c, nil
}

// rel 把宿主归一化后的绝对路径折回 root 内相对路径（并二次拒绝越界），
// 再拼上"会话 cwd → root"前缀，得到服务端请求路径。
//
// 宿主已做语法层校验（05 §1.7）；这里是插件侧纵深防御——恶意/异常输入不得
// 借绝对路径直通服务端（远端 root 之外的路径）。
func (c *conn) rel(p string) (string, error) {
	pp := path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	rel := ""
	switch {
	case pp == c.root:
		rel = ""
	default:
		prefix := c.root
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if !strings.HasPrefix(pp, prefix) {
			return "", types.E(types.ErrPathViolation,
				"path 越界（root="+c.root+" target="+pp+"，05 §1.7）")
		}
		rel = strings.TrimPrefix(pp, prefix)
		if rel == "" || strings.HasPrefix(rel, "..") {
			return "", types.E(types.ErrPathViolation, "path 越界: "+pp)
		}
	}
	if rel == "" {
		if c.prefix == "" {
			return ".", nil
		}
		return c.prefix, nil
	}
	return path.Join(c.prefix, rel), nil
}

// remotePrefix 计算"会话 cwd → root"的前缀，两个参数都是 POSIX 化的绝对路径。
//
// 三种情况：
//   - root 在 cwd 之下 → 相对前缀（真实服务端 cwd 是 home、root 是 home 下子目录时最常见）；
//   - cwd 就是 root（或被 chroot 到 root）→ ""；
//   - root 不在 cwd 之下 → 回退成 root 的绝对路径（POSIX 服务端可解释；Windows 上
//     这种组合本就不成立，单测里 cwd 与 root 恒等，不会走到这里）。
func remotePrefix(cwd, root string) string {
	cwd = path.Clean("/" + strings.ReplaceAll(cwd, "\\", "/"))
	root = path.Clean("/" + strings.ReplaceAll(root, "\\", "/"))
	if root == cwd {
		return ""
	}
	base := cwd
	if base == "/" {
		// cwd 是根时不能拼成 "//"，否则下面的前缀判断永远失败（chroot 会话就是这种）。
		return strings.TrimPrefix(root, "/")
	}
	if strings.HasPrefix(root, base+"/") {
		return strings.TrimPrefix(root, base+"/")
	}
	return root
}

// Invoke 按能力名分派（ADR-041 元驱动：Handler 唯一能力入口）。
//
// instanceID 是路由键（哪个实例）；params 键名与 manifest 入参 schema 一致
// （path / offset / max_bytes / data）。能力未实现 → SERVICE_NOT_AVAILABLE。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	switch capability {
	case "file.list":
		return i.list(ctx, instanceID, params)
	case "file.open":
		return i.open(ctx, instanceID, params)
	case "file.write":
		return i.write(ctx, instanceID, params)
	case "file.delete":
		return i.del(ctx, instanceID, params)
	case "file.stat":
		return i.stat(ctx, instanceID, params)
	case "file.rename":
		return i.rename(ctx, instanceID, params)
	case "file.mkdir":
		return i.mkdir(ctx, instanceID, params)
	case "file.chmod":
		return i.chmod(ctx, instanceID, params)
	default:
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
}

// strParam 取字符串参数（缺省返回 ""）。
func strParam(params map[string]any, key string) string {
	v, _ := params[key].(string)
	return v
}

// modTime 把时间转成 wire 安全的字符串（04 §4.2：结构体不上 wire）。
// time.Time 进 map[string]any 会在 gob 编码端直接失败（"type not registered"），
// 宿主只能看到 "unexpected EOF"——所以出口一律是 RFC3339Nano 字符串。
func modTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// int64Param 取整数参数（缺省返回 0）。
func int64Param(params map[string]any, key string) int64 {
	switch t := params[key].(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		return int64(t)
	default:
		return 0
	}
}

// fileModeParam 解析权限位（ADR-108）。
//
// 老口径只收十进制 0..511，于是 `--mode 600`（人写八进制的自然写法）被当成
// 十进制 600 拒掉，必须写 384 才过——把"权限位是八进制"这件行业常识丢给了调用方。
// 现在的读法按 chmod 的通行惯例：**数字默认按八进制读**（600→0o600、644→0o644、
// 0755→0o755）；数字里出现 8/9（384、493）或显式 `0o` 前缀时按字面进制，
// 这样十进制写法仍可用。两种写法最终都必须在 0..0777 之内。
func fileModeParam(params map[string]any, key string) (int64, bool) {
	var s string
	switch t := params[key].(type) {
	case string:
		s = strings.TrimSpace(t)
	case int64:
		s = strconv.FormatInt(t, 10)
	case int:
		s = strconv.Itoa(t)
	case float64:
		s = strconv.FormatInt(int64(t), 10)
	default:
		return 0, false
	}
	if s == "" {
		return 0, false
	}
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	base := 8
	switch {
	case strings.HasPrefix(s, "0o"), strings.HasPrefix(s, "0O"):
		base, s = 8, s[2:]
	case strings.HasPrefix(s, "0d"), strings.HasPrefix(s, "0D"):
		base, s = 10, s[2:]
	case !octalDigits(s):
		base = 10
	}
	v, err := strconv.ParseInt(s, base, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		v = -v
	}
	if v < 0 || v > 0o777 {
		return 0, false
	}
	return v, true
}

// octalDigits 判断"整串都是八进制数字"（权限位最多 4 位：0777）。
func octalDigits(s string) bool {
	if s == "" || len(s) > 4 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '7' {
			return false
		}
	}
	return true
}

// list 列目录。
func (i *impl) list(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	p := strParam(params, "path")
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(p)
	if err != nil {
		return nil, err
	}
	infos, err := c.client.ReadDir(rel)
	if err != nil {
		return nil, fsErr("list", p, err)
	}
	entries := []any{}
	for _, fi := range infos {
		entries = append(entries, map[string]any{
			"name":     fi.Name(),
			"is_dir":   fi.IsDir(),
			"size":     fi.Size(),
			"mod_time": modTime(fi.ModTime()),
		})
	}
	return map[string]any{"entries": entries}, nil
}

// open 从 Offset 起读一块（≤ MaxBytes）。大文件靠 Offset 翻页读完（ADR-033）。
func (i *impl) open(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	p := strParam(params, "path")
	if p == "" {
		return nil, types.E(types.ErrBadArgument, "path 必须提供")
	}
	offset := int64Param(params, "offset")
	limit := int64Param(params, "max_bytes")
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(p)
	if err != nil {
		return nil, err
	}
	f, err := c.client.Open(rel)
	if err != nil {
		return nil, fsErr("open", p, err)
	}
	defer f.Close()

	// 定位交给三方库（ADR-033：Seek 归 pkg/sftp，插件只做语义翻译）
	if offset > 0 {
		if _, serr := f.Seek(offset, io.SeekStart); serr != nil {
			return nil, fsErr("seek", p, serr)
		}
	}

	if limit <= 0 {
		limit = 1 << 20 // 05 §3.6 默认 1MB
	}
	// 多读 1 字节用于判定截断
	buf, rerr := io.ReadAll(io.LimitReader(f, limit+1))
	if rerr != nil {
		return nil, fsErr("read", p, rerr)
	}
	res := map[string]any{"offset": offset, "encoding": "base64"}
	// 文件总字节数（Stat 与本次 Open 共用同一会话，代价是一次 stat，不额外建连接）。
	// agent 只看信封就要能算"还差多少"，不必再发一次 file.stat。
	var total int64 = -1
	if st, serr := f.Stat(); serr == nil {
		total = st.Size()
	}
	res["bytes_total"] = total
	if int64(len(buf)) > limit {
		res["data"] = base64.StdEncoding.EncodeToString(buf[:limit])
		res["truncated"] = true
		// 与 http/db 同一标准（ADR-090/091）：截断必须自己说出来，并给出取全量的办法。
		res["warnings"] = []string{fmt.Sprintf(
			"内容被截断：本次只返回 offset=%d 起的 %d 字节（max_bytes=%d），文件共 %d 字节；"+
				"提高 --max-bytes 或按 offset=%d 继续翻页（单次上限 16 MiB）",
			offset, limit, limit, total, offset+limit)}
	} else {
		res["data"] = base64.StdEncoding.EncodeToString(buf)
		res["truncated"] = false
	}
	return res, nil
}

// write 写文件。
func (i *impl) write(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	p := strParam(params, "path")
	if p == "" {
		return nil, types.E(types.ErrBadArgument, "path 必须提供")
	}
	// data 就是原文（ADR-099：宿主不替用户转码，写什么就写什么）。
	data := strParam(params, "data")
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(p)
	if err != nil {
		return nil, err
	}
	if dir := path.Dir(rel); dir != "." && dir != "/" {
		_ = c.client.MkdirAll(dir)
	}
	f, err := c.client.Create(rel)
	if err != nil {
		return nil, fsErr("create", p, err)
	}
	n, werr := f.Write([]byte(data))
	cerr := f.Close()
	if werr != nil {
		return nil, fsErr("write", p, werr)
	}
	if cerr != nil {
		return nil, fsErr("close", p, cerr)
	}
	return map[string]any{"affected": n}, nil
}

// del 删除文件。
func (i *impl) del(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	p := strParam(params, "path")
	if p == "" {
		return nil, types.E(types.ErrBadArgument, "path 必须提供")
	}
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(p)
	if err != nil {
		return nil, err
	}
	if err := c.client.Remove(rel); err != nil {
		return nil, fsErr("delete", p, err)
	}
	return map[string]any{}, nil
}

// stat 回单条元数据（不读内容）。
func (i *impl) stat(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	p := strParam(params, "path")
	if p == "" {
		return nil, types.E(types.ErrBadArgument, "path 必须提供")
	}
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(p)
	if err != nil {
		return nil, err
	}
	fi, serr := c.client.Stat(rel)
	if serr != nil {
		return nil, fsErr("stat", p, serr)
	}
	return map[string]any{
		"path":     p,
		"name":     fi.Name(),
		"is_dir":   fi.IsDir(),
		"size":     fi.Size(),
		"mode":     int64(fi.Mode().Perm()),
		"mod_time": modTime(fi.ModTime()),
	}, nil
}

// rename 移动/改名（from → to，两侧都在 root 内）。
func (i *impl) rename(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	from := strParam(params, "from")
	to := strParam(params, "to")
	if from == "" || to == "" {
		return nil, types.E(types.ErrBadArgument, "from 与 to 都必须提供")
	}
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	relFrom, err := c.rel(from)
	if err != nil {
		return nil, err
	}
	relTo, err := c.rel(to)
	if err != nil {
		return nil, err
	}
	if rerr := c.client.Rename(relFrom, relTo); rerr != nil {
		return nil, fsErr("rename", from, rerr)
	}
	return map[string]any{}, nil
}

// mkdir 建目录（含中间层）。
func (i *impl) mkdir(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	p := strParam(params, "path")
	if p == "" {
		return nil, types.E(types.ErrBadArgument, "path 必须提供")
	}
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(p)
	if err != nil {
		return nil, err
	}
	if merr := c.client.MkdirAll(rel); merr != nil {
		return nil, fsErr("mkdir", p, merr)
	}
	return map[string]any{}, nil
}

// chmod 改权限位。
func (i *impl) chmod(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	p := strParam(params, "path")
	if p == "" {
		return nil, types.E(types.ErrBadArgument, "path 必须提供")
	}
	mode, ok := fileModeParam(params, "mode")
	if !ok || mode < 0 || mode > 0o777 {
		return nil, types.E(types.ErrBadArgument,
			"mode 必须是权限位：八进制直接写 600 / 644 / 0755（600 等于十进制 384），或写十进制 0..511")
	}
	c, err := i.get(instanceID)
	if err != nil {
		return nil, err
	}
	rel, err := c.rel(p)
	if err != nil {
		return nil, err
	}
	if cerr := c.client.Chmod(rel, os.FileMode(mode)); cerr != nil {
		return nil, fsErr("chmod", p, cerr)
	}
	return map[string]any{}, nil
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

// fsErr 保留 SFTP 客户端的原始报错文本（含状态码与消息），不做改写。
//
// SSH_FX_PERMISSION_DENIED 是服务端在**认证通过后**拒绝这次操作（目录不可写、
// 文件属主不对），归 AUTHORIZATION_FAILED；认证失败发生在 Connect，不会走到这里。
//
// 注意 pkg/sftp 的 normaliseError 会把 SSH_FX_PERMISSION_DENIED **转换**成
// os.ErrPermission（client.go normaliseError），所以真实链路上拿到的不是
// *StatusError——两条都要认，只认 StatusError 会漏掉全部常见路径（真机已证）。
func fsErr(op, p string, err error) error {
	if errors.Is(err, os.ErrPermission) {
		return types.E(types.ErrAuthorizationFailed, err.Error())
	}
	var se *sftp.StatusError
	if errors.As(err, &se) && se.Code == uint32(sftp.ErrSSHFxPermissionDenied) {
		return types.E(types.ErrAuthorizationFailed, err.Error())
	}
	return types.E(types.ErrGeneric, err.Error())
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
			"file.stat", "file.rename", "file.mkdir", "file.chmod",
		},
		// ADR-043：写路径 + 声明式边界都由插件自述。宿主只做 pathroot 机制，
		// 不再出现 `if kind == "file"`——换任何带路径的 kind 都走同一条路径。
		WriteCapabilities: []string{"file.write", "file.delete", "file.rename", "file.mkdir", "file.chmod"},
		Boundaries: []manifestBound{
			// capability 留空 = 该 kind 的全部能力（ADR-043），所以带着 path 的七个能力逐个声明；
			// rename 没有 path 参数（只有 from/to），不能吃这条全局声明，否则
			// `plugin check --strict` 的 boundary-param 会如实报"边界永不生效"（09 §6.2）。
			{Capability: "file.list", Param: "path", Source: "root"},
			{Capability: "file.open", Param: "path", Source: "root"},
			{Capability: "file.write", Param: "path", Source: "root"},
			{Capability: "file.delete", Param: "path", Source: "root"},
			{Capability: "file.stat", Param: "path", Source: "root"},
			{Capability: "file.mkdir", Param: "path", Source: "root"},
			{Capability: "file.chmod", Param: "path", Source: "root"},
			// rename 两个参数都在 root 内：一条能力可声明多个边界参数（ADR-045）。
			{Capability: "file.rename", Param: "from", Source: "root"},
			{Capability: "file.rename", Param: "to", Source: "root"},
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
					"offset":    { "type": "integer", "minimum": 0, "default": 0, "description": "起始字节偏移（0=从头；大文件靠 offset 翻页）" },
					"max_bytes": { "type": "integer", "minimum": 1, "maximum": 16777216, "default": 1048576 }
				},
				"additionalProperties": false
			}`),
			"file.write": json.RawMessage(`{
				"type": "object",
				"required": ["path", "data"],
				"properties": {
					"path": { "type": "string" },
					"data": { "type": "string", "maxLength": 16777216, "description": "按 UTF-8 原文写入（不做任何转码）" }
				},
				"additionalProperties": false
			}`),
			"file.delete": json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"properties": { "path": { "type": "string" } },
				"additionalProperties": false
			}`),
			"file.stat": json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"properties": { "path": { "type": "string", "description": "root 内路径（文件或目录）" } },
				"additionalProperties": false
			}`),
			"file.rename": json.RawMessage(`{
				"type": "object",
				"required": ["from", "to"],
				"properties": {
					"from": { "type": "string", "description": "源路径（root 内）" },
					"to":   { "type": "string", "description": "目标路径（root 内；已存在则覆盖，由服务端决定）" }
				},
				"additionalProperties": false
			}`),
			"file.mkdir": json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"properties": { "path": { "type": "string", "description": "目录路径（含中间层）" } },
				"additionalProperties": false
			}`),
			"file.chmod": json.RawMessage(`{
				"type": "object",
				"required": ["path", "mode"],
				"properties": {
					"path": { "type": "string" },
					"mode": { "type": "integer", "minimum": 0, "maximum": 7777, "description": "权限位：按八进制自然写法直接给 600 / 644 / 0755（600 即十进制的 384）；含 8/9 的数字按十进制读" }
				},
				"additionalProperties": false
			}`),
		},
		// ADR-041：出参 schema（能力签名自述，宿主 loom schema <service> 的 output 取此）。
		OutputSchemas: map[string]json.RawMessage{
			"file.list": json.RawMessage(`{
				"type": "object",
				"properties": {
					"entries": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"name":     { "type": "string" },
							"is_dir":   { "type": "boolean" },
							"size":     { "type": "integer" },
							"mod_time": { "type": "string", "description": "RFC3339Nano（UTC）" }
						},
						"required": ["name", "is_dir", "size", "mod_time"]
					} }
				},
				"required": ["entries"]
			}`),
			"file.open": json.RawMessage(`{
				"type": "object",
				"properties": {
					"offset": { "type": "integer" },
					"data":   { "type": "string", "description": "base64 编码的文件内容块" },
					"encoding": { "type": "string", "description": "恒为 base64：data 是按字节原样返回的 base64；与 http 的 encoding 同名字义（ADR-099）" },
					"truncated": { "type": "boolean", "description": "还有后续字节未返回时为 true（与 http/db 同名同义，ADR-091）" },
					"bytes_total": { "type": "integer", "description": "文件总字节数（与本次 Open 同会话 Stat 得到）；-1 表示 Stat 失败、大小未知" },
					"warnings": { "type": "array", "items": { "type": "string" }, "description": "仅 truncated=true 时出现：截断自述，由宿主提升到信封 warnings 并从 result 摘除（ADR-090）" }
				},
				"required": ["offset", "data", "encoding", "truncated", "bytes_total"]
			}`),
			"file.write": json.RawMessage(`{
				"type": "object",
				"properties": {
					"affected": { "type": "integer" }
				},
				"required": ["affected"]
			}`),
			"file.delete": json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
			"file.stat": json.RawMessage(`{
				"type": "object",
				"properties": {
					"path":     { "type": "string" },
					"name":     { "type": "string" },
					"is_dir":   { "type": "boolean" },
					"size":     { "type": "integer" },
					"mode":     { "type": "integer", "description": "权限位（十进制）" },
					"mod_time": { "type": "string" }
				},
				"required": ["path", "name", "is_dir", "size", "mode", "mod_time"]
			}`),
			"file.rename": json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
			"file.mkdir": json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
			"file.chmod": json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
		},
	}
}
