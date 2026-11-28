# loom

**Agent-First、插件化的协议 CLI** —— 极简 Go 宿主 + 子进程插件，把 DB / MQ / 文件等异构协议编织成 Agent 可直接消费的 JSON 信封命令行。

> 设计文档在 [`docs/`](docs/README.md)（00–09，权威契约，已到 Review 3）。本文档是入口与现状快照，与代码保持同步；不一致时以 docs 为准。

## 为什么是 loom

Agent 要读数据库、取消息、拉文件，但每个协议都有一堆方言。loom 把"协议适配"切成**子进程插件**，宿主只做三件事：**发现插件 → 宿主层守卫判定 → 输出单行 JSON 信封**。Agent 无需理解各协议方言，只消 `loom db query --instance prod 'SELECT ...'` 就拿到一个稳定信封。

```
┌─────────────┐   stdout(JSON 信封)   ┌──────────────┐   net/rpc(yamux)   ┌──────────────────┐
│   Agent     │ ─────────────────────► │  loom 宿主    │ ─────────────────► │ loom-plugin-<k>-<d> │
│ (LLM/脚本)  │ ◄───────────────────── │ (零协议库)    │                    │  (子进程, 独有manifest) │
└─────────────┘                        └──────┬───────┘                    └──────────────────┘
                                              │ 守卫: SQL/Redis 方言分类 + 写策略 fail-closed
```

**核心设计原则**（详见 [00-vision.md](docs/00-vision.md)）：

- **Agent-First stdout**：stdout 只能是单行 JSON 信封（ADR-006）；人类可读信息走 stderr。
- **安全默认**：一切只读；写操作需显式策略放行 + 宿主只读守卫双保险（N4/N5）。
- **一切皆插件**：宿主零驱动、零方言感知——驱动 = 插件（ADR-012），守卫文法 = 插件自述 `guard.dialect`（ADR-013）。接入新数据库/新协议**只需新增插件，宿主代码零改动**。
- **纯净极简**：单二进制空载 <10MB；宿主零 go-plugin/gRPC/protobuf 依赖（宿主自研极简 net/rpc 客户端，ADR-011）。
- **进程隔离**：插件崩溃不拖垮宿主，每 instance 独立进程（ADR-010）。

## 当前能力（与代码一致）

宿主命令面（`loom [command]`）：

| 命令 | 说明 |
|---|---|
| `db` | 数据库能力 `query` / `write` / `schema` |
| `mq` | 消息队列能力 `consume` / `publish` |
| `file` | 文件能力 `list` / `open` / `write` / `delete` |
| `echo` | 测试插件（M1 链路验证） |
| `plugin` | 插件管理：`list`（列出可用插件）/ `show`（读 manifest） |
| `schema` | 能力自省（JSON Schema 合成） |
| `status` | 实例与插件状态 |
| `audit` | 审计记录检索与校验 |
| `config` `init` `doctor` `version` | 配置 / 初始化 / 自检 / 版本 |

已实现插件能力：

| 能力名 | 实现插件 | 引擎 | 状态 |
|---|---|---|---|
| `db.query` / `db.write` / `db.schema` | `db-file` | modernc sqlite（纯 Go CGO=0） | ✅ 端到端实测（含守卫/写策略/只读连接） |
| `db.query` / `db.write` / `db.schema` | `db-redis` | **官方 `redis/go-redis/v9`** 真连 `DSN`（ADR-024） | ✅ 单测真连（miniredis 仅作测试服务端）：命令方言守卫、TTL/PTTL 归读、写命令进策略词表、引号解析、`CONNECT_FAILED` |
| `db.query` / `db.write` / `db.schema` | `db-postgres` | pgx v5（`guard.dialect=postgres`） | ✅ 协议/守卫/只读连接单测 + CLI 全链实测；真实 PG 实例的 rows 断言待有服务环境补测 |
| `mq.consume` / `mq.publish` | `mq-kafka` | segmentio/kafka-go（`brokers`/`topic_prefix`） | ✅ 配置/一次性有界消费/只读双保险单测；真实 broker 的消息断言待有服务环境补测 |
| `file.list` / `file.open` / `file.write` / `file.delete` | `file-sftp` | pkg/sftp + x/crypto/ssh | ✅ 进程内**真实 SSH+SFTP 服务端**端到端（读写列删、截断、root 越界、host key pinning） |
| `echo.echo` | `echo` | — | ✅ 链路/golden/混沌测试 |

> 三类能力（db / mq / file）均有实现插件，`SERVICE_NOT_AVAILABLE` 不再出现在正常配置下。

## 快速开始（Hello, DB）

```powershell
# 1. 构建宿主（纯净版，不含任何插件）
$env:CGO_ENABLED='0'; $env:GOPROXY='https://goproxy.cn,direct'
go build -ldflags="-s -w" -o loom.exe ./cmd/loom

# 2. 构建一个插件（每个插件是独立 module）
cd plugins/db-file; go build -o loom-plugin-db-file.exe .; cd ../..
mkdir $env:TEMP\demo-plugins
mv plugins\db-file\loom-plugin-db-file.exe $env:TEMP\demo-plugins\

# 3. 初始化主目录（生成 ~/.loom/config.yaml 骨架）
.\loom.exe init

# 4. 配置一个实例 + 初始化本地库 + 查询（信封输出）
#    config.yaml:
#    version: 1
#    instances:
#      - id: app
#        plugin: "db:file"
#        config:
#          dsn: "C:/demo/app.db"
.\loom.exe db query --instance app --sql "SELECT id, name FROM users WHERE id=1"
    # => {"ok":true,"command":"db.query",...,"result":{"columns":["id","name"],"rows":[[1,"zara"]]},...}
```

> Windows 下安装插件：把 `loom-plugin-*.exe` 放到 `$LOOM_HOME/plugins/`（或 `--plugin-dir` 指定目录）即可被发现。

## 目录结构

```
├─ cmd/loom        宿主入口（唯一可执行门面）
├─ internal/       宿主内部（registry 发现 / guard 守卫 / policy 写策略 / runtime 进程 / envelope 信封 …）
├─ sdk/            SDK：client（宿主内嵌调用方）+ plugin（插件服务端）+ types（共享类型）
├─ plugins/        插件（每个独立 module）
├─ docs/           00–09 权威设计文档 + Review 记录
└─ testdata/golden JSON golden 基线
```

## 构建 / 测试 / 体积

```powershell
$env:GOPROXY='https://goproxy.cn,direct'   # Windows 必设（代理加速）

go build ./...       # 宿主 + sdk + 所有插件（go.work 串联）
go vet ./...
go test ./...        # 全量（含守卫语料 / 策略 / 凭据 / 审计 / 集成）

# 体积门禁（N3：<10MB）：
$env:CGO_ENABLED='0'
go build -ldflags="-s -w" -o loom.exe ./cmd/loom
Get-Item loom.exe | Select-Object Length   # 实测 5.96MB
```

CI（`.github/workflows/ci.yml`）：三平台 build + vet + test + 体积断言 + golden；另有 `lint` job（gofmt+govulncheck）与 `fuzz-smoke` job（guard fuzz 冒烟）。本地统一入口见 [Taskfile.yml](Taskfile.yml) / [Makefile](Makefile)（build/test/lint/fuzz/golden/release）。

## 里程碑路线（docs/08-implementation.md 权威）

| 里程碑 | 内容 | 状态 |
|---|---|---|
| **M1** | 宿主骨架 + SDK + echo 插件 + 信封（draft-07 schema、生命周期 status、Taskfile/CI 全齐） | ✅ 完成 |
| **M2** | 只读守卫 + SQL/Redis 方言分类器 + db-file 文件型插件（SQLite 本地验证）+ db-redis 真实协议接入 + config_schemas | ✅ 完成（含 ADR-022 语句序列下发、ADR-023 DDL 策略化） |
| **M3** | 第一方驱动插件：db-postgres / db-redis / mq-kafka / file-sftp（+ mysql/oracle 视需要） | ✅ 完成（四插件全部落地；PG/Kafka 的真实服务端 rows/messages 断言待有服务环境补测，Oracle 专项未做） |
| **M4** | 生态工具：`loom plugin init/build/install/uninstall/status/doctor` | ⏳ 未开始 |
| **M5** | 策略与自省 + 凭据 + 审计闭环 | 🚧 部分（写策略/凭据已实现；审计落盘未接线） |

> **M1+M2+M3 验证报告**：[docs/10-acceptance.md](docs/10-acceptance.md)（真实回归，无 mock——宿主 6.1MB、六个插件 module 全绿、schema draft-07/status 生命周期/读写/守卫/路径越界/环境最小化全链实测）。
> **完整客户端验收**：`bash scripts/acceptance-db.sh sqlite`（31 项断言：连接 / DDL / DML / 查询 / 原子性 / 安全 / 协议）。
> **架构现状一句话**："一切皆插件"的机制底座已成立（新驱动=新增插件+自述方言/入参 schema，宿主零改动）；补齐 M4 构建工具链即开箱即用。

## 兼容目标（用户需求）

单一插件系统接入多协议：**oracle / postgresql / redis / mysql / oceanbase / kafka / mqtt / sftp** 等。实现方式：每个目标 = 一个 `loom-plugin-<kind>-<driver>` 插件 + manifest 自述 `guard.dialect`，宿主零改动。

## 文档

入口 [docs/README.md](docs/README.md)；变更一律记录在 [docs/09-review-log.md](docs/09-review-log.md)（N12 文档即契约）。

## 许可证

（未设置——项目私有原型阶段。）