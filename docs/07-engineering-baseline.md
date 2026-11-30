# loom 工程基线（现代技术栈 · 工具链 · CI · 工程实践）

- 状态：正式（Ratified）。实现/CI 必须满足本文件；任何偏离写入 ADR 并经 N12 同步。
- 覆盖需求：N11、N12、N7。

---

## 1. 技术栈（选型即 ADR 的落点）

| 层 | 选型 | 落点 |
|---|---|---|
| 语言 | Go 1.26.11 | 宿主与全部插件；`CGO_ENABLED=0`。版本以各 `go.mod` 的 `go` 指令为唯一来源，CI 用 `go-version-file` 读取 |
| 插件基座 | hashicorp/go-plugin v1.7.0（仅 `sdk/plugin`） | ADR-001 |
| 插件 wire 客户端 | 自研极简 net/rpc（仅 yamux + stdlib） | ADR-011（唯一自研例外） |
| CLI | spf13/cobra v1 | 宿主命令树 + flag |
| 配置 | gopkg.in/yaml.v3 | 读 `config.yaml` / `plugin.yaml` |
| 日志 | 标准库 `log/slog` | ADR-006（零依赖） |
| 凭据 | github.com/zalando/go-keyring v0.2 | ADR-003（纯 Go，默认构建即启用，无 build tag） |
| 文件型 SQL | modernc.org/sqlite v1.52 | `plugins/db-file`（纯 Go，CGO=0） |
| PostgreSQL | jackc/pgx/v5 v5.7 | `plugins/db-postgres` |
| Redis | redis/go-redis/v9 v9.24 | `plugins/db-redis` |
| MySQL | go-sql-driver/mysql v1.9（官方，`multiStatements`） | `plugins/db-mysql` |
| Oracle | sijms/go-ora/v3（纯 Go，免 Instant Client、免 CGO） | `plugins/db-oracle` |
| MQTT | eclipse/paho.mqtt.golang v1.5（官方） | `plugins/mq-mqtt` |
| Kafka | segmentio/kafka-go v0.4 | `plugins/mq-kafka` |
| SFTP | pkg/sftp + golang.org/x/crypto/ssh | `plugins/file-sftp` |
| 测试服务端 | alicebob/miniredis（仅 `_test.go`） | 测试替身，不进产物 |
| 构建/任务 | go-task（Taskfile.yml）+ Makefile 兼容 | 跨平台统一；也可 `go build` |

> 选型硬门槛：任何新增依赖若引入 CGO/外部动态库 → 必须先 ADR + 评审（N7 第 4 行）。协议驱动只允许出现在插件模块（N8）。
>
> 表内即为**当前实际依赖**，与各 `go.mod` 一致（含 M3 落地的 MySQL / Oracle / MQTT）。未列入的选型即未引入：宿主不解析语义版本（`SDKVersion` 0.x 全等比较，见 sdk/types）、不校验 JSON Schema（`config_schemas` 只合成不校验，ADR-016，唯一例外是 `enum` 成员判断与 `internal/schemacheck` 的出参对账）。

> **许可证事实**：全部依赖均为**独立分发友好的宽松许可**——cobra(MIT)、yaml.v3(MIT+Apache-2.0)、yamux(MPL-2.0)、go-keyring(MIT)、go-plugin(MIT)、modernc-sqlite(BSD-3-Clause)、pgx/v5(MIT)、go-redis/v9(BSD-2-Clause)、kafka-go(MIT)、pkg/sftp(BSD-2-Clause)、x/crypto(BSD-3-Clause)、miniredis(MIT，测试专用，不进产物)。无 GPL/AGPL 依赖。

## 2. 仓库与模块布局（ADR-007）

```
loom/  (module github.com/loom-cli/loom)
├── go.work                 # 串联 ./、./sdk、./plugins/*
├── go.mod                  # 宿主（零协议依赖）
├── cmd/loom/main.go
├── internal/{cli,config,registry,runtime,envelope,credentials,audit,pathroot,schemacheck}
├── sdk/                    # module github.com/loom-cli/loom-sdk
│   ├── plugin/  types/  client/  testing/
├── plugins/
│   ├── db-file/  db-postgres/  db-mysql/  db-oracle/  db-redis/
│   ├── mq-kafka/  mq-mqtt/
│   ├── file-sftp/  cache-memory/  echo/   # 各独立 module
├── docs/
└── testdata/golden/
```

> 宿主侧**没有** `internal/guard` / `internal/policy`：授权归目标系统（ADR-027，08 §2.1）。

## 3. CI 流水线（GitHub Actions 三平台）

> 本节描述**仓库里实际运行的** `.github/workflows/ci.yml`。计划中但尚未接入流水线的项单独列在 §3.1，不得当作已生效门禁。

| Job | 内容 |
|---|---|
| `lint` | `gofmt -l .` 必须为空；`govulncheck ./...`；插件隔离 grep 门禁（插件 go.mod 不得 require 宿主/其他插件，源码不得 import 宿主 `internal`/`cmd`） |
| `fuzz-smoke` | `go test ./internal/pathroot/ -fuzz=FuzzWithin`，60s（路径边界不变量：不 panic、成功结论必须在 root 内、失败只能是 `PluginError`） |
| `build-vet-test` | 三平台 matrix（ubuntu / macos / windows）：`CGO_ENABLED=0` + `-ldflags="-s -w"` 构建宿主并断言体积 <10MB；构建 9 个插件；`go vet` / `go test` 覆盖宿主 + SDK + 10 个插件 module（ubuntu 额外 `-race`）；末段 golden step：`TestGoldenFiles` / `TestVersionGoldenShape` / `TestExemptCommandsNoInstanceNoPlugin`。其中 `TestDocsConsistentWithTree` 断言目录树/插件清单与磁盘一致（07 §2 ↔ `internal/*`/`plugins/*`） |
| `e2e-backends` | services 容器（postgres:17 / mysql:8.0 / redis:7）+ `scripts/acceptance-backend.sh` 冒烟：连/读/写/错误原文/协议契约（`envelope_version`、`exit_code` 恒等、instance/plugin 定位）。与 `acceptance-db.sh`（完整客户端验收）分工见 09 §8.17 |

- 门禁：`lint` / `fuzz-smoke` / `build-vet-test`（含 golden step）/ `e2e-backends` 全绿才可合并（N11/N12）。
- 失败可诊断性：Actions 的 step 日志要登录才能读（公开仓库亦如此），故两处失败路径都产出 GitHub annotation，无凭证即可定位——单测由 `scripts/ci-go-test.sh` 包装 `go test`（失败用例名 + 断言位置），后端冒烟由 `scripts/acceptance-backend.sh` 的 `bad()`（断言描述 + 信封片段）。包装不改变门禁语义：退出码与 `go test` 恒等。

### 3.1 计划中（未接入 CI，不当门禁）

| 项 | 现状 |
|---|---|
| golangci-lint | 未引入；当前以 `gofmt -l` + `go vet` 覆盖，引入需先补配置与门槛 |
| goreleaser 发布（checksum / SBOM） | 未接入；`make release` 目标保留但未在 CI 运行 |
| RTM 覆盖检查 | 未接入；`TestDocsConsistentWithTree` 只做目录树/清单/链接，不解析追溯矩阵 |

## 4. 语义版本策略

- 宿主与 SDK 均 SemVer；manifest `sdkVersion` 约束宿主兼容范围（04 §3）。
- 破坏性变更（03 §6.3）⇒ 主版本；新增能力/字段 ⇒ 次版本；修复 ⇒ 补丁。
- changelog 引用需求编号（N12）。

## 5. 文档即契约（N12）

1. **PR 规则**：触碰行为（信封字段/退出码/能力/安全策略/平台行为/CLI 语法）→ 必须同步 docs/ 对应文件 + RTM（README）。
2. **CI 检查**：`docs/*.md` 内部链接不 404、目录树/插件清单与磁盘一致（`TestDocsConsistentWithTree`，07 §3）；`docs/README.md` 追溯矩阵每个 F/N 编号都能在 01 里找到对应条目——**尚未接入 CI**（见 §3.1），当前靠评审。
3. **评审**：ADR 变更需评审；安全相关变更必须过 05 的安全检查单。

## 6. 质量与可复现

- `go.sum` 锁定；`tools.go` 固定 lint 版本。
- `Makefile`/`Taskfile.yml` 提供 `build/test/lint/fuzz/golden/release` 目标，三平台一致。
- 空载体积基线记录在 `docs/08-implementation.md`（M1 实测写入）。