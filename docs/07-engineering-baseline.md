# loom 工程基线（现代技术栈 · 工具链 · CI · 工程实践）

- 状态：正式（Ratified）。实现/CI 必须满足本文件；任何偏离写入 ADR 并经 N12 同步。
- 覆盖需求：N11、N12、N7。

---

## 1. 技术栈（选型即 ADR 的落点）

| 层 | 选型 | 落点 |
|---|---|---|
| 语言 | Go 1.26.4 | 宿主与全部插件；`CGO_ENABLED=0` |
| 插件基座 | hashicorp/go-plugin v1.7.0（仅 `sdk/plugin`） | ADR-001 |
| 插件 wire 客户端 | 自研极简 net/rpc（仅 yamux + stdlib） | ADR-011（唯一自研例外） |
| CLI | spf13/cobra v1 | 宿主命令树 + flag |
| 配置 | gopkg.in/yaml.v3 | 读 `config.yaml` / `plugin.yaml` |
| 日志 | 标准库 `log/slog` | ADR-006（零依赖） |
| 凭据 | github.com/zalando/go-keyring v0.2 | ADR-003（纯 Go，默认构建即启用，无 build tag） |
| 文件型 SQL | modernc.org/sqlite v1.52 | `plugins/db-file`（纯 Go，CGO=0） |
| PostgreSQL | jackc/pgx/v5 v5.7 | `plugins/db-postgres` |
| Redis | redis/go-redis/v9 v9.24 | `plugins/db-redis` |
| Kafka | segmentio/kafka-go v0.4 | `plugins/mq-kafka` |
| SFTP | pkg/sftp + golang.org/x/crypto/ssh | `plugins/file-sftp` |
| 测试服务端 | alicebob/miniredis（仅 `_test.go`） | 测试替身，不进产物 |
| 构建/任务 | go-task（Taskfile.yml）+ Makefile 兼容 | 跨平台统一；也可 `go build` |

> 选型硬门槛：任何新增依赖若引入 CGO/外部动态库 → 必须先 ADR + 评审（N7 第 4 行）。协议驱动只允许出现在插件模块（N8）。
>
> 表内即为**当前实际依赖**，与各 `go.mod` 一致。未列入的选型即未引入：宿主不解析语义版本（`SDKVersion` 0.x 全等比较，见 sdk/types）、不校验 JSON Schema（`config_schemas` 只合成不校验，ADR-016）。
>
> 后续待接驱动（MySQL / Oracle / MQTT）在落地时按 ADR-024 补入本表，不在表内预留。

> **许可证事实**：全部依赖均为**独立分发友好的宽松许可**——cobra(MIT)、yaml.v3(MIT+Apache-2.0)、yamux(MPL-2.0)、go-keyring(MIT)、go-plugin(MIT)、modernc-sqlite(BSD-3-Clause)、pgx/v5(MIT)、go-redis/v9(BSD-2-Clause)、kafka-go(MIT)、pkg/sftp(BSD-2-Clause)、x/crypto(BSD-3-Clause)、miniredis(MIT，测试专用，不进产物)。无 GPL/AGPL 依赖。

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