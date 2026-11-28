# 10. M1–M3 验证报告（真实回归，无 mock）

- 日期：2026-11-28 · 平台：Windows amd64（Git Bash）· Go 1.26.4 · `CGO_ENABLED=0`
- 口径：**ADR-027/028/029**（授权归目标系统 · 错误原文保真 · 规格驱动）。旧版"只读默认 / 守卫 / 写策略"验收项已整批下线，见 [09-review-log.md](09-review-log.md) Round 4。
- 复现：
  ```bash
  go vet ./... && go test ./...            # 宿主
  bash scripts/acceptance-db.sh sqlite     # 完整客户端验收（30 项）
  ```

---

## 0. 结论摘要

| 项 | 结果 |
|---|---|
| 宿主空载体积 | **6,280,192 B ≈ 6.0 MB** < 10 MB（N3）✅ |
| 宿主测试 | `go vet ./...` + `go test ./...` 全绿（含 ~124s CLI 集成）✅ |
| 完整客户端验收脚本 | **30 PASS / 0 FAIL**（sqlite 模式）✅ |
| M1 骨架 | ✅ stdout 单行信封、`exit_code` 恒等、混沌不破握手 |
| M2 完整客户端 | ✅ DDL/DML/索引/触发器体/多语句/显式事务/维护语句全可用，无宿主闸门 |
| M3 第一方插件 | ⚠️ 代码与单测通过；**真实 PG / Kafka 服务端 E2E 未跑**（本机无服务）；MySQL/Oracle/MQTT 未实现 |
| 协议契约 | ✅ 数组恒为 `[]`、失败信封带定位、错误原文无包装 |
| "后续扩展只改插件" | ✅ 新增驱动（pg/kafka/sftp）宿主零改动（复用 L1–L5） |

## 1. 环境与产物

| 项 | 值 |
|---|---|
| 宿主二进制 | `dist/acceptance/loom.exe` = **6,280,192 bytes**（`-ldflags="-s -w"`，`CGO_ENABLED=0`） |
| 体积门禁 | <10 MB ✅（余量约 4.0 MB） |
| 插件 | `echo`（测试 kind）、`db-file`、`db-postgres`、`db-redis`、`mq-kafka`、`file-sftp`（各独立 module） |
| golden | `testdata/golden/version.json`、`echo.json`（`metrics.duration_ms` 归一化） |
| 本地可用真实服务 | SQLite（文件型，零依赖）；**无 PG / Redis / Kafka 服务端**（6379 无监听） |

## 2. M1 骨架

| # | 验收项 | 结果 |
|---|---|---|
| 1 | `loom version` 输出信封，空载 <10 MB | ✅ 6.0 MB |
| 2 | `loom schema` 列出能力并合成 draft-07（`$schema`/`properties`/`required`/`output`/`instances`，**无授权字段**） | ✅ |
| 3 | `loom status` 生命周期 discovered→ready | ✅ |
| 4 | 信封字段集恒定、`exit_code` 恒等 | ✅（含 cobra 兜底路径） |
| 5 | stdout 混沌（插件写 stdout / slog 直出）不破坏握手 | ✅ 非 JSON stdout → `PLUGIN_CRASHED` |
| 6 | 豁免命令 `instance`/`plugin` 为空串 | ✅ |
| 7 | Taskfile / Makefile / CI 目标可跑 | ✅ |

## 3. M2 完整客户端（本轮核心）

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

### 3.1 被删除的旧验收项（连同模型一起下线）

| 旧验收项 | 现状 | 依据 |
|---|---|---|
| 无策略时写调用被拒 `READONLY_VIOLATION`(3) | ❌ 已删除：写直接执行 | ADR-027 |
| `db.query` 通道拒绝写语句 | ❌ 已删除：通道只管结果形态 | ADR-027 |
| 越界 DDL / 危险对象永久拒绝 | ❌ 已删除：驱动支持即可执行 | ADR-027 |
| 守卫语料回归 / 分类器 fuzz / 策略 R1–R6 | ❌ 已删除：验证的是被证伪的模型 | ADR-027 |
| `WriteRequest.Statements` 逐条执行 + 累加 `affected` | ❌ 已删除：整串下发，`affected` 按驱动口径 | ADR-029 |

## 4. M3 第一方插件

| 插件 | 驱动 | 单测 | 真实服务 E2E |
|---|---|---|---|
| `db-file` | modernc.org/sqlite（纯 Go） | ✅ 3.0s 全绿 | ✅ 本地文件库，见 §3 |
| `db-postgres` | pgx v5（**simple protocol**） | ✅ 2.8s 全绿 | ⚠️ 本机无 PG：`CONNECT_FAILED`(5)、`BAD_ARGUMENT`(2) 已验，rows 断言待补 |
| `db-redis` | redis/go-redis/v9（官方） | ✅ 3.6s 全绿（miniredis 仅作**测试服务端**） | ⚠️ 本机 6379 无监听：`CONNECT_FAILED`(5) 已验 |
| `mq-kafka` | segmentio/kafka-go | ✅ 2.8s 全绿 | ⚠️ 本机无 broker：`CONNECT_FAILED`(5) 已验 |
| `file-sftp` | pkg/sftp + x/crypto/ssh | ✅ 2.9s 全绿（**进程内真实 SSH 服务端**：write→list→open→delete、`MaxBytes` 截断、root 越界 `PATH_VIOLATION`、host key pinning） | ✅ 单测即真实协议 |
| `db-mysql` / `db-oracle` / `mq-mqtt` | — | — | ❌ 未实现（F1/F2 能力面缺口） |

插件独立性：6 个 module 均不 require 宿主、不互 require，源码不 import `internal`/`cmd`（CI grep 门禁）。

## 5. 协议契约实测

| # | 断言 | 实测 |
|---|---|---|
| F1 | 进程退出码 == 信封 `exit_code` | ✅（1/1） |
| F2 | 失败信封带 `instance`/`plugin` 定位 | ✅ |
| F3 | cobra 兜底错误信封 `command` 正确 | ✅ `"command":"db.write"`（修掉了曾出现的 `"..db"`） |
| C2 | 空结果集是 `[]` 不是 `null` | ✅ `"rows":[]`（ADR-030） |
| C4 | `db.schema` 返回 `tables` | ✅ `{"tables":[{"name":"users"}]}` |

**错误原文保真（N16）**——两条原文，无插件名前缀、无 `<CODE>: ` 前缀：

```json
{"ok":false,"command":"db.query","instance":"app","plugin":"db-file","result":null,"warnings":[],"error":{"code":"GENERIC","message":"SQL logic error: no such table: nope (1)"},"metrics":{"duration_ms":480},"exit_code":1}
```
```json
"message": "constraint failed: UNIQUE constraint failed: notes.id (1555)"
```

## 6. 本轮实测抓出的真实缺陷（已修）

| # | 缺陷 | 现象 | 修复 |
|---|---|---|---|
| 1 | **gob 丢空切片** | `SELECT … WHERE 1=0` → `"rows":null`；`db.query` 跑非 SELECT → `"columns":null,"rows":null` | ADR-030：`sdk/client.call` 解码后 `types.NormalizeJSON`，数组恒为 `[]` |
| 2 | **cobra 兜底 `command` 解析错** | `--home . db write --force` → `"command":"..db"`（把 flag 值 `.` 当子命令） | 改用 `root.Find(args)`（cobra 自己的解析），不再手扫参数 |
| 3 | **插件名/包装残留** | `"db-file: write failed: …"`、`"GENERIC: …"` 进信封 message | 宿主 `typesMsg()` 只取 `Message`；插件去掉名字前缀（N16） |
| 4 | **mq-kafka 测试引用已删符号** | 仍有 `types.ErrReadOnlyViolation` → 该 module 编译不过 | 改为 `UNKNOWN_INSTANCE` 路由断言（同时证明无插件内授权闸门） |
| 5 | **T9 测试用已删环境变量做探针** | 断言 `LOOM_WRITE_POLICY` 不泄漏（该变量已不存在） | 探针改为 `LOOM_HOME` + 凭据 VAR |
| 6 | **宿主本地错误仍带包装前缀** | `message` = `load config failed: open …`、`read manifest failed: …` 等 8 处（只表达"失败了"，无定位信息——`command`/`code` 已说明） | 全部去除；定位类前缀（哪个 instance / 文件 / flag）保留，判据入 ADR-028 |
| 7 | **空数组归一化覆盖不全** | `NormalizeJSON` 只挂跨进程解码点，宿主本地结果漏网：`config show` 在无配置时返回 `"instances":null`（违反 ADR-030） | 归一化上移到信封写出点 `envelope.normalize`，递归覆盖 struct/切片/map；`redactConfig` 返回指针 |
| 8 | **`config show` 缺配置静默成功** | `ok:true` 但无任何提示——"配置为空"与"配置文件不存在"不可区分 | 加 `warnings:["config file not found: <path>"]`（不静默） |

## 7. 未验证 / 已知缺口

| # | 缺口 | 影响 | 备注 |
|---|---|---|---|
| 1 | 真实 PG / Kafka E2E | F1/F2 的服务端断言未闭环 | 需服务环境（或 CI 起容器） |
| 2 | MySQL / Oracle / MQTT 插件 | 能力面不完整（F1/F2） | M3 剩余 |
| 3 | 审计接线 | `boundary_deny`/`write_invoke`/`credential_load` 未从执行路径写入（仅 store + `audit verify/list`） | M5 剩余 |
| 4 | 资源上限 | `--limit`/`--max-bytes`/`--max-messages` 未在插件侧 enforce | M5 剩余 |
| 5 | redis 模式验收脚本 | 本机 6379 无监听，`acceptance-db.sh redis` 未跑 | 设置 `REDIS_DSN` 后可跑 |
| 6 | 多语句 `affected` | SQLite 报最后一条语句计数（`INSERT a; INSERT b` → 1，两行都落库） | **非缺陷**：不切分的必然口径（ADR-029），已写入 04 |
| 7 | 单次调用延迟 | db-file 单次查询信封内约 0.5–1.3s（每次新进程 + 建连） | 优化项，另案处理 |
