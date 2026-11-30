# Changelog

按 SemVer（docs/07 §4）。每条对外可见的行为都对应 `docs/` 里的条款与测试；细节见 `docs/09-acceptance.md`。

## v0.1.0 — 首个发布（2026-11-30）

已发布：<https://github.com/waylondev/loom/releases/tag/v0.1.0>（5 个平台归档 + `SHA256SUMS.txt`）。

第一个可发布版本：**薄宿主 + SDK + 10 个第一方插件 + 生态工具 + 审计/凭据闭环 + 真后端 CI**。

### 宿主与契约
- stdout 恒为**单行 JSON 信封**，失败亦同；`envelope_version` 为信封首键（ADR-050）
- `exit_code` 与进程退出码恒等；`error.code` 表达类别，`error.message` 保留目标系统原文（N16）
- 命令树由 config + manifest **动态生成**：新增能力/驱动无需改宿主
- `loom schema <kind>.<capability>` 自述入参/出参契约；出参在写进 wire 前由 SDK 规整（ADR-055）

### 第一方插件（每个都是独立 module）
| kind | drivers |
|---|---|
| db | file / redis / postgres / mysql / oracle |
| mq | kafka / mqtt |
| file | sftp |
| cache | memory |
| echo | echo |

- `db-postgres`：空结果集返回 `"rows":[]`（此前为 `null`，破坏"数组恒为数组"；由真实后端 E2E 抓到，09 §8.22）

### 生态与运维
- `loom plugin init / build / install / uninstall / check / adopt`；`status` 对账（孤儿、漂移、manifest 漂移）
- 插件 SHA-256 完整性校验（spawn 前）；凭据 provider 链（fail-closed，明文不入插件 env）
- 审计 6 事件 + 哈希链 `loom audit verify`：`boundary_deny` / `write_invoke` / `write_result` / `credential_load` / `invoke` / `invoke_result`，结果事件带 `duration_ms` 与 `exit_code`（ADR-054）

### CI / 发布
- `ci.yml`：三平台 build + vet + test + 体积断言（<10MB）+ golden、`govulncheck`、插件隔离 grep、`FuzzWithin` 冒烟
- `e2e-backends`：真实 PostgreSQL / MySQL / Redis 容器上的最小闭环（连/读/写/错误原文/协议契约）
- 失败即 **GitHub annotation**（`scripts/ci-go-test.sh`、`scripts/acceptance-backend.sh`），CI 日志需登录也能定位
- tag `v*` → `release.yml` 五档矩阵打包（宿主 + 全部插件同包）+ `SHA256SUMS.txt` + GitHub Release
- `plugin-scaffold` job：`plugin init` 骨架 → `plugin build` → `plugin check --strict` → 骨架自带 `go test`，工具链可用性由 CI 盯着
- SDK 作为独立 module 打 `sdk/v0.2.0` tag 作版本标记（暂不可 `go get`，见下方已知边界）

### 已知边界（不当"已实现"讲）
- Kafka / Oracle / MQTT 的真实服务端断言未闭环（docs/09 §7 #1/#2）
- 审计文件轮转未实现（docs/09 §7 #9）
- 插件签名（分发完整性目前只到 SHA-256 基线）
- SDK 的 `go get` 不可用：module path（`github.com/loom-cli/loom-sdk`）与托管地址（`waylondev/loom` 的 `sdk/`）不匹配，外部作者须 `replace` 到本地 clone；解法是三选一里挑一条（vanity import / 改 module path / 独立发布仓库），下一版写 ADR（09 §7 #10）
