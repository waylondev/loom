package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/waylondev/loom/internal/config"
	"github.com/waylondev/loom/internal/envelope"
	"github.com/waylondev/loom/internal/registry"
	"github.com/waylondev/loom/sdk/types"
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

// parseRef 是 config.ParsePluginRef 的薄封装（ADR-007：跨模块不复制逻辑）。
func parseRef(ref string) (string, string, error) {
	return config.ParsePluginRef(ref)
}

// deadline 取 ctx 的截止时间戳（纳秒；0=无期限）。ADR-010：RPC 请求报文携带，
// SDK 服务端据此重建 ctx（软取消）。
func deadline(ctx context.Context) int64 {
	if d, ok := ctx.Deadline(); ok {
		return d.UnixNano()
	}
	return 0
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

// typesMsg 返回错误信封里的 message：**原始错误文本**，不加 code 前缀、不加包装。
// 定位信息由信封的 instance/plugin/capability 承载，分类由 error.code 承载，
// 三者不重复。插件侧错误文本即目标系统/驱动的原始报错。
func typesMsg(err error) string {
	if err == nil {
		return ""
	}
	if pe, ok := err.(*types.PluginError); ok {
		return pe.Message
	}
	return err.Error()
}

// exitForErr 映射 error.code 到退出码（08 §4）。
func exitForErr(code string) int {
	return envelope.ExitForError(code)
}

// warn 把警告加进信封并打印 stderr。
func warn(env *envelope.Envelope, msg string) {
	env.Warnings = append(env.Warnings, msg)
}

// _ 保证 strings 导入被使用（startsWith 换代时避免未用）。
var _ = strings.TrimSpace
