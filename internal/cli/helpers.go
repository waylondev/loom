package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/loom-cli/loom-sdk/types"
	"github.com/loom-cli/loom/internal/envelope"
	"github.com/loom-cli/loom/internal/registry"
)

// jsonUnmarshal 解码 JSON（供 audit 等命令复用）。
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// readLastLines 读取文件末尾最多 n 行（按行拆分的字符串切片）。
func readLastLines(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() == 0 {
		return nil, nil
	}
	// 读最后 64KB（超长文件只覆盖尾部，审计记录足够）
	chunk := int64(64 * 1024)
	if st.Size() > chunk {
		if _, err := f.Seek(st.Size()-chunk, 0); err != nil {
			return nil, err
		}
	}
	buf := make([]byte, chunk)
	read, err := f.Read(buf)
	if err != nil && read == 0 {
		return nil, err
	}
	content := string(buf[:read])
	lines := strings.Split(content, "\n")
	// 去掉首行可能的截断 + 空行
	if len(lines) > 0 && lines[0] != "" && st.Size() > chunk {
		lines = lines[1:]
	}
	out := []string{}
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out, nil
}

// locatePlugin 在 pluginDir 与 PATH 中定位插件二进制（registry.Find）。
func locatePlugin(pluginDir, kind, driver string) (string, error) {
	return registry.Find(kind, driver, pluginDir)
}

// locatePluginRef 用 "kind:driver" 引用定位。
func locatePluginRef(pluginDir, ref string) (string, string, string, error) {
	kind, driver, err := parseKindDriver(ref)
	if err != nil {
		return "", "", "", err
	}
	bin, err := locatePlugin(pluginDir, kind, driver)
	return kind, driver, bin, err
}

// parseKindDriver 解析 "kind:driver"（config.ParsePluginRef 语义）。
func parseKindDriver(ref string) (string, string, error) {
	kind, driver, err := parseRef(ref)
	if err != nil {
		return "", "", err
	}
	return kind, driver, nil
}

// parseRef 是 config.ParsePluginRef 的本地副本（避免循环依赖）。
func parseRef(ref string) (string, string, error) {
	if ref == "" {
		return "", "", errEmptyRef
	}
	for i := 0; i < len(ref); i++ {
		if ref[i] == ':' {
			k, d := ref[:i], ref[i+1:]
			if d == "" {
				return "", "", errEmptyDriver
			}
			if k != "" {
				switch k {
				case "db", "mq", "file", "echo":
				default:
					return "", "", errUnknownKind(k)
				}
			}
			return k, d, nil
		}
	}
	return "", "", errNoColon
}

// deadline 取 ctx 的截止时间戳（纳秒；0=无期限）。ADR-010：RPC 请求报文携带，
// SDK 服务端据此重建 ctx（软取消）。
func deadline(ctx context.Context) int64 {
	if d, ok := ctx.Deadline(); ok {
		return d.UnixNano()
	}
	return 0
}

// instReq 构造公共请求头（ADR-010：instance 路由键 + 宿主 deadline）。
// 所有能力 RPC 请求必须携带 InstanceID，否则 SDK 无法按 instance 路由。
// 三类 exec（db/mq/file）共用这一实现（DRY）。
type instanceReqSrc interface {
	instanceName() string
	ctxFor() context.Context
}

func instReq(e instanceReqSrc) types.InstanceRequest {
	return types.InstanceRequest{
		InstanceID:       e.instanceName(),
		DeadlineUnixNano: deadline(e.ctxFor()),
	}
}

// typesCode 把 sdk error 规整为信封 error.code（无错误 → 空串）。
func typesCode(err error) string {
	if err == nil {
		return ""
	}
	if pe, ok := err.(*types.PluginError); ok {
		return string(pe.Code)
	}
	return "GENERIC"
}

// exitForErr 映射 error.code 到退出码（08 §4）。
func exitForErr(code string) int {
	return envelope.ExitForError(code)
}

// 简单哨兵错误（供 parseRef）。
type refError string

func (e refError) Error() string { return string(e) }

const (
	errEmptyRef    refError = "plugin ref must not be empty"
	errEmptyDriver refError = "plugin ref missing driver"
	errNoColon     refError = "plugin ref missing colon (want kind:driver)"
)

func errUnknownKind(k string) error { return refError("unknown kind " + k) }

// warn 把警告加进信封并打印 stderr。
func warn(env *envelope.Envelope, msg string) {
	env.Warnings = append(env.Warnings, msg)
}

// _ 保证 strings 导入被使用（startsWith 换代时避免未用）。
var _ = strings.TrimSpace
