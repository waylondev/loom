package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// workflowStep / workflowJob 只声明本测试关心的字段。
// 目的不是"校验 YAML 语法"（那是 actions 自己的事），而是钉住两条装配不变量：
// 它们都只能靠打 tag 才暴露，而打 tag 本身就是发布动作。
type workflowStep struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

type workflowJob struct {
	Env   map[string]string `yaml:"env"`
	Steps []workflowStep    `yaml:"steps"`
}

type workflowFile struct {
	Jobs map[string]workflowJob `yaml:"jobs"`
}

// TestWorkflowJobWiring 钉住 v0.5.1 首发踩到的两条 job 装配错误：
//
//  1. `run:` 里引用仓库内脚本（`scripts/...`）的步骤，所在 job 必须先 checkout ——
//     否则脚本不在工作区，报 `127 No such file or directory`（run 47633491936：
//     五个平台打包全绿，发布 0 产物）。
//  2. `run:` 里用到 `$TAG` / `${TAG}` 的步骤，必须有 TAG 来源（步骤 env 或 job env）——
//     否则 `v="${TAG#v}"` 静默展开成空串，拼出 `loom--linux-amd64.tar.gz` 这种路径。
//
// 这两条 `release-dryrun` 照不到：它验脚本本身，不验 job 能不能把脚本拿到手（09 §8.55）。
func TestWorkflowJobWiring(t *testing.T) {
	files, err := filepath.Glob("../../.github/workflows/*.yml")
	if err != nil {
		t.Fatalf("glob workflows: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("没有找到 .github/workflows/*.yml：这个测试不该在空集上变绿")
	}

	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var wf workflowFile
		if err := yaml.Unmarshal(raw, &wf); err != nil {
			t.Fatalf("%s 不是合法 YAML：%v", path, err)
		}
		base := filepath.Base(path)

		for name, job := range wf.Jobs {
			checkoutAt := -1
			for i, st := range job.Steps {
				if strings.HasPrefix(st.Uses, "actions/checkout") {
					checkoutAt = i
					break
				}
			}

			for i, st := range job.Steps {
				label := base + " " + name + " / " + st.Name
				if i == 0 && st.Name == "" {
					label = base + " " + name + " / step#0"
				}

				if strings.Contains(st.Run, "scripts/") && checkoutAt < 0 {
					t.Errorf("%s：run 引用了仓库内脚本，但 job 里没有 actions/checkout（会 127）", label)
				}
				if strings.Contains(st.Run, "scripts/") && checkoutAt > i {
					t.Errorf("%s：脚本在 checkout 之前执行（step#%d < checkout step#%d）", label, i, checkoutAt)
				}

				if usesTagVar(st.Run) && st.Env["TAG"] == "" && job.Env["TAG"] == "" {
					t.Errorf("%s：run 用了 $TAG，但步骤与 job 都没有 env.TAG（会静默为空串）", label)
				}
			}
		}
	}
}

// tagVarRe 匹配 `$TAG` 与 `${TAG}` / `${TAG#v}` 这几种写法。
// 注意：不能只找字面量 `${TAG}`——仓库里实际写的是 `${TAG#v}`，第一版就是这么漏掉的。
var tagVarRe = regexp.MustCompile(`\$\{?TAG\b`)

func usesTagVar(run string) bool {
	return tagVarRe.MatchString(run)
}
