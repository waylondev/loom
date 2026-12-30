// Command loom-plugin-db-redis 是 Redis 数据库插件（ADR-012 流程 + ADR-013 redis 方言）。
//
// 能力：
//   - db.query / db.write / db.schema
//   - db.scan（SCAN 游标翻页，替代 KEYS 全量）
//   - db.pipeline（多条命令一次往返，按序回传各自结果）
//   - 引擎：github.com/redis/go-redis/v9（官方事实标准客户端：协议实现一律用成熟
//     客户端，插件不自行实现 RESP 帧/解析）。
//     连接目标由 ConnConfig.DSN 指定：`redis://[user:pass@]host:port[/db]`，
//     也接受裸 `host:port`。连不上 → CONNECT_FAILED(5)，不做任何本地替代后端。
//   - 完整客户端：命令原样交给 Redis。命令按行分隔（与 redis-cli 批模式一致）——
//     这是 Redis 文本命令的固有形态，不是宿主切分。
//   - 权限由 Redis ACL（`ACL SETUSER`）决定，插件与宿主都不做二次授权判定。
//
// 子命令：
//   - validate：输出 manifest JSON（宿主 registry.ReadManifest 调用；04 §3）
//   - 无子命令：以 go-plugin 服务端身份启动（需 LOOM_AGENT_PLUGIN cookie）
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
	"github.com/waylondev/loom/sdk/plugin"
	"github.com/waylondev/loom/sdk/types"
)

const (
	kind       = "db"
	driver     = "redis"
	version    = "0.6.7"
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

// engine 是每 instance 的 Redis 客户端（官方 go-redis，连接由 DSN 决定）。
// cli 用 UniversalClient：单机与 Cluster 共用同一套命令面，引擎差异只体现在构造时。
type engine struct {
	cli  redis.UniversalClient
	addr string
}

// impl 是 db 能力实现（通配实例 "*"，ADR-012：单进程服务任意多实例）。
type impl struct {
	mu   sync.Mutex
	conn map[string]*engine
}

// connFor 取 instance 连接（不存在 → UNKNOWN_INSTANCE）。
func (i *impl) connFor(instanceID string) (*engine, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	e, ok := i.conn[instanceID]
	if !ok {
		return nil, types.E(types.ErrUnknownInstance, "no connection for instance "+instanceID)
	}
	return e, nil
}

// Connect 按 cfg.DSN 建立真实 Redis 连接（幂等可重入；同 instance 重连换新）。
// DSN 缺失 → BAD_ARGUMENT；连不上 → CONNECT_FAILED（fail-closed，无本地替代后端）。
func (i *impl) Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error {
	cli, addr, err := buildClient(cfg)
	if err != nil {
		return err
	}
	if perr := cli.Ping(ctx).Err(); perr != nil {
		_ = cli.Close()
		return types.E(types.ErrConnectFailed,
			perr.Error())
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if old, ok := i.conn[instanceID]; ok {
		_ = old.cli.Close()
	}
	i.conn[instanceID] = &engine{cli: cli, addr: addr}
	return nil
}

// Close 关闭实例连接（SDK Session 生命周期结束）。
func (i *impl) Close(ctx context.Context, instanceID string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if e, ok := i.conn[instanceID]; ok {
		_ = e.cli.Close()
		delete(i.conn, instanceID)
	}
	return nil
}

// buildClient 按 DSN + params 构造真实客户端（单机或 Cluster）。
// 客户端选择、连接池、TLS 握手全由 go-redis 完成；本函数只做参数映射。
func buildClient(cfg types.ConnConfig) (redis.UniversalClient, string, error) {
	opt, addrs, err := parseRedisDSN(cfg.DSN)
	if err != nil {
		return nil, "", types.E(types.ErrBadArgument, err.Error())
	}
	// 分离式凭据（ADR-141 的 login 场景）：DSN 里没有口令/用户名时用 params 补，
	// 于是 `--set dsn=redis://host:6379/0 --secret password` 就能连上带 ACL 的实例。
	if opt.Password == "" {
		if pw := cfg.Params["password"]; pw != "" {
			opt.Password = pw
		}
	}
	if opt.Username == "" {
		if u := cfg.Params["user"]; u != "" {
			opt.Username = u
		}
	}
	tcfg, mode, err := tlsFromParams(cfg.Params)
	if err != nil {
		return nil, "", err
	}
	useTLS := mode == "on" || mode == "skip-verify"
	if mode == "" { // 没写 tls：DSN 是 rediss:// 或只配了 tls_ca 都意味着要 TLS
		useTLS = opt.TLSConfig != nil || tcfg != nil
	}
	if useTLS {
		if tcfg == nil {
			tcfg = &tls.Config{}
		}
		opt.TLSConfig = tcfg
	} else {
		opt.TLSConfig = nil
	}

	if isTruthy(cfg.Params["cluster"]) {
		if len(addrs) < 2 {
			return nil, "", types.E(types.ErrBadArgument,
				"cluster=true 需要 DSN 给出多个地址（如 rediss://u:p@h1:6379,h2:6379/0），收到 "+cfg.DSN)
		}
		// Cluster 只用一个逻辑库（Redis Cluster 不支持 SELECT），DB 由 DSN path 忽略。
		return redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:     addrs,
			Username:  opt.Username,
			Password:  opt.Password,
			TLSConfig: opt.TLSConfig,
			PoolSize:  opt.PoolSize,
		}), strings.Join(addrs, ","), nil
	}
	return redis.NewClient(opt), opt.Addr, nil
}

// parseRedisDSN 把 DSN 解析为 go-redis 选项 + 地址表（ADR-024：交给官方 ParseURL）。
// 支持 `redis://` / `rediss://` URL 形态与裸 `host:port`；
// 多地址 DSN（`rediss://u:p@h1:6379,h2:6379/0`）只在 cluster=true 时才有意义，
// 由 splitAddrs 归一为"单地址 DSN + 全部地址"，凭证/库号仍由 ParseURL 解析。
func parseRedisDSN(dsn string) (*redis.Options, []string, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, nil, fmt.Errorf("dsn 必须提供（如 redis://127.0.0.1:6379/0）")
	}
	single, addrs, err := splitAddrs(dsn)
	if err != nil {
		return nil, nil, err
	}
	if strings.HasPrefix(single, "redis://") || strings.HasPrefix(single, "rediss://") {
		opt, perr := redis.ParseURL(single)
		if perr != nil {
			return nil, nil, fmt.Errorf("invalid redis dsn %q: %w", single, perr)
		}
		return opt, addrs, nil
	}
	if len(addrs) > 0 {
		return nil, nil, fmt.Errorf("cluster 需要 URL 形态 DSN（如 rediss://u:p@h1:6379,h2:6379/0）")
	}
	return &redis.Options{Addr: single}, nil, nil
}

// splitAddrs 把多地址 DSN 拆成「单地址 DSN」与「地址表」。
// 单地址时原样返回（addrs 为 nil），不改变既有行为。
func splitAddrs(dsn string) (string, []string, error) {
	rest, scheme := dsn, ""
	for _, p := range []string{"rediss://", "redis://"} {
		if strings.HasPrefix(strings.ToLower(rest), p) {
			scheme, rest = dsn[:len(p)], dsn[len(p):]
			break
		}
	}
	// host 段到第一个 '/' 或 '?' 结束；tail 是库号/查询串，原样保留。
	hostpart, tail := rest, ""
	if i := strings.IndexAny(rest, "/?"); i >= 0 {
		hostpart, tail = rest[:i], rest[i:]
	}
	if !strings.Contains(hostpart, ",") {
		return dsn, nil, nil
	}
	// userinfo 里允许带 ':'，取最后一个 '@' 之前为用户信息段。
	auth := ""
	if i := strings.LastIndex(hostpart, "@"); i >= 0 {
		auth, hostpart = hostpart[:i+1], hostpart[i+1:]
	}
	addrs := []string{}
	for _, a := range strings.Split(hostpart, ",") {
		if a = strings.TrimSpace(a); a != "" {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) < 2 {
		return dsn, nil, nil
	}
	return scheme + auth + addrs[0] + tail, addrs, nil
}

// tlsFromParams 按 params.tls / tls_ca / tls_cert + tls_key 构造 TLS 配置。
// mode 为 "" 表示调用方没写 tls（由 DSN 的 rediss:// 决定），
// 其余为 "off" / "on" / "skip-verify"。机制由标准库 crypto/tls 提供，插件只做映射。
//
// tls_cert / tls_key 是客户端证书（双向认证，服务端 tls-auth-clients yes 时必需），
// 两者必须成对给：只给一半是配置错误，不能猜另一半，也不能静默退化成「不认证」。
func tlsFromParams(p map[string]string) (*tls.Config, string, error) {
	mode := strings.ToLower(strings.TrimSpace(p["tls"]))
	switch mode {
	case "":
	case "false", "0", "off":
		mode = "off"
	case "true", "on", "1", "require":
		mode = "on"
	case "skip-verify":
	default:
		return nil, "", types.E(types.ErrBadArgument,
			"tls 必须是 true/false/skip-verify 之一，收到 "+mode)
	}

	var c *tls.Config
	switch mode {
	case "on":
		c = &tls.Config{}
	case "skip-verify":
		c = &tls.Config{InsecureSkipVerify: true}
	}
	if caPath := strings.TrimSpace(p["tls_ca"]); caPath != "" {
		if c == nil {
			c = &tls.Config{} // 只配 tls_ca 也意味着要开 TLS
		}
		pem, rerr := os.ReadFile(caPath)
		if rerr != nil {
			return nil, "", types.E(types.ErrBadArgument, rerr.Error())
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, "", types.E(types.ErrBadArgument, "tls_ca 不含有效 PEM 证书: "+caPath)
		}
		c.RootCAs = pool
	}
	certPath := strings.TrimSpace(p["tls_cert"])
	keyPath := strings.TrimSpace(p["tls_key"])
	if (certPath == "") != (keyPath == "") {
		return nil, "", types.E(types.ErrBadArgument,
			"tls_cert 与 tls_key 必须成对给出（客户端证书），收到 tls_cert="+certPath+" tls_key="+keyPath)
	}
	if certPath != "" {
		if c == nil {
			c = &tls.Config{} // 只配客户端证书也意味着要开 TLS
		}
		pair, cerr := tls.LoadX509KeyPair(certPath, keyPath)
		if cerr != nil {
			return nil, "", types.E(types.ErrBadArgument, cerr.Error())
		}
		c.Certificates = []tls.Certificate{pair}
	}
	return c, mode, nil
}

func isTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "on", "yes":
		return true
	}
	return false
}

// do 执行一条 Redis 命令行（如 `GET foo`、`SET foo bar`）。
// 命令文本按 shell 风格切分（支持单/双引号），交由 go-redis 走真实 RESP 协议。
func (e *engine) do(ctx context.Context, cmdline string) (any, error) {
	parts, err := tokenize(cmdline)
	if err != nil {
		return nil, types.E(types.ErrBadArgument, err.Error())
	}
	if len(parts) == 0 {
		return nil, types.E(types.ErrBadArgument, "empty command")
	}
	parts[0] = strings.ToUpper(parts[0])
	args := make([]any, len(parts))
	for i, p := range parts {
		args[i] = p
	}
	v, derr := e.cli.Do(ctx, args...).Result()
	if derr != nil {
		// key 不存在不是错误（GET 空的键 → nil）
		if errors.Is(derr, redis.Nil) {
			return nil, nil
		}
		// 走统一映射：NOPERM 是授权拒绝（ADR-066），不能在这里被写成 GENERIC。
		return nil, classify(derr)
	}
	return v, nil
}

// tokenize 按 shell 风格切分命令行：空白分隔，单/双引号保护含空格的值，
// 双引号内支持 \" \\ 转义；未闭合引号 → 错误（fail-closed）。
//
// ADR-105：**闭合引号后紧跟非空白字符**一律报错。这不是 shell 语义里的
// "拼接"（`"a"b` = `ab`）值得支持，而是 `SET k "{"uid":1}"` 这类"嵌套引号
// 忘了转义"的唯一表现——旧实现会把内部引号静默吃掉，写进 Redis 的值成了
// `{uid:1}`，`ok:true` 且无告警。写坏数据比拒绝一次调用贵得多。
func tokenize(line string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var inSingle, inDouble, quoted bool
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
				if err := afterQuote(line, i); err != nil {
					return nil, err
				}
			} else {
				cur.WriteByte(c)
			}
		case inDouble:
			if c == '"' {
				inDouble = false
				if err := afterQuote(line, i); err != nil {
					return nil, err
				}
			} else if c == '\\' && i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
			} else {
				cur.WriteByte(c)
			}
		case c == '\'':
			inSingle, quoted = true, true
		case c == '"':
			inDouble, quoted = true, true
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			if quoted || cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
				quoted = false
			}
		default:
			cur.WriteByte(c)
		}
	}
	if inSingle || inDouble {
		return nil, fmt.Errorf("unterminated quote in command")
	}
	if quoted || cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out, nil
}

// afterQuote 校验闭合引号的字符位置 i 之后必须紧跟空白或行尾。
// 否则说明调用方在引号里又塞了未转义的同类引号（内层引号被当成了闭合）。
func afterQuote(line string, i int) error {
	if i+1 >= len(line) {
		return nil
	}
	switch line[i+1] {
	case ' ', '\t', '\r', '\n':
		return nil
	}
	return fmt.Errorf("引号在位置 %d 闭合后紧跟字符 %q（可能是嵌套引号未转义）："+
		"请用单引号包裹整体，或把内部引号写成 \\\"", i, line[i+1])
}

// rowsFor 把 Redis 返回值摊平成信封 rows（列数 = 最深数组元素数）。
// go-redis 返回 string / int64 / float64 / bool / []any / nil。
func rowsFor(v any) ([]string, [][]any, int) {
	switch tv := v.(type) {
	case nil:
		return []string{"value"}, [][]any{{nil}}, 1
	case []any:
		// 顶层数组：每个元素一行；元素仍是数组则为多列行，否则单列行
		rows := [][]any{}
		width := 1
		for _, el := range tv {
			if sub, ok := el.([]any); ok {
				r := make([]any, len(sub))
				copy(r, sub)
				rows = append(rows, r)
				if len(r) > width {
					width = len(r)
				}
			} else {
				rows = append(rows, []any{el})
			}
		}
		cols := []string{"value"}
		for c := 1; c < width; c++ {
			cols = append(cols, fmt.Sprintf("value%d", c+1))
		}
		if len(rows) == 0 {
			rows = [][]any{{}}
		}
		return cols, rows, len(rows)
	default:
		return []string{"value"}, [][]any{{tv}}, 1
	}
}

// ---- 能力实现 ----

// Invoke 按能力名分派（ADR-041 元驱动：Handler 唯一能力入口）。
//
// instanceID 是路由键（哪个实例）；params 键名与 manifest 入参 schema 一致（sql 等）。
// 能力未实现 → SERVICE_NOT_AVAILABLE。
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
	switch capability {
	case "db.query":
		return i.query(ctx, instanceID, params)
	case "db.write":
		return i.write(ctx, instanceID, params)
	case "db.schema":
		return i.schema(ctx, instanceID, params)
	case "db.scan":
		return i.scan(ctx, instanceID, params)
	case "db.pipeline":
		return i.pipeline(ctx, instanceID, params)
	default:
		return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
	}
}

// query 执行 Redis 命令并返回结果集。
func (i *impl) query(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	cmdText, _ := params["sql"].(string)
	if cmdText == "" {
		return nil, types.E(types.ErrBadArgument, "empty command")
	}
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	// 命令可多行（批模式）：逐行执行，行间互不影响（Redis 无隐式事务）
	lines := strings.Split(cmdText, "\n")
	allCols := []string{}
	allRows := [][]any{}
	count := 0
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		v, derr := e.do(ctx, ln)
		if derr != nil {
			return nil, derr
		}
		cols, rows, n := rowsFor(v)
		allCols = append(allCols, cols...)
		allRows = append(allRows, rows...)
		count += n
	}
	if count == 0 {
		return nil, types.E(types.ErrBadArgument, "no command executed")
	}
	if len(allCols) > 0 && len(allRows) == 0 {
		allRows = [][]any{{}}
	}
	// 出参只认 sdk/types 注册过的 gob 具体类型（`map[string]any` / `[]any`）：
	// 直接把 `[][]any`、`[]string` 塞进 map 的 interface{} 值，会在 RPC 编码阶段失败
	// （"gob: type not registered for interface"），宿主侧只能看到
	// "reading body unexpected EOF"——能力结果与错误原文一起消失（09 §8.19）。
	cols := make([]any, 0, len(allCols))
	for _, c := range dedupCols(allCols) {
		cols = append(cols, c)
	}

	// 默认行数上限与 SQL 驱动一致（1000）：LRANGE/SMEMBERS/KEYS 这类命令的返回长度
	// 由数据决定，不设上限时一次调用能把整条大 list 拉进信封。显式 --max-rows 0 仍表示不限。
	limit := effectiveMaxRows(params)
	if limit > 0 && len(allRows) > limit {
		allRows = allRows[:limit]
	}
	rowCut := limit > 0 && count > limit
	rows := make([]any, 0, len(allRows))
	for _, r := range allRows {
		rows = append(rows, r)
	}
	// 字节上限（ADR-097）：一个 500 KB 的 value（大 JSON/大 blob 的缓存项）就能把
	// 信封撑到 MB 级，行数上限挡不住；按行累计，超预算即停并如实标注。
	maxBytes := effectiveMaxBytes(params)
	used := 0
	byteCut := false
	if maxBytes > 0 {
		kept := make([]any, 0, len(rows))
		for _, r := range rows {
			rb := types.RowBytes(asRow(r))
			if used+rb > maxBytes {
				byteCut = true
				break
			}
			used += rb
			kept = append(kept, r)
		}
		rows = kept
	} else {
		for _, r := range rows {
			used += types.RowBytes(asRow(r))
		}
	}
	out := map[string]any{
		"columns":   cols,
		"rows":      rows,
		"row_count": len(rows),
		"row_limit": limit,
		"truncated": rowCut || byteCut,
	}
	if byteCut || rowCut {
		warns := []string{}
		if byteCut {
			warns = append(warns, types.TruncBytesWarning(maxBytes, len(rows), used, "行"))
		}
		if rowCut {
			warns = append(warns, types.TruncRowWarning(limit, "行"))
		}
		out["warnings"] = warns
	}
	// SCAN 家族（ADR-106）：`SCAN` 的回复是 [游标, 键列表]，这里按结构原样映射成两行
	// （不解释命令语义），于是游标和键长得一样，agent 可能把 "0" 当成键名。
	// 不改形状（那会替 agent 解释协议），只把这两行的含义用 warning 说清。
	for _, ln := range lines {
		f := strings.Fields(strings.TrimSpace(ln))
		if len(f) == 0 {
			continue
		}
		switch strings.ToUpper(f[0]) {
		case "SCAN", "SSCAN", "HSCAN", "ZSCAN":
			w := fmt.Sprintf(
				"%s 的回复是 [游标, 成员列表]：rows[0][0]=%v 是游标（\"0\" 表示本轮扫完），不是键名；要按游标续扫或按键前缀取，用 `db scan`（ADR-106）",
				strings.ToUpper(f[0]), firstCell(rows))
			if ws, ok := out["warnings"].([]string); ok {
				out["warnings"] = append(ws, w)
			} else {
				out["warnings"] = []string{w}
			}
		}
	}
	return out, nil
}

// firstCell 取 rows[0][0]（SCAN 游标就在这个位置），无数据时返回 nil。
func firstCell(rows []any) any {
	if len(rows) == 0 {
		return nil
	}
	if r, ok := rows[0].([]any); ok && len(r) > 0 {
		return r[0]
	}
	return nil
}

// asRow 把信封里的一行还原成 []any（redis 的 rows 元素本身就是 []any）。
func asRow(v any) []any {
	if r, ok := v.([]any); ok {
		return r
	}
	return []any{v}
}

// effectiveMaxBytes：结果字节上限，缺省 0=不限（ADR-097）。
func effectiveMaxBytes(params map[string]any) int {
	if _, ok := params["max_bytes"]; ok {
		return intParam(params, "max_bytes")
	}
	return 0
}

// effectiveMaxRows 取行数上限：缺省 1000；显式 0 表示不限（与 SQL/mongo 驱动同口径）。
func effectiveMaxRows(params map[string]any) int {
	const def = 1000
	v, ok := params["max_rows"]
	if !ok || v == nil {
		return def
	}
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		if n, err := strconv.Atoi(t); err == nil {
			return n
		}
	}
	return def
}

// write 执行 Redis 命令（命令按行分隔，与 redis-cli 批模式一致）。
// affected = 成功执行的命令条数。
func (i *impl) write(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	cmdText, _ := params["sql"].(string)
	if cmdText == "" {
		return nil, types.E(types.ErrBadArgument, "empty command")
	}
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	// affected 的语义必须与"命令条数"分开（ADR-106）：Redis 没有行，能被计数的是
	// 命令的**整数回复**（`DEL k1 k2 k3` → 3，`SET` → `OK` 无计数）。
	// 旧实现在这里数"命令条数"，于是删掉 3 个键却报 affected:1——用它做核对会算错。
	// 现在两个量各说各的：affected = 整数回复之和，commands = 实际执行的命令条数。
	affected, commands := 0, 0
	for _, ln := range strings.Split(cmdText, "\n") {
		cmd := strings.TrimSpace(ln)
		if cmd == "" {
			continue
		}
		reply, derr := e.do(ctx, cmd)
		if derr != nil {
			return nil, derr
		}
		commands++
		if n, ok := reply.(int64); ok {
			affected += int(n)
		}
	}
	return map[string]any{"affected": affected, "commands": commands}, nil
}

// schema 返回键列表（redis：无表，键即命名空间，05 §1.3 db.schema 语义）。
// schemaCapBytes 是 db.schema 信封的字节上限（ADR-102）。
//
// 理由：db.query 有 max_rows/max_bytes（ADR-087/097），db.schema 却没有任何上限——
// 键空间大的实例（KEYS * 全量回）会把信封撑到 MB 级，agent 一次全吃下去，真正要用的上下文就没了。
// 这里按键累计 JSON 字节截断，并且如实标注 truncated + warnings（不静默少给）。
const schemaCapBytes = 1 << 20

// trimTables 按 JSON 字节累计裁剪 tables，返回保留项、总数、是否截断。
//
// 第一项无论多大都保留：至少给出一个可行动的结果；这与 db.query"单行超预算返回 0 行"
// 不同，因为 schema 里一个键就是一次可用的查询线索。
func trimTables(tables []any) ([]any, int, bool) {
	total := len(tables)
	if total == 0 {
		return tables, 0, false
	}
	kept := make([]any, 0, total)
	n := 0
	for i, t := range tables {
		b, err := json.Marshal(t)
		if err != nil {
			kept = append(kept, t)
			continue
		}
		if i > 0 && n+len(b) > schemaCapBytes {
			return kept, total, true
		}
		kept = append(kept, t)
		n += len(b)
	}
	return kept, total, false
}

func (i *impl) schema(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	// 集群语义：ClusterClient 没有集群级 KEYS（命令只落到一个分片），直接调用
	// 会只回该分片的键——那是"静默少给结果"（与 db.scan 同一条边界，ADR-062/072）。
	// 这里逐主节点取 KEYS 再并集、按名字排序：单机与集群的口径都是"全库键名"。
	names := map[string]struct{}{}
	if cc, ok := e.cli.(*redis.ClusterClient); ok {
		masters, merr := clusterMasters(ctx, cc)
		if merr != nil {
			return nil, classify(merr)
		}
		var mu sync.Mutex
		var firstErr error
		var wg sync.WaitGroup
		for _, m := range masters {
			wg.Add(1)
			go func(m *redis.Client) {
				defer wg.Done()
				keys, kerr := m.Keys(ctx, "*").Result()
				mu.Lock()
				defer mu.Unlock()
				if kerr != nil {
					if firstErr == nil {
						firstErr = kerr
					}
					return
				}
				for _, k := range keys {
					names[k] = struct{}{}
				}
			}(m)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, classify(firstErr)
		}
	} else {
		v, derr := e.do(ctx, "KEYS *")
		if derr != nil {
			return nil, derr
		}
		if tv, ok := v.([]any); ok {
			for _, k := range tv {
				if ks, ok := k.(string); ok {
					names[ks] = struct{}{}
				}
			}
		}
	}
	sorted := make([]string, 0, len(names))
	for k := range names {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	tables := make([]any, 0, len(sorted))
	for _, k := range sorted {
		tables = append(tables, map[string]any{"name": k, "kind": "key"})
	}
	kept, total, cut := trimTables(tables)
	res := map[string]any{"tables": kept, "truncated": cut}
	if cut {
		res["warnings"] = []string{fmt.Sprintf(
			"db.schema 输出超过 %d 字节上限：仅返回 %d/%d 个键，其余已省略；请用 db.scan 按 pattern 分页取键名",
			schemaCapBytes, len(kept), total)}
	}
	return res, nil
}

// scan 用 SCAN 游标翻页（不应提供 KEYS 全量遍历：SCAN 是 Redis 官方给的分批原语，
// 大库上不阻塞服务；游标由调用方持有，插件不缓存任何位置——02 §1"无隐藏状态"）。
//
// 集群语义：go-redis 的 ClusterClient **没有**集群级 SCAN（`Cmdable.Scan` 会落到某个随机
// 节点），直接调用会只返回一个分片的键——这是"静默少给结果"。这里用库提供的拓扑 API
// （ForEachMaster）逐分片扫描，游标空间按分片拆分：入参 `node` 指定分片、`cursor` 是该
// 分片内的原始游标，出参回报 `node`/`nodes` 以及 `next_node`/`next_cursor`——调用方把
// next_* 原样回填到下一次调用即可，不必自己推导「cursor 归零 ⇒ 换下一片」。
// 分片顺序按地址排序，跨进程稳定。
func (i *impl) scan(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}
	pat, _ := params["pattern"].(string)
	if strings.TrimSpace(pat) == "" {
		pat = "*"
	}
	cursor := intParam(params, "cursor")
	if cursor < 0 {
		return nil, types.E(types.ErrBadArgument, "cursor 必须是非负整数")
	}
	count := intParam(params, "count")
	if count <= 0 {
		count = 100
	}
	if count > 1000 {
		count = 1000
	}
	node := intParam(params, "node")
	if node < 0 {
		return nil, types.E(types.ErrBadArgument, "node 必须是非负整数")
	}

	var shard redis.Cmdable
	shards := 1
	if cc, ok := e.cli.(*redis.ClusterClient); ok {
		masters, merr := clusterMasters(ctx, cc)
		if merr != nil {
			return nil, classify(merr)
		}
		shards = len(masters)
		if node >= shards {
			return nil, types.E(types.ErrBadArgument,
				fmt.Sprintf("node 超出范围：集群有 %d 个分片（0..%d），收到 %d", shards, shards-1, node))
		}
		shard = masters[node]
	} else if node != 0 {
		return nil, types.E(types.ErrBadArgument, "node 仅对集群实例有效（单机恒为 0），收到 "+strconv.Itoa(node))
	} else {
		shard = e.cli
	}

	keys, next, serr := shard.Scan(ctx, uint64(cursor), pat, int64(count)).Result()
	if serr != nil {
		return nil, classify(serr)
	}
	keyList := make([]any, 0, len(keys))
	for _, k := range keys {
		keyList = append(keyList, k)
	}
	// next_node/next_cursor：把「本分片扫完就换下一片」这件事实由插件算好交出去。
	// 只回 node+cursor 时，调用方必须自己判断「cursor 归零 ⇒ node+1」，写错就原地打转
	// （本仓库的验收脚本第一版就踩过：51 次调用、重复同一批键、永远 done:false）。
	nextNode, nextCursor := nextPage(node, next, shards)
	return map[string]any{
		"cursor":      int64(next),
		"keys":        keyList,
		"count":       len(keyList),
		"done":        next == 0 && node == shards-1,
		"node":        node,
		"nodes":       shards,
		"next_node":   nextNode,
		"next_cursor": nextCursor,
	}, nil
}

// nextPage 给出「下一次调用该传哪一片、哪个游标」：分片内游标归零即换下一片，
// 最后一片扫完则原地不动（此时 done 为 true）。
func nextPage(node int, next uint64, shards int) (int, int64) {
	if next == 0 && node < shards-1 {
		return node + 1, 0
	}
	return node, int64(next)
}

// clusterMasters 取集群全部分片的主节点，按地址排序（ForEachMaster 的遍历顺序是 map 序，
// 不稳定；跨调用必须可复现，否则 agent 按 node 翻页会漏分片）。
func clusterMasters(ctx context.Context, cc *redis.ClusterClient) ([]*redis.Client, error) {
	return collectMasters(func(fn func(*redis.Client) error) error {
		return cc.ForEachMaster(ctx, func(_ context.Context, c *redis.Client) error {
			return fn(c)
		})
	})
}

// collectMasters 把「每个主节点一次回调」收成按地址排序的稳定列表。
//
// ForEachMaster 给**每个主节点起一个 goroutine** 调回调（go-redis osscluster.go），
// 回调是并发进来的：不加锁的 append 会丢元素——3 分片真集群上实测间歇只收到 2 个，
// 于是 db.scan 少扫一个分片、还可能提前 done:true（静默漏数据，ADR-072）。
// 锁只保护这一行 append；排序在收集完之后做，跨进程、跨调用都稳定（ADR-062）。
func collectMasters(forEach func(fn func(*redis.Client) error) error) ([]*redis.Client, error) {
	var mu sync.Mutex
	masters := make([]*redis.Client, 0, 8)
	if err := forEach(func(c *redis.Client) error {
		mu.Lock()
		masters = append(masters, c)
		mu.Unlock()
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Slice(masters, func(a, b int) bool {
		return masters[a].Options().Addr < masters[b].Options().Addr
	})
	return masters, nil
}

// pipeline 把多行命令**一次往返**发往 Redis（go-redis Pipeline，协议实现归客户端库）。
//
// 与 db.query 的差别只在往返次数：pipeline 内每条命令互相独立（Redis 不做隐式事务，
// 一条失败不影响其余命令的回复），因此逐条回报 ok/error，整体成功与否不能一概而论。
func (i *impl) pipeline(ctx context.Context, instanceID string, params map[string]any) (any, error) {
	cmdText, _ := params["sql"].(string)
	if cmdText == "" {
		return nil, types.E(types.ErrBadArgument, "empty command")
	}
	e, err := i.connFor(instanceID)
	if err != nil {
		return nil, err
	}

	lines := []string{}
	for _, ln := range strings.Split(cmdText, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) == 0 {
		return nil, types.E(types.ErrBadArgument, "no command executed")
	}

	pipe := e.cli.Pipeline()
	cmds := make([]*redis.Cmd, 0, len(lines))
	for _, ln := range lines {
		parts, terr := tokenize(ln)
		if terr != nil {
			return nil, types.E(types.ErrBadArgument, terr.Error())
		}
		parts[0] = strings.ToUpper(parts[0])
		args := make([]any, len(parts))
		for j, p := range parts {
			args[j] = p
		}
		cmds = append(cmds, pipe.Do(ctx, args...))
	}
	if _, xerr := pipe.Exec(ctx); xerr != nil {
		// Exec 返回第一条命令的错误；网络层错误才是整批失败，命令级错误逐条回报。
		// deadline 到了（ctx 取消）也不算"连不上"，交给宿主归 TIMEOUT。
		if code := types.CtxCodeOf(xerr); code != "" {
			return nil, types.E(code, xerr.Error())
		}
		var ne net.Error
		if errors.As(xerr, &ne) {
			return nil, types.E(types.ErrConnectFailed, xerr.Error())
		}
	}

	results := make([]any, 0, len(cmds))
	failed := 0
	for idx, c := range cmds {
		v, verr := c.Result()
		item := map[string]any{"index": idx, "command": lines[idx]}
		if verr != nil && !errors.Is(verr, redis.Nil) {
			item["error"] = verr.Error()
			item["ok"] = false
			failed++
		} else {
			item["value"] = anyValue(v)
			item["ok"] = true
		}
		results = append(results, item)
	}
	return map[string]any{"results": results, "count": len(results), "failed": failed}, nil
}

// anyValue 把 go-redis 的返回值收敛成可 gob 编码的具体类型
// （string / int64 / float64 / bool / []any / nil；09 §8.19 的教训）。
func anyValue(v any) any {
	switch tv := v.(type) {
	case nil, string, int64, float64, bool:
		return tv
	case []any:
		out := make([]any, len(tv))
		for idx, el := range tv {
			out[idx] = anyValue(el)
		}
		return out
	case []string:
		out := make([]any, len(tv))
		for idx, el := range tv {
			out[idx] = el
		}
		return out
	default:
		return fmt.Sprintf("%v", tv)
	}
}

// classify 把驱动错误映射成信封错误码（文本不改，N16）。
//
//   - NOPERM 是**授权**拒绝：连接与 AUTH 都成功了，是这条命令/这个键不在该用户的
//     ACL 内 → AUTHORIZATION_FAILED（换身份才有用）；
//   - NOAUTH / WRONGPASS 是**认证**失败（凭据不对）→ CONNECT_FAILED（换凭据才有用）。
//
// Redis 只用错误文本表达这两类，所以用 go-redis 自己的 `HasErrorPrefix`（只认服务端
// 错误类型 + 前缀），不对任意 error 做子串猜测（ADR-076）。
func classify(err error) error {
	switch {
	case redis.HasErrorPrefix(err, "NOPERM"):
		return types.E(types.ErrAuthorizationFailed, err.Error())
	case redis.HasErrorPrefix(err, "NOAUTH"),
		redis.HasErrorPrefix(err, "WRONGPASS"):
		return types.E(types.ErrConnectFailed, err.Error())
	}
	var ne net.Error
	if code := types.CtxCodeOf(err); code != "" {
		// 宿主时钟/信号到了，不是"连不上"：DeadlineExceeded 也满足 net.Error，必须先判
		// （ADR-077）；两种结局的判定只有一份（ADR-079）。
		return types.E(code, err.Error())
	}
	if errors.As(err, &ne) {
		return types.E(types.ErrConnectFailed, err.Error())
	}
	return types.E(types.ErrGeneric, err.Error())
}

// intParam 取整数参数（缺省返回 0）。
func intParam(params map[string]any, key string) int {
	switch t := params[key].(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	default:
		return 0
	}
}

// dedupCols 去重列名（多行批命令可能同名 "value"）。
func dedupCols(cols []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range cols {
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// manifestJSON 是 manifest 的唯一来源（宿主 registry.ReadManifest 与单测共用）。
func manifestJSON() manifest {
	return manifest{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
		Capabilities: []string{
			"db.query",
			"db.write",
			"db.schema",
			"db.scan",
			"db.pipeline",
		},
		// ADR-043：写路径由插件声明（审计分类），宿主不再猜能力名后缀。
		WriteCapabilities: []string{"db.write", "db.pipeline"},
		// ADR-016：draft-07 入参 schema（Redis 命令文本，按行分隔，与 redis-cli 批模式一致）。
		ConfigSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "Redis 命令（返回 columns+rows 形态，如 GET/TTL/KEYS；权限由 ACL 决定）。回复按结构原样映射：标量→一行一列；数组→每元素一行，元素是数组时沿 value/value2… 展开。所以 SCAN 家族（SCAN/HSCAN/SSCAN/ZSCAN）映射后 rows[0][0]=游标、rows[1]=成员列表，取下一批拿游标循环到 0（插件不解释命令语义）" },
					"max_rows": { "type": "integer", "minimum": 0, "default": 1000, "description": "返回行数上限（默认 1000；0=不限，用于 LRANGE/SMEMBERS 这类长度由数据决定的命令）" },
					"max_bytes": { "type": "integer", "minimum": 0, "default": 0, "description": "结果字节上限（按行累计）；缺省 0=不限。单个大 value 就能撑爆信封，行数上限挡不住；截断时 truncated=true 且 warnings 说明原因（ADR-097）" }
				},
				"additionalProperties": false
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "Redis 命令（一行一条，批模式逐行执行）。返回里 affected = 各命令**整数回复**之和（DEL k1 k2 k3 → 3；SET 回 OK，无计数），commands = 实际执行条数；权限由 ACL 决定（ADR-106）" }
				},
				"additionalProperties": false
			}`),
			"db.schema": json.RawMessage(`{
				"type": "object",
				"properties": {},
				"additionalProperties": false
			}`),
			"db.scan": json.RawMessage(`{
				"type": "object",
				"properties": {
					"pattern": { "type": "string", "default": "*", "description": "键模式（支持 * ? [] 通配）" },
					"cursor":  { "type": "integer", "minimum": 0, "default": 0, "description": "SCAN 游标（用上次返回的 cursor 续读；0=从头）" },
					"count":   { "type": "integer", "minimum": 1, "maximum": 1000, "default": 100, "description": "单批建议条数（服务端只是提示）" },
					"node":    { "type": "integer", "minimum": 0, "default": 0, "description": "集群下的分片序号（单机恒 0；翻页时把上次出参的 next_node 原样回填即可）" }
				},
				"additionalProperties": false
			}`),
			"db.pipeline": json.RawMessage(`{
				"type": "object",
				"required": ["sql"],
				"properties": {
					"sql": { "type": "string", "description": "多条命令，按行分隔；一次往返，逐条回传结果（如 SET a 1 / GET a）" }
				},
				"additionalProperties": false
			}`),
		},
		// ADR-041：出参 schema（能力签名自述，宿主 loom schema <service> 的 output 取此）。
		OutputSchemas: map[string]json.RawMessage{
			"db.query": json.RawMessage(`{
				"type": "object",
				"properties": {
					"columns":   { "type": "array", "items": { "type": "string" } },
					"rows":      { "type": "array", "items": { "type": "array" } },
					"row_count": { "type": "integer", "description": "本次返回的行数（截断时就是上限）" },
					"row_limit": { "type": "integer", "description": "生效的行数上限（0=不限）" },
					"truncated": { "type": "boolean", "description": "数据行多于上限、本次只返回前 row_limit 行时为 true" },
					"warnings": { "type": "array", "items": { "type": "string" }, "description": "仅 truncated=true 时出现：截断自述（行数上限或字节上限），宿主会提升到信封 warnings（ADR-090/116）" }
				},
				"required": ["columns", "rows", "row_count", "row_limit", "truncated"]
			}`),
			"db.write": json.RawMessage(`{
				"type": "object",
				"properties": {
					"affected": { "type": "integer", "description": "各命令整数回复之和（Redis 无行；DEL 删 3 个键回 3，SET 回 OK 不计）" },
					"commands": { "type": "integer", "description": "实际执行的命令条数（与 affected 是两件事，ADR-106）" }
				},
				"required": ["affected", "commands"]
			}`),
			"db.schema": json.RawMessage(`{
				"type": "object",
				"properties": {
					"tables": { "type": "array", "items": { "type": "object" } },
					"truncated": { "type": "boolean", "description": "键清单因超出 1 MiB 信封上限被裁剪时为 true；warnings 写明保留数与总数（ADR-102）" }
				},
				"required": ["tables", "truncated"]
			}`),
			"db.scan": json.RawMessage(`{
				"type": "object",
				"properties": {
					"cursor": { "type": "integer", "description": "下一页游标（0=当前分片遍历结束）" },
					"keys":   { "type": "array", "items": { "type": "string" } },
					"count":  { "type": "integer" },
					"done":   { "type": "boolean", "description": "全部分片都遍历完（集群下仅最后一个分片的 cursor 归零时为 true）" },
					"node":   { "type": "integer", "description": "本次扫描的分片序号（单机恒 0）" },
					"nodes":  { "type": "integer", "description": "分片总数（单机恒 1）" },
					"next_node":   { "type": "integer", "description": "下次调用应传的 node（本分片扫完即 +1；done 时等于 node）" },
					"next_cursor": { "type": "integer", "description": "下次调用应传的 cursor（换分片时为 0）" }
				},
				"required": ["cursor", "keys", "count", "done", "node", "nodes", "next_node", "next_cursor"]
			}`),
			"db.pipeline": json.RawMessage(`{
				"type": "object",
				"properties": {
					"results": { "type": "array", "items": {
						"type": "object",
						"properties": {
							"index":   { "type": "integer" },
							"command": { "type": "string" },
							"ok":      { "type": "boolean" },
							"value":   {},
							"error":   { "type": "string", "description": "该命令的原始报错（redis.Nil 视为空值，不是错误）" }
						}
					} },
					"count":  { "type": "integer" },
					"failed": { "type": "integer" }
				},
				"required": ["results", "count", "failed"]
			}`),
		},
	}
}

func main() {
	// 子命令：validate（宿主 registry.ReadManifest）
	if len(os.Args) > 1 && os.Args[1] == "validate" {
		b, _ := json.Marshal(manifestJSON())
		fmt.Println(string(b))
		return
	}

	plugin.Serve(plugin.Meta{
		Kind:       kind,
		Driver:     driver,
		Version:    version,
		SDKVersion: sdkVersion,
	}, map[string]any{
		// 通配实例（ADR-012）：单进程服务任意多 instance；per-instance 客户端自管
		"*": &impl{conn: map[string]*engine{}},
	})
}
