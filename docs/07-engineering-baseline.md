# loom 工程基线（现代技术栈 · 工具链 · CI · 工程实践）

- 状态：正式（Ratified）。实现/CI 必须满足本文件；任何偏离写入 ADR 并经 N12 同步。
- 覆盖需求：N11、N12、N7。

---

## 1. 技术栈（选型即 ADR 的落点）

| 层 | 选型 | 版本/理由 |
|---|---|---|
| 语言 | Go | 本机 1.26.4；要求 >=1.22（泛型、slog、errors.Join 等） |
| 插件基座 | hashicorp/go-plugin v1 | net/rpc 默认（ADR-001） |
| CLI | spf13/cobra v1 | 命令树 + flag；零额外体积可观 |
| 配置/策略 | gopkg.in/yaml.v3 | 读 config/plugin.yaml/策略 |
| 语义版本 | Masterminds/semver/v3 | sdkVersion 约束解析 |
| 日志 | 标准库 `log/slog` | 现代；零依赖（ADR-006） |
| JSON Schema 校验 | santhosh-tekuri/jsonschema/v6（或 xeipuuv 旧版） | 校验 configSchema（draft-07）；v6 支持 2019-09，**须先实测 draft-07 兼容**（`$schema` 声明 + 子集特性），不兼容则用 xeipuuv v5 或裁剪 v6（L6，M1 前验证） |
| 凭据 | 99designs/keyring v1（可选 tag） | 系统钥匙串（ADR-003） |
| DB 驱动 | pgx/v5、go-sql-driver/mysql、sijms/go-ora v3、go-redis/v9 | 全纯 Go（ADR-002） |
| MQ | segmentio/kafka-go、eclipse/paho.mqtt.golang | 纯 Go |
| 文件 | pkg/sftp + golang.org/x/crypto/ssh | 纯 Go |
| 构建/任务 | go-task 优先（Taskfile.yml）+ Makefile 兼容 | 跨平台统一；也可直接用 go build |
| 发布 | goreleaser（跨平台产物 + 体积断言脚本） | 现代发布 |
| 格式化/静态分析 | gofumpt、go vet、staticcheck、golangci-lint、govulncheck | CI 必须全绿 |
| 测试 | 标准库 testing、go test -fuzz、testcontainers-go（可选集成）、golden file | 分见 08 |

> 选型硬门槛：任何新增依赖若引入 CGO/外部动态库 → 必须先 ADR + 评审（N7 第 4 行）。协议驱动只允许出现在插件模块（N8）。

> **许可证事实（2026-11-28 复核，Round 3）**：全部选型均为**独立分发友好的宽松许可**——cobra(MIT)、yaml.v3(MIT+Apache-2.0)、semver/v3(MIT)、jsonschema/v6(BSD-2-Clause，支持 draft-7/6/4 + 2019-09/2020-12)、keyring(MIT)、pgx/v5(MIT)、go-sql-driver/mysql(MPL-2.0)、go-ora/v3(MPL-2.0)、go-redis/v9(BSD-2-Clause)、kafka-go(MIT)、paho.mqtt.golang(EPL-2.0 + EDL-1.0，*如对外分发需注意 EPL 的链接条款*)、pkg/sftp + x/crypto(MIT/BSD)、go-plugin(MIT)、goreleaser(MIT)。**例外**：golangci-lint 为 **GPL-3.0**，但它是**构建期 CI 工具**（不经链接、不进发布产物），对 loom 的许可无传染；如团队有 GPL 顾虑可换 staticcheck 组合替代。

## 2. 仓库与模块布局（ADR-007）

```
loom/  (module github.com/loom-cli/loom)
├── go.work                 # 串联 ./、./sdk、./plugins/*
├── go.mod                  # 宿主（零协议依赖）
├── cmd/loom/main.go
├── internal/{cli,config,registry,runtime,guard,envelope,policy,credentials,audit}
├── sdk/                    # module github.com/loom-cli/loom-sdk
│   ├── plugin/  types/  testing/
├── plugins/
│   ├── db-postgres/  db-mysql/  db-oracle/  db-redis/
│   ├── mq-kafka/  mq-mqtt/
│   └── file-sftp/          # 各独立 module
├── docs/
└── testdata/golden/
```

## 3. CI 流水线（GitHub Actions 三平台）

| Stage | 内容 |
|---|---|
| lint | golangci-lint（含 gofumpt 检查）、govulncheck |
| vet/test | `go vet ./...`；`go test -race ./...`（ubuntu 全量） |
| fuzz | `go test -fuzz=FuzzGuard...` 短时冒烟（CI 跑 30–60s，本地全量） |
| build | `CGO_ENABLED=0` 三平台；体积断言；`-ldflags="-s -w"` |
| golden | `loom version/schema/echo` 输出比对（三平台按白名单归一化） |
| e2e | testcontainers 起 PG/Redis/Kafka/SFTP（可选，有 docker 时） |
| release | goreleaser 三平台产物 + checksum + SBOM（可选） |

- 门禁：lint/vet/test/fuzz/build/golden 全绿才可合并（N11/N12）。

## 4. 语义版本策略

- 宿主与 SDK 均 SemVer；manifest `sdkVersion` 约束宿主兼容范围（04 §3）。
- 破坏性变更（03 §6.3）⇒ 主版本；新增能力/字段 ⇒ 次版本；修复 ⇒ 补丁。
- changelog 引用需求编号（N12）。

## 5. 文档即契约（N12）

1. **PR 规则**：触碰行为（信封字段/退出码/能力/安全策略/平台行为/CLI 语法）→ 必须同步 docs/ 对应文件 + RTM（README）。
2. **CI 检查**：`docs/README.md` 的需求追溯矩阵每个 F/N 编号有实现引用；`docs/*.md` 内部链接不 404。
3. **评审**：ADR 变更需评审；安全相关变更必须过 05 的安全检查单。

## 6. 质量与可复现

- `go.sum` 锁定；`tools.go` 固定 lint 版本。
- `Makefile`/`Taskfile.yml` 提供 `build/test/lint/fuzz/golden/release` 目标，三平台一致。
- 空载体积基线记录在 `docs/08-implementation.md`（M1 实测写入）。