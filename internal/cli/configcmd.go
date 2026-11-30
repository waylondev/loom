package cli

import (
	"errors"
	"os"
	"runtime"

	"github.com/waylondev/loom/internal/config"
)

// loadConfig 读取配置文件（缺失则返回空配置，不视为错误）。
func loadConfig(path string) (*config.File, error) {
	f, err := config.Load(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &config.File{Version: 1}, nil
		}
		return nil, err
	}
	return f, nil
}

// redactConfig 输出配置摘要；凭据默认以 *** 遮蔽（--reveal 才显示，05 §3.3）。
// 信封/audit/stderr 严禁回显 DSN 与密码（05 §3.3）。
//
// 返回指针而非值：信封在写出前会对 result 做空切片归一（ADR-030），
// struct 值装进 any 后不可寻址，nil slice 补不成 []。
type configView struct {
	Version   int            `json:"version"`
	Instances []instanceView `json:"instances"`
}

type instanceView struct {
	ID          string            `json:"id"`
	Plugin      string            `json:"plugin"`
	Root        string            `json:"root,omitempty"`
	ConfigKeys  []string          `json:"config_keys"`
	Credentials map[string]string `json:"credentials"` // 值已脱敏
}

func redactConfig(f *config.File, reveal bool) *configView {
	v := &configView{Version: f.Version, Instances: []instanceView{}}
	for _, inst := range f.Instances {
		iv := instanceView{
			ID:         inst.ID,
			Plugin:     inst.Plugin,
			Root:       inst.Root,
			ConfigKeys: keysOf(inst.Config),
		}
		iv.Credentials = map[string]string{}
		for k, val := range inst.Credentials {
			if reveal {
				iv.Credentials[k] = val
			} else {
				iv.Credentials[k] = "***"
			}
		}
		v.Instances = append(v.Instances, iv)
	}
	return v
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// goVersion 返回运行时 Go 版本（供 version 命令展示）。
func goVersion() string {
	return runtime.Version()
}
