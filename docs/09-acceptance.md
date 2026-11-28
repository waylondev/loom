# 09. 验收报告（真实回归，无 mock）

- 日期：2026-11-28 · 平台：Windows amd64（Git Bash）· Go 1.26.4 · `CGO_ENABLED=0`
- 口径：**ADR-027 / ADR-028 / ADR-029**（授权归目标系统 · 错误原文保真 · 规格驱动）
- 复现：
  ```bash
  go vet ./... && go test ./...            # 宿主 + 各插件 module
  bash scripts/acceptance-db.sh sqlite     # 完整客户端验收（30 项）
  ```

---

## 1. 结论摘要

| 项 | 结果 |
|---|---|
| 宿主空载体积 | **6,276,608 B ≈ 6.0 MB** < 10 MB（N3）✅ |
| 宿主测试 | `go vet ./...` + `go test ./...` 全绿 ✅ |
| 完整客户端验收脚本 | **30 PASS / 0 FAIL**（sqlite 模式）✅ |
| M1 骨架 | ✅ stdout 单行信封、`exit_code` 恒等、混沌不破握手 |
| M2 完整客户端 | ✅ DDL / DML / 索引 / 触发器体 / 多语句 / 显式事务 / 维护语句全部可用，无宿主闸门 |
| M3 第一方插件 | ⚠️ 代码与单测通过；**真实 PG / Redis / Kafka 服务端 E2E 未跑**（本机无服务）；MySQL / Oracle / MQTT 未实现 |
| 协议契约 | ✅ 数组恒为 `[]`、失败信封带定位、错误原文无包装 |
| 出参契约 | ✅ `loom schema` 声明的 `output` 与信封 `result` 逐键一致（真实 sqlite 断言，ADR-031） |
| 里程碑 | M1 ✅ · M2 ✅ · M3 ⚠️（8/10：真实 PG/Kafka E2E、mysql/oracle/mqtt 未完成）· M4 ❌ 未开工 · M5 ⚠️（8/10：审计接线、三平台 CI 未完成） |
| 扩展性 | 加驱动 ✅ 宿主零改动（4 个 module 验证）；加能力 ⚠️ 需动 5 处（§8.2）；已知能力天花板 4 处（§8.3） |

## 2. 环境与产物

| 项 | 值 |
|---|---|
| 宿主二进制 | `dist/acceptance/loom.exe` = **6,276,608 bytes**（`-ldflags="-s -w"`，`CGO_ENABLED=0`） |
| 体积门禁 | <10 MB ✅（余量约 4.0 MB） |
| 插件 | `echo`（测试 kind）、`db-file`、`db-postgres`、`db-redis`、`mq-kafka`、`file-sftp`（各独立 module） |
| golden | `testdata/golden/version.json`、`echo.json`（`metrics.duration_ms` 归一化） |
| 本机可用服务 | SQLite（文件型，零依赖）；**无 PG / Redis / Kafka 服务端** |

## 3. M1 骨架

| # | 验收项 | 结果 |
|---|---|---|
| 1 | `loom version` 输出信封，空载 <10 MB | ✅ 6.0 MB |
| 2 | `loom schema` 列出能力并合成 draft-07（`$schema`/`properties`/`required`/`output`/`instances`，**无授权字段**） | ✅ |
| 3 | `loom status` 生命周期 discovered→ready | ✅ |
| 4 | 信封字段集恒定、`exit_code` 恒等 | ✅（含 cobra 兜底路径） |
| 5 | stdout 混沌（插件写 stdout / slog 直出）不破坏握手 | ✅ 非 JSON stdout → `PLUGIN_CRASHED` |
| 6 | 豁免命令 `instance`/`plugin` 为空串 | ✅ |
| 7 | Taskfile / Makefile / CI 目标可跑 | ✅ |

## 4. M2 完整客户端

同一实例、**没有任何策略文件**——以下全部实测通过（`scripts/acceptance-db.sh` B1–B12）：

| # | 操作 | 实测 |
|---|---|---|
| B1 | `CREATE TABLE notes (…)` | `"ok":true,"affected":0` |
| B2 | `CREATE INDEX … ON notes(body)` | ✅ |
| B3 | `ALTER TABLE notes ADD COLUMN tags TEXT` | ✅ |
| B4 | `INSERT … VALUES ('hello',10)` | `"affected":1` |
| B5 | `INSERT …; INSERT …`（多语句） | ✅ exit 0，**宿主不切分** |
| B6 | 两行都落库（证明未被截断） | `"rows":[[2]]` |
| B7 | `BEGIN; INSERT …; COMMIT`（显式事务） | ✅ |
| B8 | 事务内写入生效 | `"rows":[[1]]` |
| B9 | `CREATE TRIGGER … BEGIN …; … END`（复合语句） | ✅ exit 0 |
| B10 | 触发器真实生效 | `"rows":[[99]]` |
| B11 | `PRAGMA user_version = 7`（维护语句） | ✅ |
| B12 | `DROP TABLE notes` | ✅ |

实测信封原文：

```json
{"ok":true,"command":"db.write","instance":"app","plugin":"db-file","result":{"affected":1},"warnings":[],"error":null,"metrics":{"duration_ms":1316},"exit_code":0}
```

## 5. M3 第一方插件

| 插件 | 驱动 | 单测 | 真实服务 E2E |
|---|---|---|---|
| `db-file` | modernc.org/sqlite（纯 Go） | ✅ 全绿 | ✅ 本地文件库，见 §4 |
| `db-postgres` | pgx v5（**simple protocol**） | ✅ 全绿 | ⚠️ 本机无 PG：`CONNECT_FAILED`(5)、`BAD_ARGUMENT`(2) 已验，rows 断言待补 |
| `db-redis` | redis/go-redis/v9（官方） | ✅ 全绿（miniredis 仅作**测试服务端**） | ⚠️ 本机 6379 无监听：`CONNECT_FAILED`(5) 已验 |
| `mq-kafka` | segmentio/kafka-go | ✅ 全绿 | ⚠️ 本机无 broker：`CONNECT_FAILED`(5) 已验 |
| `file-sftp` | pkg/sftp + x/crypto/ssh | ✅ 全绿（**进程内真实 SSH 服务端**：write→list→open→delete、`MaxBytes` 截断、root 越界 `PATH_VIOLATION`、host key pinning） | ✅ 单测即真实协议 |
| `db-mysql` / `db-oracle` / `mq-mqtt` | — | — | ❌ 未实现（F1/F2 能力面缺口） |

插件独立性：6 个 module 均不 require 宿主、不互 require，源码不 import `internal`/`cmd`（CI grep 门禁）。

## 6. 协议契约实测

| # | 断言 | 实测 |
|---|---|---|
| F1 | 进程退出码 == 信封 `exit_code` | ✅（1/1） |
| F2 | 失败信封带 `instance`/`plugin` 定位 | ✅ |
| F3 | cobra 兜底错误信封 `command` 正确 | ✅ `"command":"db.write"` |
| C2 | 空结果集是 `[]` 不是 `null` | ✅ `"rows":[]`（ADR-030） |
| C4 | `db.schema` 返回 `tables` | ✅ `{"tables":[{"name":"users"}]}` |
| C5 | `loom schema <cap>` 的 `output` 与 `result` 逐键一致 | ✅ `TestSchemaDeclaredResultMatchesEnvelope`（真实 sqlite，db.query/write/schema） |
| C6 | 二进制字段声明 `string` + `contentEncoding:base64` | ✅ `TestOutputSchemaBinaryIsBase64`（file.open.data / mq.consume.value） |

**错误原文保真（ADR-028）**——无插件名前缀、无 `<CODE>: ` 前缀：

```json
{"ok":false,"command":"db.query","instance":"app","plugin":"db-file","result":null,"warnings":[],"error":{"code":"GENERIC","message":"SQL logic error: no such table: nope (1)"},"metrics":{"duration_ms":480},"exit_code":1}
```
```json
"message": "constraint failed: UNIQUE constraint failed: notes.id (1555)"
```

## 7. 未验证 / 已知缺口

| # | 缺口 | 影响 | 备注 |
|---|---|---|---|
| 1 | 真实 PG / Redis / Kafka E2E | F1/F2 的服务端断言未闭环 | 需服务环境；本机无 Docker。免费云实例可用性见 README「用免费云端实例验证」 |
| 2 | MySQL / Oracle / MQTT 插件 | 能力面不完整（F1/F2） | M3 剩余 |
| 3 | 审计接线 | `boundary_deny`/`write_invoke`/`credential_load` 未从执行路径写入（仅 store + `audit verify/list`） | M5 剩余 |
| 4 | 单次响应上限 | `--max-bytes` 硬上限 **16 MiB**（`>16<<20` → `BAD_ARGUMENT`）、`--max-messages` 硬上限 **1000**；两者均**无续读参数**，故大文件/长消息流存在能力天花板（详见 §8.3） | 待修（见 §8.3 #1/#2） |
| 5 | redis 模式验收脚本 | `acceptance-db.sh redis` 需 `REDIS_DSN` 指向可达 Redis | 可跑，未跑 |
| 6 | 多语句 `affected` | 已修正：`affected` 取真实变更行数（多语句为各句之和，触发器副作用计入与否依库语义） | 实测：2 条 INSERT → 2，3 条 → 3，1 insert + 1 trigger update → 2 |
| 7 | 单次调用延迟 | db-file 单次查询信封内约 0.5–1.3s（每次新进程 + 建连） | 优化项 |
| 8 | Kafka SASL/TLS | `mq-kafka` 只建 PLAINTEXT `Dialer`，无 `sasl_mechanism`/`sasl_user`/`sasl_password`/`tls` 配置键 | 公网托管 Kafka 全要求 SASL_SSL → 免费云 Kafka 目前**连不上**；kafka-go 本身支持，属插件增量 |

## 8. 扩展性与能力边界（实测口径）

### 8.1 加驱动（同 kind 新后端）：宿主与 SDK 零改动

已验证：`db-postgres` / `db-redis` / `mq-kafka` / `file-sftp` 四个 module 从零接入，宿主未加任何 driver 分支、未改一行装配代码。结构性取证：

| 检查 | 结果 |
|---|---|
| `internal/` + `cmd/` 内出现具体驱动名/方言分支 | 0（唯一命中是报错文案里的示例字符串 `db:postgres`） |
| `go list -deps ./cmd/loom` 含协议库 | 0（无 go-plugin / grpc / protobuf / pgx / modernc / go-redis / kafka-go / sftp） |
| 插件 module 独立性与 import 方向 | 6 个 module 均不 require 宿主、不互 require、不 import `internal`/`cmd` |

### 8.2 加能力（新 RPC 方法）：需要动 5 处

能力是**编译期固定的 net/rpc 方法集**，不是运行期声明的。`sdk/plugin.`server 用 6 个按 instance 索引的 map（`db`/`mq`/`file` + 三个可选写接口）承载能力，`register()` 靠类型断言分派，每个能力对应一个固定方法名。因此新增能力（如 `file.mkdir`、`redis.scan`）必须同时改：

| # | 位置 | 内容 |
|---|---|---|
| 1 | `sdk/types/types.go` | Request / Result 类型 |
| 2 | `sdk/plugin/interfaces.go` | 能力接口 |
| 3 | `sdk/plugin/serve.go` | `register()` 断言分支 + RPC 方法 |
| 4 | `sdk/client/client.go` | 客户端方法 |
| 5 | `internal/cli/` | cobra 命令 + `outschema.go` 能力→类型映射 |

这 5 处是**同一份契约的五个落点**（`outschema.go` 已用反射从类型推导 `output`，故 schema 不会再单独漂移）。这是当前阶段的明确取舍：换来的是信封 `result` 结构对 agent 可预知、`loom schema` 能如实自述——若改成插件运行期自报任意方法 + 任意 JSON，契约就退化为不可预知。**新增 kind 属协议扩展，须走 ADR。**

### 8.3 已知能力天花板（违反「不自限能力」，待修）

| # | 天花板 | 证据 | 对照成熟客户端 |
|---|---|---|---|
| 1 | **读不完 >16 MiB 的文件** | `OpenRequest` 只有 `path`/`max_bytes`，**无 offset**；`ReadResult.Offset` 恒为 0（字段存在但无用）；`--max-bytes` >16 MiB 直接 `BAD_ARGUMENT` | `sftp get` 可传任意大小文件 |
| 2 | **长消息流无法推进** | `--max-messages` ≤1000 且 `mq-kafka` 每次以 `StartOffset: kafka.FirstOffset` 起步，无 offset/commit 续读 | `kafka-console-consumer` 持续消费、可指定 `--offset`/group |
| 3 | **公网 Kafka 连不上** | `Dialer{Timeout}` 仅 PLAINTEXT，manifest 无 SASL/TLS 键（§7 #8） | `librdkafka` 支持 SASL_PLAINTEXT/SASL_SSL |
| 4 | **企业代理环境插件无法出网** | `inheritEnvKeys` 白名单不含 `HTTP(S)_PROXY`/`NO_PROXY`（安全设计副作用，非有意限制） | 任意 CLI 均可读宿主代理环境 |

补充：能力面本身窄于成熟客户端——DB 仅 `query`/`write`/`schema`；Redis 无 `pubsub`/`scan`/`pipeline`；Kafka 无 `commit`/`offsets`/`partitions`；SFTP 无 `mkdir`/`rename`/`stat`/`chmod`。属 §8.2 范畴的能力增量，不是宿主限制。
