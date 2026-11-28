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
| 扩展成本 | ✅ 新增驱动（pg / redis / kafka / sftp）宿主零改动 |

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
| 4 | 结果集上限 | 无需宿主实现：`--max-bytes`（≤16MB，file-sftp 用 `io.LimitReader` 截断并置 `trunc`）与 `--max-messages`（1..1000，kafka 按条数收敛）均已生效；行数上限 `--limit` **已按 ADR-032 删除**——限制行数写在 SQL 的 `LIMIT` 里，宿主不截断、不改写 | M5 只剩余审计侧上限 |
| 5 | redis 模式验收脚本 | `acceptance-db.sh redis` 需 `REDIS_DSN` 指向可达 Redis | 可跑，未跑 |
| 6 | 多语句 `affected` | 已修正：`affected` 取真实变更行数（多语句为各句之和，触发器副作用计入与否依库语义） | 实测：2 条 INSERT → 2，3 条 → 3，1 insert + 1 trigger update → 2 |
| 7 | 单次调用延迟 | db-file 单次查询信封内约 0.5–1.3s（每次新进程 + 建连） | 优化项 |
| 8 | Kafka SASL/TLS | `mq-kafka` 只建 PLAINTEXT `Dialer`，无 `sasl_mechanism`/`sasl_user`/`sasl_password`/`tls` 配置键 | 公网托管 Kafka 全要求 SASL_SSL → 免费云 Kafka 目前**连不上**；kafka-go 本身支持，属插件增量 |
