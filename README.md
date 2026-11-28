# loom

**Agent-First、插件化的协议 CLI** —— 一个薄 Go 宿主 + 子进程插件，把 DB / MQ / 文件等异构协议
编织成 agent 可直接消费的**单一 JSON 信封**。

```json
{"ok":true,"command":"db.query","instance":"app","plugin":"db-file",
 "result":{"columns":["id","name"],"rows":[[1,"zara"]]},"warnings":[],
 "error":null,"metrics":{"duration_ms":3},"exit_code":0}
```

Agent 不需要理解任何方言：只发一条命令、只解析一个信封、只看 `exit_code` 与 `error.code` 决策。

---

## 它解决什么

Agent 要读数据库、取消息、拉文件，而每个协议都有自己的一套方言、认证与错误语义。
常见做法是在 agent 里塞一堆驱动和 `if dialect`；loom 的做法是把协议适配切成**独立进程插件**，
宿主只保留三件事：

> **发现插件 → 守卫判定 → 输出信封**

于是：新增一个数据库 = 新增一个插件，**宿主代码零改动**；插件崩溃不拖垮宿主；agent 永远只见一种输出形状。

---

## 设计理念

工程契约（不变量、依赖规则、代码品味、门禁）在 **[AGENTS.md](AGENTS.md)** —— 它自足、可判定、不依赖其他文档编号。
这里只列骨架：

| 原则 | 落到 loom 上的一句话 |
|---|---|
| **KISS** | 宿主只做发现 / 守卫 / 信封，其余一律下沉插件 |
| **DRY** | 一份事实一个来源：SQL 只在宿主切分一次，插件不得重切 |
| **SOLID** | 接口只在边界：宿主面向"能力名 + manifest"，永不面向具体插件类型 |
| **高内聚** | 一个包一句话说清职责；没有 `util` / `common` 包 |
| **低耦合** | 只有两条依赖：宿主 → SDK、插件 → SDK |
| **高扩展** | 加驱动 = 加独立 module + 一份自述 manifest |
| **组合优于自研** | **不自研任何客户端**；协议一律用官方 / 事实标准库 |

两条最容易被误解、也最常被追问的：

- **安全默认 ≠ 能力上限。** 默认全只读是**策略**，不是天花板。写能力（含安全子集 DDL）被策略显式授权后完全可用，agent 可以把它当**完整数据库客户端**用。
- **不自研客户端。** 手写 RESP / 数据库握手 / YAML 解析一律拒绝。唯一例外是宿主插件传输层 —— 因为「只 import go-plugin 客户端的空程序」实测就有 **10.66 MB**，单这一条依赖已越过 10 MB 体积门禁本身；该层只做协议机械动作，复用 `yamux` + `net/rpc`，并且一旦上游出现无 gRPC 依赖的轻量客户端就整体删除。

---

## 架构

```
┌─────────┐   stdout（单行 JSON 信封）   ┌──────────────┐   net/rpc / yamux   ┌────────────────────┐
│  Agent  │ ──────────────────────────▶ │   loom 宿主   │ ──────────────────▶ │ loom-plugin-<k>-<d> │
│(LLM/脚本)│ ◀────────────────────────── │   零协议库    │                     │  子进程 + manifest  │
└─────────┘                             └──────┬───────┘                     └────────────────────┘
                                               │ 守卫：方言分类 + 写策略（fail-closed）
```

- **进程隔离**：每 instance 一进程，崩溃不传染；请求带实例标识与截止时间，可软取消。
- **宿主零协议库**：`cmd/loom` + `internal/*` 不 import go-plugin / gRPC / protobuf；协议库只出现在 `sdk/plugin`。
- **能力自述**：方言与入参 schema 由 manifest 声明，缺失即拒绝加载（fail-closed）。
- **诊断干净**：正常路径 stderr 为空，插件内部调试日志已静默。

---

## 当前能力

宿主命令面：

| 命令 | 说明 |
|---|---|
| `db` | `query` / `write` / `schema`（连接级只读双保险） |
| `mq` | `consume` / `publish` |
| `file` | `list` / `open` / `write` / `delete` |
| `plugin` | `list` / `show`（读 manifest） |
| `schema` | 能力自省（JSON Schema 合成） |
| `status` | 实例与插件状态 |
| `audit` | 审计检索与校验 |
| `config` `init` `doctor` `version` `echo` | 配置 / 初始化 / 自检 / 版本 / 链路测试 |

插件能力（全部为真实客户端，生产路径无本地替代后端）：

| 能力 | 插件 | 引擎 | 状态 |
|---|---|---|---|
| `db.*` | `db-file` | `modernc.org/sqlite`（纯 Go，CGO=0） | ✅ 端到端实测：CRUD / DDL / 多语句 / 事务原子性 / 守卫 / 只读连接 |
| `db.*` | `db-postgres` | `jackc/pgx/v5`（`guard.dialect=postgres`） | ✅ 协议 / 守卫 / 只读单测 + CLI 全链；真实实例 rows 断言待服务环境补测 |
| `db.*` | `db-redis` | `redis/go-redis/v9`（官方） | ✅ 真连 DSN、命令方言守卫、TTL 归读、引号解析、`CONNECT_FAILED`；CLI E2E 需 `LOOM_TEST_REDIS_DSN` |
| `mq.*` | `mq-kafka` | `segmentio/kafka-go` | ✅ 配置 / 有界消费 / 只读双保险单测；真实 broker 断言待服务环境补测 |
| `file.*` | `file-sftp` | `pkg/sftp` + `x/crypto/ssh` | ✅ 进程内真实 SSH+SFTP 端到端（读写列删 / 截断 / root 越界 / host key pinning） |
| `echo.*` | `echo` | — | ✅ 链路 / golden / 混沌（stdout 污染 → `PLUGIN_CRASHED`） |

---

## 快速开始（Hello, DB）

```powershell
$env:CGO_ENABLED='0'; $env:GOPROXY='https://goproxy.cn,direct'

# 1. 构建宿主（纯净版，不含任何插件）
go build -ldflags="-s -w" -o loom.exe ./cmd/loom

# 2. 初始化主目录：生成 config.yaml 骨架 + plugins/ 目录
.\loom.exe init

# 3. 构建一个驱动插件（每个插件是独立 module），放进插件目录
cd plugins/db-file; go build -o ..\..\loom-plugin-db-file.exe .; cd ..\..
Move-Item loom-plugin-db-file.exe $env:LOOM_HOME\plugins\   # 未设 LOOM_HOME 时默认 ~\.loom\plugins\
```

写配置 —— 规范形态是 `kind:driver`（`$LOOM_HOME/config.yaml`）：

```yaml
version: 1
instances:
  app:
    plugin: "db:file"
    config:
      dsn: "C:/demo/app.db"
```

```powershell
# 4. 默认只读：查询可用，写被拒（READONLY_VIOLATION，退出码 3）
.\loom.exe db query  --instance app --sql "SELECT 1 AS n"

# 5. 要写，显式授权（$LOOM_HOME/write-policy.yaml）
#    version: 1
#    allow:
#      - service: db.write
#        instance: app
#        operations: [INSERT, UPDATE, DELETE, CREATE, ALTER, DROP]
.\loom.exe db write  --instance app --sql "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"
.\loom.exe db write  --instance app --sql "INSERT INTO t (v) VALUES ('a'), ('b')"
.\loom.exe db query  --instance app --sql "SELECT * FROM t"
```

> **首次使用注意**：只读连接对不存在的 SQLite 文件会 `CONNECT_FAILED`（fail-closed，不静默建库）。
> 先跑一次被策略授权的 `CREATE TABLE`，库文件就会被创建，之后查询正常。
>
> **策略边界**：无策略文件 = 全只读。DDL 只放行 `TABLE` / `INDEX` / `VIEW` / `SEQUENCE`；
> `FUNCTION` / `PROCEDURE` / `TRIGGER` / `EXTENSION` / `DATABASE` / `SCHEMA` / `USER` / `ROLE` 永久拒绝，
> 与策略无关。策略文件在非 Windows 平台要求 `0600`（Windows 无 POSIX 权限语义，best-effort 跳过）。

---

## 目录结构

```
├─ cmd/loom        宿主入口（唯一可执行门面）
├─ internal/       宿主：registry / guard / policy / runtime / envelope / audit / credentials
├─ sdk/            client（宿主调用面）+ plugin（插件服务端）+ types（唯一共享类型面）
├─ plugins/        驱动插件，每个独立 module（db-file / db-postgres / db-redis / mq-kafka / file-sftp / echo）
├─ docs/           设计文档与决策记录（ADR）
├─ scripts/        验收脚本（acceptance-db.sh）
└─ testdata/golden JSON golden 基线
```

---

## 构建 / 测试 / 门禁

```powershell
$env:GOPROXY='https://goproxy.cn,direct'

gofmt -l .                 # 必须为空
go vet ./...
go test ./...              # 宿主全部包
# 每个插件是独立 module，需各自执行：
cd plugins/db-file; go test ./...; cd ..\..
# （db-postgres / db-redis / mq-kafka / file-sftp / echo 同理）

# 体积门禁（I9：<10MB）
$env:CGO_ENABLED='0'; go build -ldflags="-s -w" -o loom.exe ./cmd/loom
(Get-Item loom.exe).Length / 1MB      # 当前实测 6.05 MB

# 完整客户端验收（31 项断言：连接 / DDL / DML / 查询 / 原子性 / 安全 / 协议）
bash scripts/acceptance-db.sh sqlite
REDIS_DSN=redis://127.0.0.1:6379/0 bash scripts/acceptance-db.sh redis
```

CI（`.github/workflows/ci.yml`）：三平台 build + vet + test + 体积断言 + golden，另有 `lint`（gofmt + govulncheck）与 `fuzz-smoke`。本地统一入口：[Taskfile.yml](Taskfile.yml) / [Makefile](Makefile)。

---

## 里程碑

| 里程碑 | 内容 | 状态 |
|---|---|---|
| **M1** | 宿主骨架 + SDK + echo 插件 + 信封（draft-07 schema / status 生命周期 / Taskfile / CI） | ✅ |
| **M2** | 只读守卫 + SQL/Redis 方言分类器 + db-file + db-redis + config_schemas | ✅ |
| **M3** | 第一方驱动：db-postgres / db-redis / mq-kafka / file-sftp | ✅（PG / Kafka 真实服务端断言待环境；MySQL / Oracle 未做） |
| **M4** | 生态工具：`loom plugin init/build/install/uninstall/doctor` | ⏳ 未开始 |
| **M5** | 策略 / 凭据 / 审计闭环 | 🚧 写策略与凭据已实现；审计落盘未接线 |

> 验收报告：[docs/10-acceptance.md](docs/10-acceptance.md)（真实回归，无 mock：宿主 6.05 MB、六个插件 module 全绿）。

---

## 兼容目标

单一插件系统接入 **oracle / postgresql / redis / mysql / oceanbase / kafka / mqtt / sftp** 等协议。
路径一致：每个目标 = 一个 `loom-plugin-<kind>-<driver>` 独立 module + manifest 自述 `guard.dialect`
与入参 schema，**宿主零改动**。

---

## 文档与契约

- **工程契约（必读，自足）**：[AGENTS.md](AGENTS.md) —— 设计理念、不变量、依赖规则、代码品味、门禁。
- **设计与决策记录**：[docs/README.md](docs/README.md)

## 许可证

未设置 —— 项目私有原型阶段。
