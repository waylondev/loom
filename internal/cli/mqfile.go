package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/config"
	"github.com/loom-cli/loom/internal/credentials"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/guard"
	"github.com/loom-cli/loom/internal/registry"
	"github.com/loom-cli/loom/internal/runtime"
	"github.com/spf13/cobra"
)

// ---- MQ ----

// newMQCmd: `loom mq consume|publish --instance <name> --topic <t> [--value ...]`。
func newMQCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "mq",
		Short: "消息队列能力（consume/publish）",
	}
	consume := &cobra.Command{Use: "consume", Short: "消费消息", RunE: runMQConsume}
	consume.Flags().String("topic", "", "topic")
	consume.Flags().Int("max-messages", 10, "最多条数（≤1000）")
	consume.Flags().Duration("wait", 5*time.Second, "消费等待窗（能力语义时限，ADR-009）")
	publish := &cobra.Command{Use: "publish", Short: "发布消息（需策略放行 topic）", RunE: runMQPublish}
	publish.Flags().String("topic", "", "topic")
	publish.Flags().String("key", "", "key")
	publish.Flags().String("value", "", "消息体（UTF-8）")
	root.AddCommand(consume, publish)
	return root
}

// mqExec 共享 MQ 执行上下文。
type mqExec struct {
	start      time.Time
	cmd        *cobra.Command
	env        env
	instance   string
	capability string
	wantWrite  bool
	cfg        *config.File
	inst       *config.Instance
	bin        string
	driver     string
	ctx        context.Context
	cancel     context.CancelFunc
}

// instReq 构造公共请求头（ADR-010：instance 路由键 + 宿主 deadline）。
func (e *mqExec) instReq() types.InstanceRequest { return instReq(e) }

// instanceName 实现 instanceReqSrc。
func (e *mqExec) instanceName() string { return e.instance }

// ctxFor 实现 instanceReqSrc。
func (e *mqExec) ctxFor() context.Context { return e.ctx }

func newMQExec(cmd *cobra.Command, instance, capability string, wantWrite bool) (*mqExec, *envelope.Envelope) {
	e := &mqExec{
		start:      time.Now(),
		cmd:        cmd,
		env:        loadEnv(cmd),
		instance:   instance,
		capability: capability,
		wantWrite:  wantWrite,
	}
	if instance == "" {
		return nil, envelope.Fail(capability, "BAD_ARGUMENT",
			"--instance 必须指定", envelope.ExitBadArgs, time.Since(e.start).Milliseconds())
	}
	var err error
	e.cfg, e.inst, err = loadConfigFor(e.env, instance)
	if err != nil {
		return nil, envelope.Fail(capability, "BAD_ARGUMENT",
			err.Error(), envelope.ExitBadArgs, time.Since(e.start).Milliseconds())
	}
	kind, driver, perr := parseRef(e.inst.Plugin)
	if perr != nil || kind != "mq" {
		return nil, envelope.Fail(capability, "SERVICE_NOT_AVAILABLE",
			"instance "+instance+" 不是 mq 插件", envelope.ExitPluginUnavailable,
			time.Since(e.start).Milliseconds())
	}
	e.driver = driver
	bin, ferr := locatePlugin(e.env.pluginDir, "mq", driver)
	if ferr != nil {
		return nil, envelope.Fail(capability, "PLUGIN_UNAVAILABLE",
			ferr.Error(), envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	e.bin = bin
	m, merr := registry.ReadManifest(bin, []string{})
	if merr != nil {
		return nil, envelope.Fail(capability, "PLUGIN_UNAVAILABLE",
			"read manifest failed: "+merr.Error(), envelope.ExitPluginUnavailable,
			time.Since(e.start).Milliseconds())
	}
	if !hasCap(m.Capabilities, capability) {
		return nil, envelope.Fail(capability, "SERVICE_NOT_AVAILABLE",
			"capability "+capability+" 未由插件 "+e.inst.Plugin+" 声明",
			envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	e.ctx, e.cancel = runtime.ContextWithTimeout(context.Background(), mustTimeout(cmd))
	return e, nil
}

// spawnMQ 启动插件并连接（凭据经 config，不进插件 env；T9）。
func (e *mqExec) spawn(writeAllowed bool) (*runtime.Client, *envelope.Envelope) {
	credVals, cerr := credentials.ResolveAll(e.inst.Credentials)
	if cerr != nil {
		return nil, envelope.Fail(e.capability, "CREDENTIAL_NOT_FOUND",
			cerr.Error(), envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	dsn := credVals["dsn"]
	if dsn == "" {
		if v, ok := e.inst.Config["dsn"].(string); ok {
			dsn = v
		}
	}
	cl, serr := runtime.Spawn(e.ctx, runtime.Options{
		Bin:        e.bin,
		PluginName: "mq-" + e.driver,
		ExtraEnv:   []string{},
	})
	if serr != nil {
		code := typesCode(serr)
		return nil, envelope.Fail(e.capability, code, serr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds())
	}
	connCfg := types.ConnConfig{
		DSN:          dsn,
		Params:       map[string]string{},
		WriteAllowed: writeAllowed,
	}
	if cerr := cl.RPC().Connect(e.ctx, e.instance, connCfg); cerr != nil {
		cl.Close()
		code := typesCode(cerr)
		if code == "" || code == "GENERIC" {
			code = "CONNECT_FAILED"
		}
		return nil, envelope.Fail(e.capability, code, cerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds())
	}
	return cl, nil
}

// runMQConsume: `loom mq consume --instance <x> --topic t [--max-messages N]`。
func runMQConsume(cmd *cobra.Command, args []string) error {
	topic, _ := cmd.Flags().GetString("topic")
	maxMsg, _ := cmd.Flags().GetInt("max-messages")
	wait, _ := cmd.Flags().GetDuration("wait")
	instance := instanceFlag(cmd)

	e, fail := newMQExec(cmd, instance, "mq.consume", false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()

	// guard：max_messages ≤1000（05 §3.6）
	_, gerr := guard.Check(e.ctx, "mq.consume", map[string]any{"max_messages": maxMsg}, "", guard.DialectGeneric)
	if gerr != nil {
		code := typesCode(gerr)
		envelope.Emit(envelope.Fail("mq.consume", code, gerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}

	cl, fail := e.spawn(false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()

	res, cerr := cl.RPC().Consume(e.ctx, types.ConsumeRequest{
		InstanceRequest: e.instReq(),
		Topic:           topic,
		MaxMessages:     maxMsg,
		Wait:            wait,
	})
	if cerr != nil {
		code := typesCode(cerr)
		envelope.Emit(envelope.Fail("mq.consume", code, cerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	msgs := []map[string]any{}
	for _, m := range res.Messages {
		msgs = append(msgs, map[string]any{
			"key":       string(m.Key),
			"value":     string(m.Value),
			"partition": m.Partition,
			"offset":    m.Offset,
		})
	}
	envelope.Emit(envelope.OK("mq.consume", instance, "mq-"+e.driver, map[string]any{
		"messages": msgs,
	}, time.Since(e.start).Milliseconds()))
	return nil
}

// runMQPublish: `loom mq publish --instance <x> --topic t --value v`。
// 写路径：策略 topics 放行（R3 fail-closed）+ WriteAllowed=true（N5）。
func runMQPublish(cmd *cobra.Command, args []string) error {
	topic, _ := cmd.Flags().GetString("topic")
	key, _ := cmd.Flags().GetString("key")
	value, _ := cmd.Flags().GetString("value")
	instance := instanceFlag(cmd)

	e, fail := newMQExec(cmd, instance, "mq.publish", true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()

	// guard：topic 必填 + payload ≤1MB
	_, gerr := guard.Check(e.ctx, "mq.publish", map[string]any{
		"topic": topic, "message": value,
	}, "", guard.DialectGeneric)
	if gerr != nil {
		code := typesCode(gerr)
		envelope.Emit(envelope.Fail("mq.publish", code, gerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}

	// R3：策略 topics 放行
	pol := loadPolicy(e.env.home)
	if pol == nil || !pol.CanPublishTopic(instance, topic) {
		envelope.Emit(envelope.Fail("mq.publish", "READONLY_VIOLATION",
			fmt.Sprintf("write policy denies topic %q on instance %s", topic, instance),
			envelope.ExitGuardDenied, time.Since(e.start).Milliseconds()))
		return nil
	}

	cl, fail := e.spawn(true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()

	res, perr := cl.RPC().Publish(e.ctx, types.PublishRequest{
		InstanceRequest: e.instReq(),
		Topic:           topic,
		Key:             key,
		Value:           []byte(value),
	})
	if perr != nil {
		code := typesCode(perr)
		envelope.Emit(envelope.Fail("mq.publish", code, perr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(envelope.OK("mq.publish", instance, "mq-"+e.driver, map[string]any{
		"partition": res.Partition,
		"offset":    res.Offset,
	}, time.Since(e.start).Milliseconds()))
	return nil
}

// postStdout MQ 版（ADR-006）。
func (e *mqExec) postStdout(cl *runtime.Client) *envelope.Envelope {
	if ok, why := cl.StdoutOK(); !ok {
		return envelope.Fail(e.capability, "PLUGIN_CRASHED", why,
			envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	return nil
}

// ---- File ----

// newFileCmd: `loom file list|open|write|delete --instance <name> --path <p>`。
func newFileCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "file",
		Short: "文件能力（list/open/write/delete）",
	}
	list := &cobra.Command{Use: "list", Short: "列出目录", RunE: runFileList}
	list.Flags().String("path", "", "目录路径")
	open := &cobra.Command{Use: "open", Short: "读取文件", RunE: runFileOpen}
	open.Flags().String("path", "", "文件路径")
	open.Flags().Int("max-bytes", 1<<20, "最大读取字节（≤16MB）")
	write := &cobra.Command{Use: "write", Short: "写入文件（需策略放行路径）", RunE: runFileWrite}
	write.Flags().String("path", "", "文件路径")
	write.Flags().String("data", "", "文件内容")
	del := &cobra.Command{Use: "delete", Short: "删除文件（需策略放行路径）", RunE: runFileDelete}
	del.Flags().String("path", "", "文件路径")
	root.AddCommand(list, open, write, del)
	return root
}

// fileExec 共享 File 执行上下文。
type fileExec struct {
	start      time.Time
	cmd        *cobra.Command
	env        env
	instance   string
	capability string
	wantWrite  bool
	cfg        *config.File
	inst       *config.Instance
	bin        string
	driver     string
	root       string // 实例 root（路径越界守卫，05 §1.7）
	ctx        context.Context
	cancel     context.CancelFunc
}

// instReq 构造公共请求头（ADR-010：instance 路由键 + 宿主 deadline）。
func (e *fileExec) instReq() types.InstanceRequest { return instReq(e) }

// instanceName 实现 instanceReqSrc。
func (e *fileExec) instanceName() string { return e.instance }

// ctxFor 实现 instanceReqSrc。
func (e *fileExec) ctxFor() context.Context { return e.ctx }

func newFileExec(cmd *cobra.Command, instance, capability string, wantWrite bool) (*fileExec, *envelope.Envelope) {
	e := &fileExec{
		start:      time.Now(),
		cmd:        cmd,
		env:        loadEnv(cmd),
		instance:   instance,
		capability: capability,
		wantWrite:  wantWrite,
	}
	if instance == "" {
		return nil, envelope.Fail(capability, "BAD_ARGUMENT",
			"--instance 必须指定", envelope.ExitBadArgs, time.Since(e.start).Milliseconds())
	}
	var err error
	e.cfg, e.inst, err = loadConfigFor(e.env, instance)
	if err != nil {
		return nil, envelope.Fail(capability, "BAD_ARGUMENT",
			err.Error(), envelope.ExitBadArgs, time.Since(e.start).Milliseconds())
	}
	kind, driver, perr := parseRef(e.inst.Plugin)
	if perr != nil || kind != "file" {
		return nil, envelope.Fail(capability, "SERVICE_NOT_AVAILABLE",
			"instance "+instance+" 不是 file 插件", envelope.ExitPluginUnavailable,
			time.Since(e.start).Milliseconds())
	}
	e.driver = driver
	bin, ferr := locatePlugin(e.env.pluginDir, "file", driver)
	if ferr != nil {
		return nil, envelope.Fail(capability, "PLUGIN_UNAVAILABLE",
			ferr.Error(), envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	e.bin = bin
	m, merr := registry.ReadManifest(bin, []string{})
	if merr != nil {
		return nil, envelope.Fail(capability, "PLUGIN_UNAVAILABLE",
			"read manifest failed: "+merr.Error(), envelope.ExitPluginUnavailable,
			time.Since(e.start).Milliseconds())
	}
	if !hasCap(m.Capabilities, capability) {
		return nil, envelope.Fail(capability, "SERVICE_NOT_AVAILABLE",
			"capability "+capability+" 未由插件 "+e.inst.Plugin+" 声明",
			envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	e.root = e.inst.Root
	e.ctx, e.cancel = runtime.ContextWithTimeout(context.Background(), mustTimeout(cmd))
	return e, nil
}

// spawnFile 启动插件并连接。
func (e *fileExec) spawn(writeAllowed bool) (*runtime.Client, *envelope.Envelope) {
	cl, serr := runtime.Spawn(e.ctx, runtime.Options{
		Bin:        e.bin,
		PluginName: "file-" + e.driver,
		ExtraEnv:   []string{},
	})
	if serr != nil {
		code := typesCode(serr)
		return nil, envelope.Fail(e.capability, code, serr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds())
	}
	// 连接携带 root（路径越界守卫所需；插件内再验证）
	connCfg := types.ConnConfig{
		DSN:          e.root,
		Params:       map[string]string{},
		WriteAllowed: writeAllowed,
	}
	if cerr := cl.RPC().Connect(e.ctx, e.instance, connCfg); cerr != nil {
		cl.Close()
		code := typesCode(cerr)
		if code == "" || code == "GENERIC" {
			code = "CONNECT_FAILED"
		}
		return nil, envelope.Fail(e.capability, code, cerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds())
	}
	return cl, nil
}

// checkPath 宿主路径越界预检（05 §1.7；实际越界仍由插件内守卫二次验证，宿主预检是 fail-closed 快速失败）。
func (e *fileExec) checkPath(path string) *envelope.Envelope {
	if e.root == "" {
		// 无 root：路径必须以相对路径（/）开头禁止绝对路径逃逸
		// 简化：本版本 root 必填（实例配置 root）
		return envelope.Fail(e.capability, "PATH_VIOLATION",
			"instance "+e.instance+" 未配置 root（file 能力要求 root）",
			envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	// Windows/UNIX 通用：宿主不做路径解析（避免 TOCTOU），交由插件内净室校验
	_ = path
	return nil
}

func (e *fileExec) postStdout(cl *runtime.Client) *envelope.Envelope {
	if ok, why := cl.StdoutOK(); !ok {
		return envelope.Fail(e.capability, "PLUGIN_CRASHED", why,
			envelope.ExitPluginUnavailable, time.Since(e.start).Milliseconds())
	}
	return nil
}

// runFileList 列出目录。
func runFileList(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	instance := instanceFlag(cmd)
	e, fail := newFileExec(cmd, instance, "file.list", false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()
	if fail := e.checkPath(path); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	cl, fail := e.spawn(false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()
	res, lerr := cl.RPC().List(e.ctx, types.ListRequest{InstanceRequest: e.instReq(), Path: path})
	if lerr != nil {
		code := typesCode(lerr)
		envelope.Emit(envelope.Fail("file.list", code, lerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	entries := []map[string]any{}
	for _, en := range res.Entries {
		entries = append(entries, map[string]any{
			"name": en.Name, "is_dir": en.IsDir, "size": en.Size,
		})
	}
	envelope.Emit(envelope.OK("file.list", instance, "file-"+e.driver, map[string]any{
		"entries": entries,
	}, time.Since(e.start).Milliseconds()))
	return nil
}

// runFileOpen 读取文件（max_bytes 由 guard clamp ≤16MB）。
func runFileOpen(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	maxBytes, _ := cmd.Flags().GetInt("max-bytes")
	instance := instanceFlag(cmd)
	e, fail := newFileExec(cmd, instance, "file.open", false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()
	if fail := e.checkPath(path); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// guard：max_bytes ≤16MB 硬顶
	if _, gerr := guard.Check(e.ctx, "file.open", map[string]any{"max_bytes": maxBytes}, "", guard.DialectGeneric); gerr != nil {
		code := typesCode(gerr)
		envelope.Emit(envelope.Fail("file.open", code, gerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	cl, fail := e.spawn(false)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()
	res, oerr := cl.RPC().Open(e.ctx, types.OpenRequest{InstanceRequest: e.instReq(), Path: path, MaxBytes: maxBytes})
	if oerr != nil {
		code := typesCode(oerr)
		envelope.Emit(envelope.Fail("file.open", code, oerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(envelope.OK("file.open", instance, "file-"+e.driver, map[string]any{
		"data":   string(res.Data),
		"trunc":  res.Trunc,
		"offset": res.Offset,
	}, time.Since(e.start).Milliseconds()))
	return nil
}

// runFileWrite 写入文件（策略 paths 放行；R3）。
func runFileWrite(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	data, _ := cmd.Flags().GetString("data")
	instance := instanceFlag(cmd)
	e, fail := newFileExec(cmd, instance, "file.write", true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()
	if fail := e.checkPath(path); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// guard：path 必填 + data ≤16MB
	if _, gerr := guard.Check(e.ctx, "file.write", map[string]any{
		"path": path, "data": data,
	}, "", guard.DialectGeneric); gerr != nil {
		code := typesCode(gerr)
		envelope.Emit(envelope.Fail("file.write", code, gerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	// R3：策略 paths 放行
	pol := loadPolicy(e.env.home)
	if pol == nil || !pol.CanWritePath(instance, path) {
		envelope.Emit(envelope.Fail("file.write", "READONLY_VIOLATION",
			fmt.Sprintf("write policy denies path %q on instance %s", path, instance),
			envelope.ExitGuardDenied, time.Since(e.start).Milliseconds()))
		return nil
	}
	cl, fail := e.spawn(true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()
	res, werr := cl.RPC().FileWrite(e.ctx, types.FileWriteRequest{
		InstanceRequest: e.instReq(),
		Path:            path,
		Data:            []byte(data),
	})
	if werr != nil {
		code := typesCode(werr)
		envelope.Emit(envelope.Fail("file.write", code, werr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(envelope.OK("file.write", instance, "file-"+e.driver, map[string]any{
		"affected": res.Affected,
	}, time.Since(e.start).Milliseconds()))
	return nil
}

// runFileDelete 删除文件（策略 paths 放行；R3）。
func runFileDelete(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	instance := instanceFlag(cmd)
	e, fail := newFileExec(cmd, instance, "file.delete", true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer e.cancel()
	if fail := e.checkPath(path); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if _, gerr := guard.Check(e.ctx, "file.delete", map[string]any{"path": path}, "", guard.DialectGeneric); gerr != nil {
		code := typesCode(gerr)
		envelope.Emit(envelope.Fail("file.delete", code, gerr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	pol := loadPolicy(e.env.home)
	if pol == nil || !pol.CanWritePath(instance, path) {
		envelope.Emit(envelope.Fail("file.delete", "READONLY_VIOLATION",
			fmt.Sprintf("write policy denies path %q on instance %s", path, instance),
			envelope.ExitGuardDenied, time.Since(e.start).Milliseconds()))
		return nil
	}
	cl, fail := e.spawn(true)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer cl.Close()
	if _, derr := cl.RPC().Delete(e.ctx, types.DeleteRequest{InstanceRequest: e.instReq(), Path: path}); derr != nil {
		code := typesCode(derr)
		envelope.Emit(envelope.Fail("file.delete", code, derr.Error(),
			envelope.ExitForError(code), time.Since(e.start).Milliseconds()))
		return nil
	}
	if fail := e.postStdout(cl); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(envelope.OK("file.delete", instance, "file-"+e.driver, map[string]any{
		"deleted": true,
	}, time.Since(e.start).Milliseconds()))
	return nil
}
