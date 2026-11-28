package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/guard"
	"github.com/loom-cli/loom/internal/policy"
	"github.com/loom-cli/loom/internal/runtime"
	"github.com/spf13/cobra"
)

// ============ MQ ============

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

// guardGeneric 是"非 SQL 能力"的守卫入口（资源限额/必填校验在 guard 内）。
func (s *session) guardGeneric(params map[string]any) *envelope.Envelope {
	if _, err := guard.Check(s.ctx, s.capability, params, "", guard.DialectGeneric); err != nil {
		return s.fail(typesCode(err), err.Error())
	}
	return nil
}

// runMQConsume: `loom mq consume --instance <x> --topic t [--max-messages N] [--wait 5s]`。
func runMQConsume(cmd *cobra.Command, args []string) error {
	topic, _ := cmd.Flags().GetString("topic")
	maxMsg, _ := cmd.Flags().GetInt("max-messages")
	wait, _ := cmd.Flags().GetDuration("wait")

	s, fail := newSession(cmd, "mq", "mq.consume", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	if fail := s.guardGeneric(map[string]any{"topic": topic, "max_messages": maxMsg}); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// ADR-009：--wait 是能力语义时限，必须小于宿主命令超时（否则钳位为 超时-1s）
	if wait <= 0 {
		wait = 5 * time.Second
	}
	if wait >= s.timeout {
		wait = s.timeout - time.Second
	}

	envelope.Emit(s.run(false, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().Consume(s.ctx, types.ConsumeRequest{
			InstanceRequest: s.instReq(),
			Topic:           topic,
			MaxMessages:     maxMsg,
			Wait:            wait,
		})
		if err != nil {
			return nil, err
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
		return map[string]any{"messages": msgs}, nil
	}))
	return nil
}

// runMQPublish: `loom mq publish --instance <x> --topic t --value v`。
// 写路径：§2.4 topics 维度放行（fail-closed）+ WriteAllowed=true（N5）。
func runMQPublish(cmd *cobra.Command, args []string) error {
	topic, _ := cmd.Flags().GetString("topic")
	key, _ := cmd.Flags().GetString("key")
	value, _ := cmd.Flags().GetString("value")

	s, fail := newSession(cmd, "mq", "mq.publish", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	if fail := s.guardGeneric(map[string]any{"topic": topic, "message": value}); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	pol, fail := s.loadWritePolicy()
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if !pol.CanPublishTopic("mq.publish", s.instance, topic) {
		envelope.Emit(s.fail("READONLY_VIOLATION", fmt.Sprintf(
			"write policy denies topic %q on instance %s (mq.publish)", topic, s.instance)))
		return nil
	}

	envelope.Emit(s.run(true, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().Publish(s.ctx, types.PublishRequest{
			InstanceRequest: s.instReq(),
			Topic:           topic,
			Key:             key,
			Value:           []byte(value),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"partition": res.Partition, "offset": res.Offset}, nil
	}))
	return nil
}

// ============ File ============

// newFileCmd: `loom file list|open|write|delete --instance <name> --path <p>`。
func newFileCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "file",
		Short: "文件能力（list/open/write/delete）",
	}
	list := &cobra.Command{Use: "list", Short: "列出目录", RunE: runFileList}
	list.Flags().String("path", "", "目录路径（相对 root）")
	open := &cobra.Command{Use: "open", Short: "读取文件", RunE: runFileOpen}
	open.Flags().String("path", "", "文件路径（相对 root）")
	open.Flags().Int("max-bytes", 1<<20, "最大读取字节（≤16MB）")
	write := &cobra.Command{Use: "write", Short: "写入文件（需策略放行路径）", RunE: runFileWrite}
	write.Flags().String("path", "", "文件路径（相对 root）")
	write.Flags().String("data", "", "文件内容")
	del := &cobra.Command{Use: "delete", Short: "删除文件（需策略放行路径）", RunE: runFileDelete}
	del.Flags().String("path", "", "文件路径（相对 root）")
	root.AddCommand(list, open, write, del)
	return root
}

// resolvePath 执行 05 §1.7 的宿主路径越界校验，返回（发送给插件的路径, 策略匹配路径）。
//
// 宿主只做**语法层**归一化（绝对化/Clean/root 内判定）：远端符号链接由服务端
// 解析，本地 EvalSymlinks 对 SFTP 无效（05 §1.7 M11，文档明示）。
func (s *session) resolvePath(p string) (string, string, *envelope.Envelope) {
	norm, err := guard.PathWithinRoot(s.inst.Root, p)
	if err != nil {
		return "", "", s.fail(typesCode(err), err.Error())
	}
	return norm, guard.PolicyPath(s.inst.Root, norm), nil
}

// pathAllowed 判定策略 paths 维度（§2.4）：同时接受带/不带前导 `/` 的写法
// （`/uploads/*` 与 `uploads/*` 等价），匹配基准是 root 内相对路径。
func (s *session) pathAllowed(pol *policy.Policy, policyPath string) bool {
	rel := strings.TrimPrefix(policyPath, "/")
	return pol.CanWritePath(s.capability, s.instance, "/"+rel) ||
		pol.CanWritePath(s.capability, s.instance, rel)
}

// runFileList 列出目录（root 内）。
func runFileList(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	s, fail := newSession(cmd, "file", "file.list", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	norm, _, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(s.run(false, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().List(s.ctx, types.ListRequest{InstanceRequest: s.instReq(), Path: norm})
		if err != nil {
			return nil, err
		}
		entries := []map[string]any{}
		for _, en := range res.Entries {
			entries = append(entries, map[string]any{
				"name": en.Name, "is_dir": en.IsDir, "size": en.Size,
			})
		}
		return map[string]any{"entries": entries}, nil
	}))
	return nil
}

// runFileOpen 读取文件（max_bytes 由 guard 钳位 ≤16MB）。
func runFileOpen(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	maxBytes, _ := cmd.Flags().GetInt("max-bytes")
	s, fail := newSession(cmd, "file", "file.open", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	norm, _, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.guardGeneric(map[string]any{"max_bytes": maxBytes}); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(s.run(false, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().Open(s.ctx, types.OpenRequest{
			InstanceRequest: s.instReq(), Path: norm, MaxBytes: maxBytes,
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"data":   string(res.Data),
			"trunc":  res.Trunc,
			"offset": res.Offset,
		}, nil
	}))
	return nil
}

// runFileWrite 写入文件（策略 paths 放行；§2.4）。
func runFileWrite(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	data, _ := cmd.Flags().GetString("data")
	s, fail := newSession(cmd, "file", "file.write", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	norm, polPath, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.guardGeneric(map[string]any{"path": norm, "data": data}); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	pol, fail := s.loadWritePolicy()
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if !s.pathAllowed(pol, polPath) {
		envelope.Emit(s.fail("READONLY_VIOLATION", fmt.Sprintf(
			"write policy denies path %q on instance %s (file.write)", polPath, s.instance)))
		return nil
	}
	envelope.Emit(s.run(true, func(cl *runtime.Client) (any, error) {
		res, err := cl.RPC().FileWrite(s.ctx, types.FileWriteRequest{
			InstanceRequest: s.instReq(), Path: norm, Data: []byte(data),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"affected": res.Affected}, nil
	}))
	return nil
}

// runFileDelete 删除文件（策略 paths 放行；§2.4）。
func runFileDelete(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	s, fail := newSession(cmd, "file", "file.delete", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	norm, polPath, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.guardGeneric(map[string]any{"path": norm}); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	pol, fail := s.loadWritePolicy()
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if !s.pathAllowed(pol, polPath) {
		envelope.Emit(s.fail("READONLY_VIOLATION", fmt.Sprintf(
			"write policy denies path %q on instance %s (file.delete)", polPath, s.instance)))
		return nil
	}
	envelope.Emit(s.run(true, func(cl *runtime.Client) (any, error) {
		if _, err := cl.RPC().Delete(s.ctx, types.DeleteRequest{
			InstanceRequest: s.instReq(), Path: norm,
		}); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true}, nil
	}))
	return nil
}
