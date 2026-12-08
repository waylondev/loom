# loom 跨平台一致性规格

- 状态：正式（Ratified）。所有实现（[08](08-implementation.md)）必须满足本文件的三平台行为矩阵；CI 按 §4 构建三平台产物并跑一致性断言。
- 覆盖需求：N7、N2、N14、F10。
- 规范性语言：RFC 2119。

---

## 1. 平台矩阵（Linux / macOS / Windows）

| 项 | 行为（三平台 MUST 一致） |
|---|---|
| CLI 语义 | 命令树、flag、参数、退出码、信封 JSON **逐字节一致** |
| 插件发现 | 目录扫描 + 命名 `loom-plugin-<kind>-<driver>[.exe]`（Windows 自动 .exe） |
| 子进程插件 | go-plugin net/rpc：Windows 服务端监听 localhost TCP，Linux/macOS 监听 unix socket；宿主按握手第 3 段 network 建连，两者都支持（只认 tcp 会让类 Unix 平台的插件停在握手） |
| 信号与优雅退出 | SIGINT/SIGTERM → 停止新命令 → 通知插件 Close → 释放 → exit 0（Windows 用 `Ctrl+C` 与 `os/signal` 等价处理） |
| 文件系统布局 | `~/.loom/`（由 `os.UserHomeDir()` 解析，Windows 为 `%USERPROFILE%`） |
| 换行符 | 信封 JSON 以 `\n` 结尾（平台无关，Go 统一）；stderr 日志同样 `\n` |
| 路径分隔符 | 内部一律 `filepath` 处理；`root`/用户路径使用平台原生分隔；**审计/信封中的路径统一正斜杠**（便于跨平台比对） |
| 可执行权限 | Unix 校验 +x；Windows 校验 `.exe` |
| 权限位 | Unix 0600 目录 `~/.loom` 校验；Windows 通过 ACL（参考 dsh 的 diagnose-windows-sandbox-acl 思路做最小校验） |
| 时区 | 信封/审计时间戳 RFC3339（UTC），不依赖本地时区 |

**允许的平台固有差异白名单**：路径分隔符、换行符（在文本输入侧）、可执行扩展名。除此之外行为必须一致（N7 验收标准第 1 行）。

## 2. 构建与运行基线

- **Go >= 1.22**（本机 1.26.11）；`CGO_ENABLED=0` 全链构建，**无例外**。
- 构建产物：单一二进制 `loom`（Windows `loom.exe`）。
- 体积：`-ldflags="-s -w"` 后只打印实测值，**不设断言**（ADR-085）；薄宿主由 `scripts/check-host-deps.sh` 的依赖方向断言守。
- keyring：`zalando/go-keyring` 纯 Go，**默认构建即启用**，无 build tag、不引 CGO。平台后端为 Windows Credential Manager / macOS Keychain / Linux Secret Service（经 D-Bus）；后端不可用或条目缺失时 `keyring:` 引用按 ADR-003 fail-closed 报错，不降级。

## 3. 文件系统布局（~/.loom/）

```
~/.loom/
├── config.yaml          # 主配置（instances / plugins）0600
├── plugins/             # 插件目录（二进制 + plugin.yaml）
│   ├── loom-plugin-db-postgres[.exe]
│   └── plugin.yaml
├── index.json           # 已安装插件登记表（由 loom plugin install 维护）
├── audit.jsonl          # 审计日志 0600（仅宿主可写）
└── cache/               # 可选缓存（未来）
```

- `loom init` 创建以上结构与默认 0600 权限（Windows 尽力 ACL）。
- 环境变量：`LOOM_HOME`（覆盖 `~/.loom`）、`LOOM_LOG_LEVEL`。
- `index.json` 记录每个已安装插件的 SHA-256；宿主 spawn 前校验，不符 → 拒绝拉起（05 §0「插件二进制被静默篡改」）；`loom plugin install` 负责维护（04 §7）。
- `audit.jsonl` 含 prev_hash 哈希链 + 拒绝符号链接目标 + `loom audit verify`（05 §4.2）。

## 4. CI 构建与一致性断言（三平台）

| 平台 | 断言 |
|---|---|
| ubuntu-latest | 构建；`go build`+`CGO_ENABLED=0`；依赖方向门禁；单测/集成；`loom schema` 快照与 golden 一致；fuzz 冒烟由独立 job 执行（07 §3） |
| macos-latest | 同上（+ 可选 `-tags keyring` 编译检查） |
| windows-latest | 同上；`.exe` 后缀；执行 `loom version`/`loom schema` 输出与 golden（按白名单归一化）一致 |

- **golden 文件**：`loom version`、`loom schema`、echo 插件信封的期望输出存 `testdata/golden/`；三平台运行后按 §1 白名单归一化比对。**信封中的 `metrics.duration_ms` 始终变化 → 归一化必须置零/移除**（golden 比较前）；其余字段逐字节一致（M3）。
- `-race` 在 ubuntu 上全量；mac/windows 冒烟。

## 5. 平台差异处理清单（实现指引）

1. **子进程 spawn**：统一 `exec.Command(binary)`；Windows 自动 `.exe`（go-plugin 已处理）。
2. **信号**：`signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)`；Windows 无 SIGTERM → 仅 os.Interrupt（Ctrl+C）触发；**`taskkill /T`、服务停止等通道不发 CTRL_C_EVENT → Windows 优雅退出为 best-effort**（N14 语义在 Windows 上以 Ctrl+C 与显式 `loom shutdown`（未来）为完整路径，文档明示）。
3. **路径**：所有用户路径走 `filepath`；配置中路径保留（用户写原生形式），内部分析用 `filepath.Abs/Clean`。
4. **权限**：`os.Chmod(0600)`；Windows 上 best-effort（`icacls` 继承），不阻塞功能。
5. **终端检测**：无 TTY 时不改变行为（无交互承诺，03 §1）。
6. **locale**：不依赖 LANG/CODESET；信封恒 UTF-8。

## 6. 与安全/契约的联动

- 凭据文件权限校验（05 §3）在 Windows 上的等价形态：best-effort ACL + 显式文档（不因 Windows 弱化 fail-closed）。
- `loom doctor` 列出检查项：config 可读、plugin 目录、各实例二进制可发现**且可执行**（Unix 查 `+x`）、各实例凭据引用可解析（`env:`/`file:`/`keyring:` 逐条试取）、审计可追加（09 §8.48/§8.44）。