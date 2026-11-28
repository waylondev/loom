# agents.md — loom 项目约束（协作契约）

本文件是 loom 项目对**任何 agent / 协作者**的硬性约束与工作契约。
实现（代码）必须服从本文 + `docs/` 权威文档；不一致时先改文档、记 ADR，再动代码。

## 0. 项目速览

- **loom**：Agent-First、插件化的协议 CLI（Go 1.26.4）。宿主 <10MB，子进程插件
  （hashicorp/go-plugin net/rpc）统一 DB/MQ/File 三类资源，对 agent 输出单一 JSON 信封。
- 布局：`cmd/loom`（入口）、`internal/`（宿主）、`sdk/`（SDK：client + plugin 两端）、
  `plugins/`（样例插件）、`docs/`（权威设计文档 00–09）、`testdata/golden`（golden）。
- 工作目录：`D:\Users\Administrator\workspace\loom`（Windows；所有 go 命令需
  `$env:GOPROXY='https://goproxy.cn,direct'`）。

## 1. 文档优先（必须先落地，再写代码）

- 所有硬性需求/设计决策先在 `docs/` 定稿（已到 Review 3，`docs/09` 记为可开工）。
- 实现严格按 `docs/08-implementation.md` 的里程碑（M1–M5）与清单推进。
- **任何偏离文档的行为**（接口、协议、行为、依赖方向）必须：先写 ADR（记入
  `docs/02-architecture.md` 或相应文档），再在 `docs/09-review-log.md` 加一条
  N12 变更记录，然后才允许动代码。不允许"先写代码后补文档"。

## 2. 硬性路径（MUST / 违反即返工）

1. **空载 <10MB**（N3）：`loom version` 空载二进制，`-ldflags="-s -w"`、
   `CGO_ENABLED=0`、压缩前 <10MB；CI 体积断言，超了即失败。
2. **宿主零协议库**：宿主（cmd/loom + internal/）**禁止** import
   go-plugin / gRPC / protobuf。宿主自研极简 net/rpc 客户端
   （`internal/runtime` + `sdk/client`，依赖仅 yamux + stdlib），
   与 go-plugin v1.7.0 服务端 wire 协议完全兼容；插件端协议库只在 `sdk/plugin`。
3. **依赖方向**：host → sdk/client / sdk/types；插件 → sdk/plugin / sdk/client / sdk/types。
   `sdk/plugin` 仅插件进程链接（含 go-plugin），宿主永不 import。
4. **信封纪律**（ADR-006）：插件 stdout 只能有**一行** JSON 信封
   `{ok, command, instance, plugin, result, warnings, error{code,message}, metrics{duration_ms}, exit_code}`；
   每个信封都携带 `exit_code` 且与进程退出码一致；人类可读信息只走 stderr。
   任何非 `{` 开头的 stdout 行 = 污染 → PLUGIN_CRASHED（宿主判定）。
5. **stdout 纪律（H8）**：SDK 在 `plugin.Serve` 之前**绝不**重定向/改写 `os.Stdout`
   （会掐断 go-plugin 握手协议行）；应用日志一律 stderr。
6. **H2 fail-closed**：db 类 manifest 必须声明 `guard.sqlParam`（哪个参数是 SQL 文本）；
   缺失 / 未声明 / 非字符串 → 拒绝加载。
7. **二进制能力二分**：已声明 + 已实现但策略拒绝写 → READONLY_VIOLATION(3)；
   未声明 / 未实现 / 缺 kind → SERVICE_NOT_AVAILABLE(4)。该二分对所有能力统一。
8. **写策略 R1–R6**：`LOOM_WRITE_POLICY` env 优先 → `$LOOM_HOME/write-policy.yaml`
   → 都没有 = 全只读。R3 缺维度拒绝、R4 仅允许尾部 `*`/`**`、R5 0600 否则拒启动、
   R6 热加载保留最后一次好配置。
9. **凭据（ADR-003）**：`env:<VAR>` / `file:<0600>` / `keyring:<name>`；
   fail-closed（无自动降级）；解析后的值**绝不**进插件 env（T9）。
10. **环境最小化（T9）**：插件不继承宿主环境（等价 SkipHostEnv）；
    `cmd.Env` 只含白名单 + 握手 cookie（`LOOM_AGENT_PLUGIN=loom-plugin-1`）。
11. **退出码表**（08 §4）：0 OK；1 GENERIC/POLICY_INVALID/CANCELLED；
    2 BAD_ARGUMENT；3 READONLY_VIOLATION/PATH_VIOLATION；
    4 PLUGIN_* / SDK_VERSION_MISMATCH / SERVICE_NOT_AVAILABLE / CREDENTIAL_*；
    5 CONNECT_FAILED；6 TIMEOUT。
12. **每 instance 独立进程**（ADR-010），请求携带 InstanceID + DeadlineUnixNano，
    SDK 重建 ctx 软取消。

## 3. SDK 协议要点（自研客户端必须兼容）

- 握手：cookie env；协议行 `core|api|network|addr|protoType|cert`（无 TLS 时 6 段，
  第 6 段空）。服务端输出到 stdout（`fmt.Printf`），**必须先读第一行再连**。
- 传输：yamux 客户端；**依次**打开 control、stdout、stderr 三条流。
- control rpc：`Control.Ping` / `Control.Quit`；`Dispenser.Dispense(name)->id(uint32)`。
- broker：Dial(id) 写 id(LE32) 读 ack(==id)；服务端 Accept(id) 读 id 回写 ack。
- 业务 rpc：Dispense 返回的独立连接上，**服务名是 `"Plugin"`**（`Plugin.<Method>`），
  **不是** "loom"。sdk/client 的 Client.name = "Plugin"。
- 握手常量：ProtocolVersion=1，MagicCookieKey=`LOOM_AGENT_PLUGIN`，
  MagicCookieValue=`loom-plugin-1`；SDKVersion=`0.1.0`（握手 RPC 比对，0.x 须全等）。
- echo 插件实例键：`plugins/echo` 用 `"main"`（RPC 的 InstanceID 传 `"main"`）。

## 4. 工程纪律（Go CLI 最佳实践）

- 模块：`go.work` 串联 `./`（host）+ `./sdk` + 各 `plugins/*`。
  sdk/go.mod 只依赖 stdlib + go-plugin（服务端）；host 只依赖
  cobra / yaml.v3 / yamux / sdk(client+types)。
- 构建与校验：`go build ./...`、`go vet ./...`、`go test ./...` 全绿才提交。
  宿主二进制：`CGO_ENABLED=0 go build -ldflags="-s -w" -o loom.exe ./cmd/loom`，
  记录实测体积。
- 测试：
  - golden（`testdata/golden`）字段级归一化（`metrics.duration_ms` 等）。
  - guard 语料回归（只读正例 + 各类写反例；CI 全量）。
  - policy（R1–R6）、credentials（fail-closed）、audit verify（链篡改/符号链接）单测。
  - echo 混沌（stdout 污染 → PLUGIN_CRASHED）、exemption 命令（version/status/plugin/
    audit/doctor/init/config show/schema 的 instance/plugin 为空）。
- CI（`.github/workflows`）：三平台 build + vet + test + 体积断言 + golden。
- 提交：docs 与代码都先攒在工作区；**单测通过 + 体积达标后一次性提交**（含 docs）。

## 5. 语言与交互

- 面向用户的说明、注释、文档、ADRs：中文。
- 代码标识符、错误码、RPC 服务/方法名：英文。
- 本会话是"纯本地验证"（首先通过门禁：echo + db-file 全链路，无真实 DB/MQ 服务），先过门禁再上真实集成。