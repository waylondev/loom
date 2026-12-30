# 11 · 安装、配置与常见误用

面向"第一次跑起来"和"踩坑排查"。设计取舍见 [02-architecture.md](02-architecture.md)，Agent 契约见
[03-agent-contract.md](03-agent-contract.md)，各驱动参数见 [12-connectors.md](12-connectors.md)。

## 1 安装

每个 release 提供 `loom-<version>-<os>-<arch>.tar.gz`：**宿主 + 全部第一方插件**打进同一个包，
另有 `SHA256SUMS.txt`。当前版本见 [Releases](https://github.com/waylondev/loom/releases)。

```bash
# 推荐：一条命令装好（下载 → 校验 sha256 → 宿主进 PATH 目录、插件进 $LOOM_HOME/plugins）
curl -fsSL https://raw.githubusercontent.com/waylondev/loom/main/install.sh | sh
loom init                                      # 生成 $LOOM_HOME/config.yaml 骨架 + plugins/
loom version && loom status                    # 版本 / 注册状态（JSON 信封）

# 手工/离线（安装脚本也支持：sh install.sh --from loom-0.7.0-linux-amd64.tar.gz）
tar -xzf loom-0.7.0-linux-amd64.tar.gz        # Windows 用 tar 亦可（Win10+ 自带 tar）
sudo install loom /usr/local/bin/loom          # 或放进 ~/.local/bin
mkdir -p ~/.loom/plugins && cp plugins/* ~/.loom/plugins/
```

`install.sh` 的口径（少一个猜测就少一个坑）：
- **先校验再解包**：包旁边有 `SHA256SUMS.txt`/`<包>.sha256` 就核对，对不上直接拒装；
  没有清单时**明说"未校验"**（本地包常见），不假装验过。
- **只放好文件，不改 PATH**：最后打印"要加哪一行"，加不加由你决定；也不碰已有 `config.yaml`。
- **拒装不留半装状态**：校验失败时插件目录里什么都不会多。
- 参数：`--version <v>`、`--dir <bin 目录>`、`--loom-home <主目录>`、`--from <本地包>`。

包内 `INSTALL.txt` 是同一条路径的离线副本。宿主是**纯净版**：不含任何协议实现，能力全部来自 `plugins/`。

从源码构建发布包：`make release`（当前平台）或 `bash scripts/release-package.sh 0.5.4 linux arm64`。

## 2 快速开始（Hello, DB）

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

写配置 —— 规范形态是 `kind:driver`：

```yaml
version: 1
instances:
  app:
    plugin: "db:file"
    config:
      dsn: "C:/demo/app.db"
```

```powershell
# 4. 建表（库文件不存在会自动创建，与 sqlite3 CLI 一致）
.\loom.exe db write  --instance app --sql "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"

# 5. 插入 / 查询 / 看结构
.\loom.exe db write  --instance app --sql "INSERT INTO t (v) VALUES ('a'), ('b')"
.\loom.exe db query  --instance app --sql "SELECT * FROM t"
.\loom.exe db schema --instance app

# 6. 驱动支持什么就能做什么：多语句、触发器、显式事务
.\loom.exe db write --instance app --sql "CREATE TRIGGER trg AFTER INSERT ON t BEGIN UPDATE t SET v='touched' WHERE id=NEW.id; END"
.\loom.exe db write --instance app --sql "BEGIN; INSERT INTO t (v) VALUES ('c'); COMMIT"
```

> **没有策略文件，也没有只读开关。** 想只读，就给 loom 一个只读账号（SQLite 用文件权限 /
> `PRAGMA query_only`，PG 用只读角色或 `default_transaction_read_only`，Redis 用 ACL）——
> 这是唯一权威、也最完整的授权点。

## 3 配置与凭据

`config` 下的键**原样平铺成插件的 `ConnConfig.Params`**，不要写成 `config.params` 再嵌套一层
（插件只会看到一个叫 `params` 的 JSON 字符串）。`root` 是例外：它写在**实例级**（`root:` 与
`plugin:` 同级），既是 pathroot 边界，也是 file 类连接的默认寻址。SFTP 这类多参驱动按
`host / port / user / password`（或 `private_key`）平铺，密码建议走 `credentials:` 引用。

凭据不要写进配置文件，用引用（解析后只留在宿主，不进插件环境）：

```yaml
    credentials:
      dsn: "env:NEON_DSN"          # 或 file:~/.secrets/neon（要求 0600）、keyring:neon
```

```powershell
$env:NEON_DSN='postgres://...'
.\loom.exe db schema --instance pg
.\loom.exe db query  --instance pg --sql "SELECT version()"
```

凭据引用解析失败是 **fail-closed**：直接 `CREDENTIAL_NOT_FOUND`（exit 4），不会退回"用别的凭据试一下"。

## 4 写错了就报错，不替你猜（ADR-074）

宿主对调用方输入**只有一处改写**：`file.*` 的路径按 instance `root` 归一化（越界即 `PATH_VIOLATION`）。
其余写错一律 `BAD_ARGUMENT`，不会"看起来成功"：

| 你可能这么写 | 结果 |
|---|---|
| `loom db qury -i app --sql …`（拼错） | exit 2，message 带 `unknown command "qury" for "loom db"（可用: pipeline query scan schema write）` |
| `loom db query -i app "select 1"`（位置参数） | exit 2——入参只从 flag 来，位置参数不会被猜成 SQL |
| `--output yaml` | exit 2（本版本只有 json） |
| `--timeout 999s` / `--timeout abc` | exit 2（不静默截断成 300s、不静默回落 30s） |
| `mq consume --max-messages 5000`（声明 `[1,1000]`） | exit 2，`超出声明范围 [1,1000]`——以前会被静默换成 10 条 |

区间与枚举都来自插件 `manifest` 的 `config_schemas`：插件声明什么，宿主就只拦什么。

## 5 构建 / 测试 / 门禁

```powershell
$env:GOPROXY='https://goproxy.cn,direct'

gofmt -l .                 # 必须为空
go vet ./...
go test ./...              # 宿主全部包（含出参契约：schema 声明 == 真实 result）
# 每个插件是独立 module，需各自执行：
cd plugins/db-file; go test ./...; cd ..\..

# 薄宿主门禁（依赖方向，不是体积）
bash scripts/check-host-deps.sh        # 宿主 go.mod 直接依赖白名单
bash scripts/check-plugin-versions.sh  # plugin.yaml ↔ 代码常量对账
bash scripts/check-sdk-external.sh local
```

完整客户端验收：

```bash
bash scripts/acceptance-db.sh sqlite
REDIS_DSN=redis://127.0.0.1:6379/0 bash scripts/acceptance-db.sh redis
bash scripts/acceptance-http.sh
```

CI（`.github/workflows/ci.yml`）：三平台 build + vet + test + 依赖方向门禁 + golden，另有 `lint`
（gofmt + govulncheck）、`fuzz-smoke`、以及 `e2e-*`（四后端 / Kafka+Mqtt / SASL_SSL / SFTP / HTTP /
Oracle / Windows）。本地统一入口：[Taskfile.yml](../Taskfile.yml) / [Makefile](../Makefile)。

## 6 仓库结构

```
├─ cmd/loom        宿主入口（唯一可执行门面）
├─ internal/       宿主：registry / runtime / envelope / audit / credentials / config / pathroot
├─ sdk/            client（宿主调用面）+ plugin（插件服务端）+ testing（mock host）+ types（唯一共享类型面）
├─ plugins/        驱动插件，每个独立 module
├─ docs/           设计文档与决策记录（ADR）
├─ scripts/        验收与门禁脚本
└─ testdata/golden JSON golden 基线
```

## 7 里程碑

| 里程碑 | 内容 | 状态 |
|---|---|---|
| **M1** | 宿主骨架 + SDK + echo 插件 + 信封 | ✅ |
| **M2** | 完整 DB 客户端能力：db-file + db-redis + 错误保真 | ✅ |
| **M3** | 第一方驱动：postgres / mysql / oracle / redis / mongo / kafka / mqtt / sftp | ✅ |
| **M4** | 生态工具：`plugin init/build/install/uninstall` + SHA-256 校验 + plugin-guide | ✅ |
| **M5** | 凭据 / 审计闭环（6 事件接线 + 脱敏 + 哈希链 verify） | ✅ |

验收报告：[09-acceptance.md](09-acceptance.md)。
