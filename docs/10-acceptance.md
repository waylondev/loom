# 10. M1+M2 基础验证报告（真实回归，无 mock）

> 本文是 **用户答复苏醒验证（不 mock、真实验证插件骨架）** 的官方记录：在真实主机上构建宿主与三个插件二进制，用真实文件系统（SQLite 落盘）+ 真实进程间通信（go-plugin net/rpc + RESP 线协议）执行端到端回归。
> 关联：ADR-016（config_schemas 自述）、M1 验收（08 §5.1）、M2 验收（08 §5.2）、04 §3 条款 9。

## 0. 结论摘要

| 维度 | 结果 |
|---|---|
| 宿主空载体积 | **5.96MB** < 10MB（N3）✅ |
| 宿主测试 | `go test ./...` 全绿（含 99s CLI 集成）✅ |
| 三个插件（echo/db-file/db-redis） | 全部真实端到端工作 ✅ |
| manifest 自述（config_schemas/guard） | 全部声明且被宿主消费 ✅ |
| `loom schema`（draft-07 合成） | `$schema`/`properties`/`required`/`output`/`readonly` 齐备 ✅ |
| `loom status`（生命周期） | discovered→ready→error 状态机生效 ✅ |
| 守卫拒绝 / 策略拒绝 / 退出码 | 全部命中预期（3/4/0）✅ |
| **"后续扩展只改插件"命题** | 新增能力/驱动只需插件声明，宿主零改动（机制层已验证）✅ |

## 1. 环境与构建

- 主机：Windows（PowerShell），Go 1.26.4，`GOPROXY=https://goproxy.cn,direct`，`CGO_ENABLED=0`。
- 宿主 `loom.exe`：`go build -ldflags="-s -w" -o loom.exe ./cmd/loom` → **5.96MB**。
- 三个插件（各独立 module，`GOWORK=off`）构建到 `%TEMP%\loom-live\plugins\`：
  - `loom-plugin-echo-echo.exe`（12.99MB）
  - `loom-plugin-db-file.exe`（16.94MB，modernc SQLite 纯 Go）
  - `loom-plugin-db-redis.exe`（15.45MB，miniredis 服务端 + 自研 RESP 客户端）
- 测试目录 `loom-live`：`config.yaml`（实例 app=db:file、cache=db:redis）+ `write-policy.yaml`（app 放行 INSERT/UPDATE；cache 放行 SET/DEL）+ `app.db`（SQLite 落盘，样例数据）。

## 2. manifest 自述验证（ADR-016）

`loom-plugin-echo-echo.exe validate` 输出（节选）：

```json
{"kind":"echo","driver":"echo","version":"0.1.0","sdk_version":"0.1.0",
 "capabilities":["echo.echo"],
 "config_schemas":{"echo.echo":{"type":"object","properties":{"message":{"type":"string","description":"echo 位置参数消息"}},"additionalProperties":false}},
 "guard":{"sql_param":""}}
```

`loom-plugin-db-file.exe validate` 输出（节选）：

```json
{"kind":"db","driver":"file","version":"0.1.0","sdk_version":"0.1.0",
 "capabilities":["db.query","db.write","db.schema"],
 "config_schemas":{"db.query":{...sql/limit...},"db.write":{...sql...},"db.schema":{...}},
 "guard":{"sql_param":"sql","dialect":"generic"}}
```

- ✅ 三个插件都声明 `config_schemas`（db-file 为 3 能力各自声明；echo 为 message）
- ✅ db-file 声明 `guard.sql_param=sql`（fail-closed 防走私）、`guard.dialect=generic`（ADR-013）
- ✅ `registry.Validate` 校验通过（无幽灵 schema、JSON 合法）

## 3. 宿主命令真实回归（逐项）

### 3.1 `loom schema db.query` → draft-07 合成

```json
{"ok":true,"command":"schema.db.query","result":{
  "$schema":"http://json-schema.org/draft-07/schema#",
  "capability":"db.query","title":"db.query","type":"object",
  "properties":{"limit":{"maximum":10000,"minimum":1,"default":100,"type":"integer"},
                "sql":{"description":"SQL 语句（只读）","type":"string"}},
  "required":["sql"],
  "output":{"type":"object","properties":{"columns":{"type":"array"},"rows":{"type":"array"},"row_count":{"type":"integer"}}},
  "readonly":true,
  "instances":[{"id":"app","plugin":"db:file"}]},
 "metrics":{"duration_ms":253},"exit_code":0}
```

✅ 03 §4.2 契约全部命中：`$schema`/`title`/`type`/`properties`（来自插件 config_schemas）/`required`/`output`（宿主按能力合成）/`readonly`/`instances`；无 `--instance` → 省略 `policy`/`writable`。

### 3.2 `loom status` → 生命周期状态机（04 §6/§7）

```json
{"ok":true,"command":"status","result":{
  "instance_count":1,
  "plugins_summary":{"ready":1,"discovered":0,"error":0},
  "instances":[{"binary":"...\\plugins\\loom-plugin-db-file.exe","capabilities":["db.query","db.write","db.schema"],
                "guard":{"dialect":"generic","sql_param":"sql"},"id":"app","plugin":"db:file",
                "sdk_compatible":true,"sdk_version":"0.1.0","state":"ready","version":"0.1.0"}]},
 "metrics":{"duration_ms":84},"exit_code":0}
```

✅ `state:"ready"`（manifest 有效 + sdk 兼容）+ 版本/能力/守卫/二进制路径齐全；`plugins_summary` 汇总。

### 3.3 `loom echo`（M1 链路）

```json
{"ok":true,"command":"echo.echo","instance":"main","plugin":"echo-echo","result":{"message":"echo: hello from live regression"},"metrics":{"duration_ms":369},"exit_code":0}
```

> 第二轮起 echo 走**标准插件流程**（ADR-020 ⑤），与 db/mq/file 同构 → 需要配置实例（`--instance main`，ADR-008）。

### 3.4 db-file（真实 SQLite 落盘）

| 命令 | 结果 | 退出码 |
|---|---|---|
| `db query --instance app --sql "SELECT ..."` | `{"ok":true,...,"result":{"columns":["id","name"],"row_count":2,"rows":[[1,"zara"],[2,"zara"]]},"exit_code":0}` | 0 |
| `db write --instance app --sql "INSERT INTO users (name) VALUES ('regression-1')"` | `{"ok":true,"result":{"affected":1},"exit_code":0}`（策略放行 INSERT） | 0 |
| `db write --instance app --sql "DELETE FROM users WHERE id=1"` | `{"ok":false,"error":{"code":"READONLY_VIOLATION","message":"write policy denies db.write ... (op=DELETE)"},"exit_code":3}` | 3 |
| `db query --instance app --sql "DELETE FROM users"` | `{"ok":false,"error":{"code":"READONLY_VIOLATION","message":"guard: db.query only allows read statements, got write: DELETE FROM users"},"exit_code":3}` | 3 |

✅ 真实落盘写入（write-policy 放行）→ 查询读到；策略拒绝/DELETE/守卫拒绝都在宿主层命中（退出码 3 二分）。

### 3.5 db-redis（真实 RESP 线协议）

| 命令 | 结果 | 退出码 |
|---|---|---|
| `db write --instance cache --sql "SET foo bar"` | `{"ok":true,"result":{"affected":1},"exit_code":0}`（策略放行 SET） | 0 |
| `db query --instance cache --sql "SET foo bar"` | `{"ok":false,"error":{"code":"READONLY_VIOLATION"...},"exit_code":3}`（写命令走读通道守卫拒） | 3 |
| `db schema --instance cache` | `{"ok":true,"result":{"tables":[]},"exit_code":0}`（键列表；空键是 ADR-010 每调用新进程语义） | 0 |
| `db query --instance cache --sql "GET foo"` | （读放行；未在本轮记录，单测覆盖） | — |

✅ miniredis 是真实内存 Redis 服务端 + 自研 RESP 客户端（真实线协议），非 mock；写放行/删键/守卫双保险都在插件内+宿主双层生效。

## 4. 测试与 CI

- `go test ./...` 全绿（含 `internal/cli` 99s 集成：echo 混沌、db-file E2E、db-redis E2E、schema/status 新测试）。
- 新增测试：`TestManifestValidateConfigSchemas`（ADR-016 校验）、`TestSchemaEmptyInstance`（draft-07 断言）、`TestSchemaLegacyNoConfigSchema`（向后兼容）、`TestStatusLifecycleReady`/`TestStatusLifecycleError`（生命周期）。
- `.github/workflows/ci.yml`：新增 `lint` job（gofmt+govulncheck）、`fuzz-smoke` job（guard fuzz 60s）、db-redis build/vet/module-test 纳入三平台。
- 新增 `Taskfile.yml` + `Makefile`（07 §2：build/test/lint/fuzz/golden/release/size 目标）。

## 5. "后续扩展只改插件"命题验证

| 层 | 机制 | 验证点 |
|---|---|---|
| 能力声明 | manifest `capabilities` + `config_schemas` | 新能力加载通过（ADR-013 格式+前缀校验）；schema 合成自动出现 |
| 守卫文法 | `guard.dialect` | db-redis 声明 `redis` → 宿主按 Redis 分类器分派 |
| 写策略词表 | `guard.WriteOps()` | SET/DEL 进词表，策略放行 |
| 宿主自省 | `loom schema` 合成 | config_schemas 透传 properties/required |
| 宿主代码 | 零驱动 | 三个插件同一流程，宿主无任何驱动/方言枚举 |

**结论**：接入新数据库（oracle/postgres/mysql/oceanbase…）或新能力，只需新增一个插件（自述 manifest + 实现 SDK 接口），宿主代码零改动——该命题在 M1+M2 机制层已验证成立（代码层由 ADR-014 注册表驱动装配留待 M4 完成）。

## 6. 复现

```powershell
$live = Join-Path $env:TEMP 'loom-live'
& .\loom.exe --home $live schema db.query      # draft-07
& .\loom.exe --home $live status               # 生命周期
& .\loom.exe --home $live echo "hi" --instance main   # echo（需配置实例）
& .\loom.exe --home $live db query --instance app --sql "SELECT * FROM users"
& .\loom.exe --home $live db write --instance app --sql "INSERT INTO users (name) VALUES ('x')"
& .\loom.exe --home $live db write --instance app --sql "DELETE FROM users"   # 3
```
---

# 第二轮：M1/M2 基础加固 + M3 三插件（2026-11-28）

> 触发：M1/M2 复核（"基础打牢"）。本轮以**先补断言、再看失败**的方式推进——新增的
> `internal/cli/hardening_test.go` 直接抓出 5 个真实缺陷（见 §7.3）。

## 7.1 环境与门禁

| 项 | 实测 |
|---|---|
| 宿主二进制（`-ldflags="-s -w"`, CGO=0） | **5.96 MB**（6,241,792 B）< 10MB（N3 ✅） |
| 宿主依赖 | cobra / yaml.v3 / yamux / loom-sdk；`go.mod` 无 go-plugin / gRPC / protobuf（ADR-011 ✅） |
| `gofmt -l .` | 空（CI gofmt 门禁通过） |
| `go vet ./...` | 通过（宿主 + 6 插件 module；`sdk/plugin` 的 `WithDeadline` cancel 泄漏已修） |
| `go test ./...`（宿主） | 全绿（`internal/cli` ~180s，含真实插件子进程链路） |
| 各 module `go test`（GOWORK=off） | sdk / echo / db-file / db-redis / db-postgres / mq-kafka / file-sftp 全绿 |
| 插件独立性（04 §8） | 6 个 `go.mod` 均不 require 宿主、不互 require；源码不 import `internal|cmd` ✅ |

## 7.2 新增/变更插件（M3）

三个新 module 全部 `validate` 自述通过：

```
db-postgres  kind=db   caps=[db.query,db.write,db.schema]  guard={sql_param:sql, dialect:postgres}
mq-kafka     kind=mq   caps=[mq.consume,mq.publish]        guard={sql_param:""}
file-sftp    kind=file caps=[file.list,file.open,file.write,file.delete]
```

| 插件 | 关键实现点 | 验证方式 |
|---|---|---|
| `db-postgres` | pgx v5；`WriteAllowed=false` → 连接注入 `default_transaction_read_only=on`；`Params` 透传 application_name/connect_timeout/options | 单测（连接配置开/关两态）+ CLI 全链（守卫/策略/错误码保真） |
| `mq-kafka` | kafka-go；`Consume` 一次性有界（≤1000 + `--wait` 语义时限，ADR-009）；`Publish` 在插件侧再拒一次（`WriteAllowed=false`） | 单测（brokers 解析/topic_prefix/不可达 broker/只读拒写/未知 instance） |
| `file-sftp` | pkg/sftp + x/crypto/ssh；host key pinning；root 相对路径转换 | **进程内真实 SSH+SFTP 服务端**端到端：write→list→open→delete、MaxBytes 截断、root 越界、错误 host key 拒连、缺凭据 fail-closed |

**PG / Kafka 的真实服务端断言缺口**（诚实记录）：本机无 PG / Kafka / docker，`loom db query` 的 `rows`、`loom mq consume` 的 `messages` 未在真实服务上断言；当前验证到"连接阶段"（`CONNECT_FAILED`，错误码与消息均来自插件真实拨号）。Oracle 专项（05 §1.4）未做。

## 7.3 本轮抓出并修复的缺陷（全部有回归测试）

| # | 缺陷 | 症状 | 修复 | 回归测试 |
|---|---|---|---|---|
| 1 | **exit_code 恒等被破** | 失败命令 stdout 信封 `exit_code:2`，但 shell `$?` = 0 → agent 按退出码分支全部失效（N1） | `envelope.Emit` 记录退出码，`cli.Run` 返回 `LastExit()`；未发信封的 cobra 错误兜底发 `BAD_ARGUMENT` 信封 | `TestExitCodeIdentity` |
| 2 | **插件错误码跨 RPC 退化为 GENERIC** | 插件 `CONNECT_FAILED`/`PATH_VIOLATION` → 宿主只看得到 `GENERIC`(1)，03 §3.1 的 code→exit 映射整体失效 | ADR-017：`<CODE>: <message>` 文本即编码 + `types.DecodeWireError` 白名单还原 | `TestPluginErrorCodeSurvivesRPC`、`sdk/types` 单测 |
| 3 | **`UNKNOWN_INSTANCE` 退出码错** | 映射表缺该码 → 落 default = 1，文档要求 2 | `CodeForExit` 归入 `ExitBadArgs` | `TestUnknownInstance` |
| 4 | **安全信号被环境噪声掩盖** | `--path ../../etc/passwd` 在插件未安装时报 `PLUGIN_UNAVAILABLE`(4)，越界结论丢失 | ADR-020 校验分层：L2 本地守卫先于 L3 插件绑定 | `TestFilePathViolationHostSide`、`TestFileMissingRootIsBadArgument` |
| 5 | **mq/file 的 Connect 完全不可用** | `sdk/plugin.Connect` 只查 db 实现集 → file/mq 调用返回 `UNKNOWN_INSTANCE: no db impl for instance …`，`file.*`/`mq.*` 在 CLI 层整体不通 | `Connect` 按 `meta.Kind` 分派 db/mq/file 实现集 | `TestFileMQConnectDispatch` |

另外修复/补齐（无独立缺陷编号）：
- **echo 旁路**：`echo.go` 曾自带 locate→spawn→RPC→信封整条链路、不读 manifest（与 08 §2.1 和 M2「框架收敛」验收项矛盾）→ 改为走 `session`（唯一差异 `needConnect=false`）。
- **失败信封缺定位**：能力命令失败时 `instance`/`plugin` 为空 → 新增 `envelope.FailOn`，agent 能定位到具体 instance/plugin。
- **T9 环境最小化**：`runtime.MinimalEnv` 白名单；`Spawn` 与 `registry.ReadManifest` 的 `validate` 子进程均不继承宿主环境。
- **SDK RPC 路由缺口**：client 有 `Consume/Publish/List/Open/Delete/FileWrite`，server 无对应方法 → 补齐 + `Plugin.Cancel` 软取消 + per-instance cancel 表。
- **配置面与 02 §4 不符**：文档写 `instances: {id: {...}}`（映射）+ `plugin: db-postgres`（裸写）+ `dsn: "env:VAR"`（内联引用），实现只认数组 + `kind:driver` + 独立 `credentials:` 段 → 三种写法现在全部支持（数组形态向后兼容），凭据明文仍只进 RPC 报文。
- **策略 schema 与 05 §2 不符**：文档是顶层 `allow:` 列表，实现只认 `instances:` → 两种形态归一化（ADR-019），R4 通配校验前置到解析期。
- **`instances` 引用解析重复实现**：`cli.parseRef` 与 `config.ParsePluginRef` 各写一套 → 收敛为一处（ADR-007 DRY）。

## 7.4 真实链路冒烟（无需外部服务的部分，全部实跑）

| 命令 | 结果 | 退出码 |
|---|---|---|
| `db query --instance pg --sql "SELECT 1"`（无 dsn） | `{"ok":false,...,"error":{"code":"BAD_ARGUMENT","message":"BAD_ARGUMENT: db-postgres: dsn 必须提供…"},"instance":"pg","plugin":"db-postgres"}` | 2 |
| `db query --instance pg --sql "DELETE FROM users"` | `READONLY_VIOLATION`（守卫拒绝，**未发起连接**） | 3 |
| `db write --instance pg --sql "INSERT …"`（无策略） | `READONLY_VIOLATION`（策略维度拒绝） | 3 |
| `file list --instance up --path "../../etc/passwd"` | `PATH_VIOLATION: guard: path 越界（root=/srv/uploads target=/etc/passwd，05 §1.7）`，`duration_ms:1`（**未 spawn 插件**） | 3 |
| `file list --instance up --path "."`（无 SFTP 服务） | `CONNECT_FAILED: file-sftp: ssh dial 127.0.0.1:2222 失败…` | 5 |
| `mq consume --instance bus --topic t`（无 broker） | `CONNECT_FAILED: mq-kafka: dial 127.0.0.1:19092 失败…` | 5 |

> 三条 `CONNECT_FAILED` 是**预期结论**（本机无 PG/Kafka/SFTP 服务），其价值在于证明：L1–L4 全部通过 → 插件被真实拉起 → `ConnConfig.Params` 被插件正确读取 → 错误码经 RPC 保真 → 退出码映射正确。

## 7.5 复现

```bash
# 全量门禁（宿主 + 全部插件 module）
go build ./... && go vet ./... && go test ./...
for m in sdk plugins/*; do (cd $m && GOWORK=off go test ./...); done
gofmt -l .            # 必须为空

# 存量 13 个 hardening 回归
go test ./internal/cli -run 'TestExitCodeIdentity|TestEnvelopeFieldSetConstant|TestPluginErrorCodeSurvivesRPC|TestCorruptPolicyRejected|TestPolicySpecFormatE2E|TestFilePathViolationHostSide|TestFileMissingRootIsBadArgument|TestUnknownInstance|TestPluginEnvNoPolicyLeak|TestConfigDocShapeE2E|TestFailureEnvelopeCarriesInstance|TestInlineCredentialRefE2E|TestFileMQConnectDispatch'
```

---

# 第三轮：「完整 CLI 客户端」验收（2026-11-28）

> 触发：M1/M2/M3 复核时发现 **agent 无法建表、多语句 `affected` 失真、redis 不是真客户端**——
> 根因不是单点 bug，而是**验收口径**错：只验了"能跑通一条 happy path"，没验"能否当完整客户端用"。
> 本轮先把口径固化成可执行脚本（`scripts/acceptance-db.sh`），再按脚本红灯修。

## 8.1 验收口径（七组，31 项）

| 组 | 覆盖 | 判定标准 |
|---|---|---|
| **A 连接** | 缺 instance / 未知 instance / 坏地址 | exit 2 `BAD_ARGUMENT` / exit 2 `UNKNOWN_INSTANCE` / exit 5 `CONNECT_FAILED` |
| **B DDL** | CREATE TABLE / INDEX / ALTER ADD COLUMN / DROP TABLE | 策略放行后 exit 0，结构变更对后续读写生效 |
| **C DML** | INSERT 单条 / 多行 VALUES / **多语句** / UPDATE / DELETE | `affected` 必须等于真实影响行数之和 |
| **D 查询** | SELECT / `db.schema` / 聚合 | `columns`/`rows`/`row_count` 齐全 |
| **E 原子性** | 多语句中第 2 条失败 | 整体失败且第 1 条**无残留** |
| **F 安全** | 默认只读 / 策略粒度 / DDL 越界永久拒 / 读通道拒写 / 跨实例隔离 | 一律 exit 3 `READONLY_VIOLATION` |
| **G 协议** | exit_code 恒等 / 失败信封定位 / stdout 单行 | 进程码 == 信封码；`instance`/`plugin` 非空；stdout 仅一行 |

## 8.2 结果：31 PASS / 0 FAIL

```
$ bash scripts/acceptance-db.sh sqlite
0. 构建    宿主: 6.1M   模式: sqlite
A. 连接          PASS A1 A2
F. 安全          PASS F1(默认只读) F2(无策略拒 CREATE) F3(只读下可查)
C. DML           PASS C1(1) C2(2) C3(多语句→2) C4(1) C5(1)
D. 查询          PASS D1 D2 D3
                 PASS F4(只放 DML→CREATE 仍拒) F5(读通道拒写) F6(跨实例隔离)
B. DDL           PASS B1(CREATE TABLE) B2(CREATE INDEX) B3(ALTER) B4(新表可写) B5(新列可查)
E. 原子性        PASS E1(整体失败) E2(第 1 条已回滚)
F. 越界 DDL      PASS F7(CREATE FUNCTION) F8(DROP DATABASE) F9(GRANT) F10(DO 块)
                 PASS B6(DROP TABLE) B7(DROP 后查询→GENERIC 而非连接错)
G. 协议          PASS G1(exit_code 恒等) G2(失败信封定位)
====== 结果 ======   PASS: 31   FAIL: 0
```

## 8.3 本轮抓出并修复的缺陷（6 个，全部有回归）

| # | 缺陷 | 症状 | 修复 |
|---|---|---|---|
| 1 | **agent 无法建表**（能力上限） | `CREATE TABLE` 无论策略如何一律 `READONLY_VIOLATION` —— 不是完整客户端 | ADR-023：DDL 安全子集进写词表，策略显式放行；越界对象永久拒 |
| 2 | **`affected` 失真** | `INSERT a; INSERT b` 实插 2 行报 `affected:1` | ADR-022：`WriteRequest.Statements` 逐条执行累加 |
| 3 | **判定集 ≠ 执行集**（安全） | 宿主切分逐条判定，插件把原始整串交驱动**再切一次** | 同上：下发同一份语句序列，插件不重新切分 |
| 4 | **redis 不是真客户端** | 配 `redis://192.0.2.99:6379` 仍 `ok:true`——`DSN` 被忽略，自起空内存库 | ADR-024：改 `go-redis/v9` 真连，连不上即 `CONNECT_FAILED` |
| 5 | **语句错误报成连接错误** | 约束冲突 / 表不存在 → `CONNECT_FAILED`(5)，agent 会按"重试连接"处理 | 改 `GENERIC`(1)；语义写入 04 §9 |
| 6 | **keyring 该用库却未实现** | `keyring:` 默认构建直接报"不支持" | ADR-024：`zalando/go-keyring` 真实现（体积 +0.09MB） |

## 8.4 依赖选型治理（AGENTS §6）

按用户指令「非必要不自研、用流行库、一切皆插件」立规并回溯审计：

| 项 | 结论 |
|---|---|
| 已批准库（12 项） | cobra / yaml.v3 / yamux / go-plugin / modernc-sqlite / pgx / go-redis / kafka-go / pkg-sftp / x/crypto / go-keyring |
| 必要自研（6 项，均登记 ADR + 否决候选） | go-plugin 客户端（体积/依赖方向）、SQL 分类器、splitter、写策略匹配、审计哈希链、凭据语法解析 |
| 本轮整改 | db-redis（自研 RESP → go-redis）、credentials keyring（未实现 → go-keyring） |

## 8.5 门槛复测

| 项 | 实测 |
|---|---|
| 宿主体积 | **6.1 MB**（`-ldflags="-s -w"`, CGO=0）< 10MB ✅ |
| `gofmt -l .` | 空 ✅ |
| 宿主 `go vet` / `go test ./...` | 通过 / 全绿 ✅ |
| 7 个 module（GOWORK=off） | 全绿 ✅ |
| db-redis CLI E2E | 需真实 Redis（`LOOM_TEST_REDIS_DSN`），未设置时 skip 并注明原因（宿主不引入 miniredis，保持依赖方向干净） |

## 8.6 复现

```bash
bash scripts/acceptance-db.sh sqlite            # 零依赖，31 项
REDIS_DSN=redis://127.0.0.1:6379/0 bash scripts/acceptance-db.sh redis   # 真连 Redis
LOOM_TEST_REDIS_DSN=redis://127.0.0.1:6379/15 go test ./internal/cli -run DBRedis
```
