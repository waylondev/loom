// 插件 stderr 噪音过滤（ADR-087，宿主侧兜底）。
//
// SDK 侧已在插件进程内丢弃 go-plugin 的 RPC 关闭噪音，但工作目录里可能还躺着
// 老版本插件二进制（那时代码还没过滤）。宿主是唯一能保证"这次调用 stderr 干净"
// 的地方：无论插件新旧，都在这里过一遍。
//
// 只丢 go-plugin 内部生命周期那一类（"plugin: plugin server: ..."、
// "use of closed network connection"），插件作者自己打的日志原样透传——
// 那些才是 agent 真正该看到的信号。
package runtime

import (
	"io"
	"os"
	"strings"
)

var pluginNoise = []string{
	"plugin: plugin server:",
	"use of closed network connection",
}

type noiseWriter struct{ w io.Writer }

func (n noiseWriter) Write(p []byte) (int, error) {
	line := string(p)
	for _, s := range pluginNoise {
		if strings.Contains(line, s) && strings.Contains(line, "plugin") {
			return len(p), nil
		}
	}
	return n.w.Write(p)
}

// PluginStderr 返回插件 stderr 该去的目标：默认过滤噪音，LOOM_PLUGIN_DEBUG 时直通。
func PluginStderr() io.Writer {
	if os.Getenv("LOOM_PLUGIN_DEBUG") != "" {
		return os.Stderr
	}
	return noiseWriter{w: os.Stderr}
}
