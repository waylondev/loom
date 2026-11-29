package cli

import (
	"strconv"
	"time"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/audit"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/pathroot"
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
	consume.Flags().String("group", "", "消费组（给了就按 broker 的组位置续读）")
	consume.Flags().Int64("offset", 0, "显式起点（省略=由驱动/组位置决定；用返回的 next_offset 续读）")
	consume.Flags().Int("max-messages", 10, "最多条数（1..1000）")
	consume.Flags().Duration("wait", 5*time.Second, "消费等待窗（能力语义时限）")
	publish := &cobra.Command{Use: "publish", Short: "发布消息", RunE: runMQPublish}
	publish.Flags().String("topic", "", "topic")
	publish.Flags().String("key", "", "key")
	publish.Flags().String("value", "", "消息体（UTF-8）")
	root.AddCommand(consume, publish)
	return root
}

// runMQConsume: `loom mq consume --instance <x> --topic t [--group g] [--offset n] [--max-messages N] [--wait 5s]`。
//
// 位置从哪来由调用方决定，宿主只透传：给 --offset 就是显式起点，给 --group 就是
// broker 组位置，两者都给则交给驱动（组已有 committed 时以 committed 为准）。
func runMQConsume(cmd *cobra.Command, args []string) error {
	topic, _ := cmd.Flags().GetString("topic")
	group, _ := cmd.Flags().GetString("group")
	maxMsg, _ := cmd.Flags().GetInt("max-messages")
	wait, _ := cmd.Flags().GetDuration("wait")

	s, fail := newSession(cmd, "mq", "mq.consume", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	if maxMsg <= 0 || maxMsg > 1000 {
		envelope.Emit(s.fail("BAD_ARGUMENT", "--max-messages 必须在 1..1000"))
		return nil
	}
	// 只有显式给了 --offset 才设起点：0 是合法 offset，不能拿默认值当"未指定"。
	var offset *int64
	if cmd.Flags().Changed("offset") {
		v, _ := cmd.Flags().GetInt64("offset")
		if v < 0 {
			envelope.Emit(s.fail("BAD_ARGUMENT", "--offset 不能为负（省略即由驱动/组位置决定）"))
			return nil
		}
		offset = &v
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// --wait 是能力语义时限，必须小于宿主命令超时（否则钳位为 超时-1s）
	if wait <= 0 {
		wait = 5 * time.Second
	}
	if wait >= s.timeout {
		wait = s.timeout - time.Second
	}

	envelope.Emit(s.run(func(cl *runtime.Client) (any, error) {
		return cl.RPC().Consume(s.ctx, types.ConsumeRequest{
			InstanceRequest: s.instReq(),
			Topic:           topic,
			Group:           group,
			Offset:          offset,
			MaxMessages:     maxMsg,
			Wait:            wait,
		})
	}))
	return nil
}

// runMQPublish: `loom mq publish --instance <x> --topic t --value v`。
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

	if topic == "" {
		envelope.Emit(s.fail("BAD_ARGUMENT", "--topic 不能为空"))
		return nil
	}
	if len(value) > 1<<20 {
		envelope.Emit(s.fail("BAD_ARGUMENT", "--value 超过 1MB"))
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}

	envelope.Emit(s.runWrite("topic="+topic+" len="+strconv.Itoa(len(value)), func(cl *runtime.Client) (any, error) {
		return cl.RPC().Publish(s.ctx, types.PublishRequest{
			InstanceRequest: s.instReq(),
			Topic:           topic,
			Key:             key,
			Value:           []byte(value),
		})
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
	open.Flags().Int("max-bytes", 1<<20, "单块最大字节（≤16MB；大文件用 --offset 翻页）")
	open.Flags().Int64("offset", 0, "起始字节偏移（0=从头）")
	write := &cobra.Command{Use: "write", Short: "写入文件", RunE: runFileWrite}
	write.Flags().String("path", "", "文件路径（相对 root）")
	write.Flags().String("data", "", "文件内容")
	del := &cobra.Command{Use: "delete", Short: "删除文件", RunE: runFileDelete}
	del.Flags().String("path", "", "文件路径（相对 root）")
	root.AddCommand(list, open, write, del)
	return root
}

// resolvePath 把目标路径约束到 instance root 内并返回归一化路径。
//
// 宿主只做**语法层**归一化（绝对化/Clean/root 内判定）：远端符号链接由服务端
// 解析，本地 EvalSymlinks 对 SFTP 无效。
func (s *session) resolvePath(p string) (string, *envelope.Envelope) {
	norm, err := pathroot.Within(s.inst.Root, p)
	if err != nil {
		// 边界拒绝审计（05 §4 触发点③→声明式边界）：detail 记录目标路径（不含 root）。
		s.auditLog(audit.EventBoundaryDeny, "path="+p+" "+typesMsg(err))
		return "", s.fail(typesCode(err), typesMsg(err))
	}
	return norm, nil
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

	norm, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(s.run(func(cl *runtime.Client) (any, error) {
		return cl.RPC().List(s.ctx, types.ListRequest{InstanceRequest: s.instReq(), Path: norm})
	}))
	return nil
}

// runFileOpen 读取文件（单块 ≤16MB，可用 --offset 翻页读完任意大小文件，ADR-033）。
func runFileOpen(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	maxBytes, _ := cmd.Flags().GetInt("max-bytes")
	offset, _ := cmd.Flags().GetInt64("offset")
	s, fail := newSession(cmd, "file", "file.open", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	norm, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	// 单块上限属 agent 契约（§2.2）：一个信封装不下无限内容。
	// 它不是能力上界——文件再大也能靠 --offset 翻页读完。
	if maxBytes <= 0 || maxBytes > 16<<20 {
		envelope.Emit(s.fail("BAD_ARGUMENT", "--max-bytes 必须在 1..16777216"))
		return nil
	}
	if offset < 0 {
		envelope.Emit(s.fail("BAD_ARGUMENT", "--offset 不能为负"))
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(s.run(func(cl *runtime.Client) (any, error) {
		return cl.RPC().Open(s.ctx, types.OpenRequest{
			InstanceRequest: s.instReq(), Path: norm, Offset: offset, MaxBytes: maxBytes,
		})
	}))
	return nil
}

// runFileWrite 写入文件。
func runFileWrite(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	data, _ := cmd.Flags().GetString("data")
	s, fail := newSession(cmd, "file", "file.write", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	norm, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if len(data) > 16<<20 {
		envelope.Emit(s.fail("BAD_ARGUMENT", "--data 超过 16MB"))
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(s.runWrite("path="+norm+" len="+strconv.Itoa(len(data)), func(cl *runtime.Client) (any, error) {
		return cl.RPC().FileWrite(s.ctx, types.FileWriteRequest{
			InstanceRequest: s.instReq(), Path: norm, Data: []byte(data),
		})
	}))
	return nil
}

// runFileDelete 删除文件。
func runFileDelete(cmd *cobra.Command, args []string) error {
	path, _ := cmd.Flags().GetString("path")
	s, fail := newSession(cmd, "file", "file.delete", instanceFlag(cmd))
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	defer s.cancel()

	norm, fail := s.resolvePath(path)
	if fail != nil {
		envelope.Emit(fail)
		return nil
	}
	if fail := s.bind(); fail != nil {
		envelope.Emit(fail)
		return nil
	}
	envelope.Emit(s.runWrite("path="+norm, func(cl *runtime.Client) (any, error) {
		if _, err := cl.RPC().Delete(s.ctx, types.DeleteRequest{
			InstanceRequest: s.instReq(), Path: norm,
		}); err != nil {
			return nil, err
		}
		// 返回指针而非值：信封写出前会对 result 做空切片归一（ADR-030），
		// struct 值装进 any 后不可寻址，里面的 nil 切片补不成 []。
		return &types.DeleteResult{Deleted: true}, nil
	}))
	return nil
}
