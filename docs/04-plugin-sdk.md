# loom 插件 SDK 规范（第三方集成契约）

- 状态：正式（Ratified）。第三方插件必须以本文件为权威；SDK 实现（[08](08-implementation.md) §6）必须逐条落实。
- 覆盖需求：F4、F5、F11、N5、N8、N13、F10。
- 规范性语言：RFC 2119。

---

## 1. 插件是什么

插件是一个**独立可执行文件**（子进程），实现 loom-sdk 定义的窄接口，通过 go-plugin（net/rpc）与宿主通信。一个插件进程可服务多个 instance：宿主在进程内按 `plugin:instance` 注册独立 go-plugin 服务对象，每个 instance 持有**独立连接**与**独立 ConnConfig**（ADR-010）；RPC 请求结构携带 `InstanceID` 路由键。

## 2. 二进制命名与发现

```
loom-plugin-<kind>-<driver>[.exe]        # Windows 自动加 .exe
```

- `<kind>` ∈ { `db`, `mq`, `file` }（本版本；未来扩展需 ADR）
- 示例：`loom-plugin-db-postgres`、`loom-plugin-mq-kafka`、`loom-plugin-file-sftp`
- **测试专用 kind**：`echo`（`loom-plugin-echo`）仅用于 M1 打通链路与 golden 比对，不属于正式 kind，不参与生态能力定义（08 M1）。
- 发现目录（优先级）：配置 `plugin_dirs` > `~/.loom/plugins/` > 宿主同目录 `plugins/`
- 目录内每个插件带 `plugin.yaml`（与二进制同目录）；`loom plugin install` 负责校验、复制、登记 `~/.loom/plugins/index.json`
- **宿主只扫描 `loom-plugin-*` 前缀的可执行文件**；不做 `.so` 加载（E3）

## 3. 插件 Manifest

**权威形态是运行期 manifest**：宿主执行 `loom-plugin-<kind>-<driver> validate` 取得一段 JSON（`registry.ReadManifest`）：

```json
{
  "kind": "db",
  "driver": "postgres",
  "version": "0.3.0",
  "sdk_version": "0.3.0",
  "capabilities": ["db.query", "db.write", "db.schema"],
  "config_schemas": {
    "db.query": {
      "type": "object",
      "required": ["sql"],
      "properties": {
        "sql": { "type": "string" }
      }
    }
  },
  "output_schemas": {
    "db.query": {
      "type": "object",
      "properties": {
        "columns":   { "type": "array", "items": { "type": "string" } },
        "rows":      { "type": "array", "items": { "type": "array" } },
        "row_count": { "type": "integer" }
      },
      "required": ["columns", "rows", "row_count"]
    }
  },
  "write_capabilities": ["db.write"]
}
```

**规范条款**：

1. `capabilities`：能力名清单，格式 `<kind>.<name>`（条款 6）。声明什么，宿主才装配什么（N13）；未声明 → `SERVICE_NOT_AVAILABLE`(4)。
2. **能力声明不承载授权**：`capabilities` 只说明"这个插件能做什么"，不说明"当前是否允许做"。manifest 中**没有** `readOnly`、`guard` 之类的授权字段——授权归目标系统（ADR-027）。
3. `sdk_version`：SemVer 约束（`0.x` 要求全等），宿主启动时静态校验 + 握手时运行时核对（防 manifest 陈旧）。**当前为 `0.3.0`（ADR-041 元驱动能力模型）**。
4. `config_schemas`（ADR-016）：`capability → draft-07 JSON Schema`，定义**入参**契约；宿主 `loom schema <service>` 据此合成 `properties`/`required`。不声明 = 向后兼容（省略 `properties`）。
5. `output_schemas`（ADR-041）：`capability → draft-07 JSON Schema`，定义**出参**契约。元驱动下出参**由插件自述**，不再由宿主从 SDK 结果类型反射推导（旧 `outschema.go` 已删除）。`loom schema` 的 `output` 字段直接取此 schema；缺省 → 省略 `output`。入参 + 出参成对，能力签名（入参/出参）完全归插件。
6. **保留 flag（ADR-009）**：`--instance`/`--timeout`/`--wait`/`--output`/`--help`/`-h` 为宿主保留字；`configSchema` 属性不得同名（冲突 → 拒绝加载，exit 2）。
7. **能力名格式（ADR-013 机制化校验）**：`capabilities` 每个条目必须是 `<kind>.<name>`，且前缀等于 manifest 的 `kind`——`db` 插件只能声明 `db.*`。宿主**不按已知能力名枚举拒绝新能力**：新 kind/能力（`nosql.query`、`cache.get`…）只要格式合法 + 前缀正确即可加载，走同一条执行路径（08 §2.1 / ADR-020）。
8. `plugin.yaml`（作者侧工程文件，`loom plugin init` 生成，M4）：`apiVersion/kind/driver/binary/version/sdkVersion/description/capabilities` 的 YAML 形态，`plugin build` 时折算进运行期 manifest。同样**没有** `readOnly`/`guard` 字段。
9. `write_capabilities`（ADR-043）：显式列出走写路径的能力（必须是 `capabilities` 的子集）。宿主据此记 `write_invoke`/`write_result` 审计。命名是插件自由，所以**不得**靠能力名后缀猜——`mq.send` 这种命名只有声明才不漏审计。未声明该字段的旧插件才回退后缀启发式（兼容期）。这是审计分类，不是授权层。
10. `boundaries`（ADR-043）：声明式边界数组，每条 `{ "capability"?: "file.write", "param": "path", "source": "root" }`。`capability` 留空表示该 kind 全部能力；`param` 必须是该能力入参的键名；`source` 目前只支持 `"root"`（取 instance 的 `root`，`Validate` 已把 `config.root` 归一化）。宿主只做**机制**：`pathroot` 归一化 + 越界 `PATH_VIOLATION`(3) + `boundary_deny` 审计，参数名与范围完全归插件——宿主代码里不再出现 `if kind == "file"`。
11. **`array`/`object` 入参（ADR-043）**：`config_schemas` 里 `{"type":"array","items":{"type":"string|integer|number|boolean"}}` 或 `{"type":"object"}` 会被宿主直接注册成一等 flag（`--k a --k b` 或 `--k '{"…"}'`），元素按 `items.type` 还原、对象由 JSON 解析；类型不符报 `BAD_ARGUMENT`，不静默降级。
12. **出参对账（ADR-044）**：每次成功调用宿主都会把真实 `result` 与你的 `output_schemas` 比一遍，不一致写进信封 `warnings`（不改 `exit_code`）。所以 `output_schemas` 必须与 `Invoke` 的真实返回键集一致——`warnings` 里出现 `result 出现未声明键 "x"` 就是在提醒你声明漏了。`null` 视为"未提供"，不会报类型不符。
13. **`enum`/`default`（ADR-045）**：`config_schemas` 里可声明 `"enum": ["a","b"]`（非空字符串数组，只挂 `type:string` 或 `array<string>` 入参）与 `"default": <标量>`。`enum` 由宿主做成员判断，违规 → `BAD_ARGUMENT` 并把集合写进 message；`default` **只进 help，不注入**——别指望宿主帮你补默认值。`enum` 表达的是"驱动只接受这几值"，不是"宿主认为你不该传别的"。
14. **多边界与数组边界（ADR-045）**：`boundaries` 可声明多条（同一 `capability,param` 不得重复），宿主逐条做 root 归一化。边界参数可以是数组：逐元素判定，**任一越界整批拒绝**。批量能力（`file.copy` 的 source+target、S3 的批量 key）正是为这两条准备的。
15. **自省会照出你的声明（ADR-046）**：`loom schema <cap>` 直接由你 manifest 里的 `write_capabilities` / `boundaries` / `config_schemas` / `output_schemas` 投影出 `audit_class`、`boundaries`、`plugin`。声明漏了，agent 看到的就是漏的——没有宿主猜测补齐的兜底。

## 4. 接口：唯一 `Handler` + 通用 `Invoke`（ADR-041 元驱动）

> **元驱动能力模型（ADR-041）**：插件作者不再为每个能力实现独立的强类型接口（旧的 `DBQuery/DBWrite/MQConsume/MQPublish/FileRead/FileWrite/Cache` 一族已删除），而是实现**唯一的 `types.Handler` 接口**——按 `capability` 字符串分派 + `map[string]any` 入参。能力签名（入参/出参 schema）由 manifest 自述（§3），运行时经通用 `Invoke` 以 `map[string]any` 承载。新增能力 = manifest 声明 + `Invoke` 里加一个 case，宿主/SDK 零改动。

```go
// `spec` 派生能力的**声明形状**（ADR-130，两个协议插件共用）
//   sdk/declare：Declaration / Capability / Skipped
//                YAML()（capabilities: 段的稳定字节）/ JSON() / SHA256File() / Abs() / Name() / Kebab()
//
// 唯一的插件能力实现接口（sdk/types/interfaces.go）
type Handler interface {
    // 为该 instance 建立连接句柄（db/mq/file/cache 各自的连接语义不同，但都是
    // 「为该 instance 准备好一个可用句柄」）。无连接语义的插件（如纯内存）返回 nil。
    Connect(ctx context.Context, instanceID string, cfg types.ConnConfig) error

    // 分派一个能力调用。instanceID 是路由键，capability 是能力名（如 "db.query"），
    // params 是入参（键名与 manifest 入参 schema 一致）。返回任意 JSON 友好值。
    // 未实现该能力 → 返回 types.E(types.ErrServiceNotAvailable, capability+" not implemented")。
    Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error)

    // 释放该 instance 的连接句柄（软清理；进程退出时兜底回收）。
    Close(ctx context.Context, instanceID string) error
}
```

实现示例（db 插件的骨架）：

```go
func (i *impl) Invoke(ctx context.Context, instanceID, capability string, params map[string]any) (any, error) {
    switch capability {
    case "db.query":
        return i.query(ctx, instanceID, params)
    case "db.write":
        return i.write(ctx, instanceID, params)
    case "db.schema":
        return i.schema(ctx, instanceID, params)
    default:
        return nil, types.E(types.ErrServiceNotAvailable, capability+" not implemented")
    }
}

// query 是私有能力函数：从 params 取入参（键名与 config_schemas 一致），
// 返回 JSON 友好值（map[string]any / []any / 标量），形状与 output_schemas 一致。
func (i *impl) query(ctx context.Context, instanceID string, params map[string]any) (any, error) {
    sqlText, _ := params["sql"].(string)
    if sqlText == "" {
        return nil, types.E(types.ErrBadArgument, "sql 必须提供非空语句")
    }
    e, err := i.connFor(instanceID)
    if err != nil {
        return nil, err
    }
    rows, err := e.db.QueryContext(ctx, sqlText)
    if err != nil {
        return nil, types.E(types.ErrGeneric, err.Error())
    }
    defer rows.Close()
    return rowsToResult(rows) // 返回 map[string]any{"columns":…, "rows":…, "row_count":…}
}
```

### 4.1 入参约定（params 键名）

- `params` 是 `map[string]any`，键名与 manifest `config_schemas` 的 `properties` **完全一致**。宿主 CLI 从 schema 推导 flag（`string`/`integer`/`number`/`boolean`，以及 `array`/`object`——ADR-043），收集成 params 后经通用 `Invoke` 传入。
- **参数形状校验分两层**：协议级（宿主）只做 `--instance` 必须指定、`file` 的 pathroot 越界；能力级（required/范围/语义）由**插件在 `Invoke` 里自校验**——宿主不代劳（宿主不解释业务语义）。插件应 fail-closed：缺 required 键 → `BAD_ARGUMENT`。

| kind | 能力 | 入参键（config_schemas properties） |
|---|---|---|
| db | `db.query` / `db.write` | `sql`（必需；可选 `limit`） |
| db | `db.schema` | 无 |
| mq | `mq.consume` | `topic`（必需）；`group` / `offset` / `max_messages` / `wait` |
| mq | `mq.publish` | `topic`（必需）；`key` / `value`；MQTT 另有 `retain`（布尔，订阅者上线即收到最后一条） |
| mq | `mq.partitions` | `topic`（必需） |
| mq | `mq.offsets` | `topic`（必需） |
| db | `db.scan` | `pattern` / `cursor` / `count`（SCAN 分批，用返回的 `cursor` 续读） |
| db | `db.pipeline` | `sql`（多条命令按行分隔，一次往返，逐条回传） |
| file | `file.list` / `file.delete` | `path` |
| file | `file.open` | `path`（必需）；`offset` / `max_bytes` |
| file | `file.write` | `path` / `data`（均必需） |
| file | `file.stat` | `path`（必需） |
| file | `file.rename` | `from` / `to`（均必需，两侧都在 root 内） |
| file | `file.mkdir` | `path`（必需，含中间层） |
| file | `file.chmod` | `path` / `mode`（八进制权限位，十进制整数传入） |
| cache | `cache.get` / `cache.del` | `key` |
| cache | `cache.set` | `key` / `value` |

### 4.2 出参约定（返回值形状）

- `Invoke` 返回**任意 JSON 友好值**（`map[string]any` / `[]any` / 标量），形状与 manifest `output_schemas` 一致。宿主只搬运、不解释（`InvokeResult.Result any` 经 gob 传输，`map[string]any` / `[]any` 已在 `sdk/types` 注册）。
- **容器形状：`[]any` 直出仍是推荐写法，但不再是硬要求（ADR-055）**：出参可以是任意 JSON 形状——`[][]any`、`[]string`、`[]map[string]any` 都行，SDK 在写进 wire 之前用 `types.Canonical` 递归把它们规整成 `map[string]any` / `[]any`（gob 只认已注册的具体类型；不规整就会在编码端失败，宿主只看到 `reading body unexpected EOF`，能力结果与错误原文一起丢失——09 §8.19 是一次真实发作）。这层收口放在 SDK 而不是插件作者身上：出参契约本来就是"任意 JSON 值"（本节第一条），把它降级成"必须记住 gob 注册表"，等于给每个新插件埋一个只在真连真跑时才炸的坑（AGENTS §1.1）。`db.query` 的形状仍是 `{columns: []any(string…), rows: []any(每行 []any), row_count: int, column_types: []any(string…)}`（`column_types` 与 `columns` 同序等长，ADR-083）。
- **空结果集是 `[]`，不是 `null`**：数组字段没有元素时必须给 `[]any{}`（`make([]any, 0, n)` 或字面量），不能留下 nil 切片——nil 序列化后是 `null`，直接破坏"数组恒为数组"这条信封契约。`types.Canonical` 不改写 nil 切片（`nil` 与"没有这个字段"在语义上确实不同），所以这一层归插件负责。09 §8.22 是一次真实发作记录（PG 空结果集出 `"rows":null`）。
- **结构体不上 wire（`time.Time` / 库自带结构体也不行）**：`types.Canonical` 只重建 map 与 slice，**不翻译 struct**——这是刻意的（翻译会掩盖插件一侧的类型错误）。但真实世界里库返回的就是结构体：`kafka.Message.Time` 是 `time.Time`、`kafka.Partition.Leader` 是 `kafka.Broker`，直接塞进 `map[string]any` 会让 gob **编码端**失败，宿主只看到 `reading body unexpected EOF`（09 §8.29 的真实事故）。所以"映射成 JSON 友好值"是插件这一层的责任：时间戳给 RFC3339 字符串、结构体取它的标量字段（如 `Leader.ID`）。同理 `file.list` / `file.stat` 的 `mod_time` 一律是 RFC3339Nano 字符串，不是 `time.Time`（`file-sftp` 0.2.1 修正，09 §8.31）。

  **本条已从"约定"升为"强制"（ADR-100）**：`types.Canonical` 遇到未登记的结构体会直接返回错误（错误里带路径与类型名，如 `$.doc 是 myDoc：结构体不能上 wire…`），插件侧以 `GENERIC` 先于编码报出来——宿主看到的是原因，不再是 `unexpected EOF`。可上 wire 的类型只有两类：① `map[string]any` / `[]any` / 标量 / `[]byte`；② 由 `sdk/types` 定义并 `RegisterWireStruct` 登记过的载体（当前只有 `OrderedObject`，用于保字段顺序）。**插件不得自造载体类型**——跨进程 interface 的具体类型必须两端注册，而"两端"只能是共享的 SDK。
- **`db.query` / `db.write` 的区别是结果形态，不是权限**：`db.query` 返回 `{columns, rows, row_count}`，`db.write` 返回 `{affected}`。写命令走 query 通道同样执行——不存在"通道即权限"（ADR-027）。
- **`affected` 是该次执行在目标系统中造成的变更行数**：多语句为各语句之和，级联/触发器副作用是否计入由数据库语义决定（SQLite `total_changes()` 计入，PG `CommandTag` 只计顶层语句）。插件必须取真实总量——**不得只取最后一条语句的计数**（`database/sql` 的 `RowsAffected()` / `conn.Exec` 的 tag 在多语句时只保留最后一条）。无法取得时给 0，不猜。
- **`db.schema` 返回表/视图清单 + 列定义（ADR-036）**：`{tables: [{name, kind, schema?, columns: [{name, type}]}]}`。列名与类型取自目标系统自身元数据（SQLite `PRAGMA table_info`、PG `information_schema.columns`），**不做跨引擎归一化**——类型是原生的，语义归驱动。后端无列概念（如 Redis 的 key）时 `columns` 留空。
- **二进制安全（ADR-031 + ADR-084）**：`file.open.data` / `mq.consume.messages[].value` 等「整条响应体就是字节流」的字段返回 **base64 字符串**；`db.query` 行向量里的二进制值出成 **`{"$b64":"AP+A/g=="}` 对象**（`types.BinaryValue`），与入参 `params` 里的 `{"$b64":...}` 同构（`types.BindArgs` 反向还原）。判定统一走 `types.IsBinaryValue(typeName, b)`：类型名说是二进制列，**或**类型名缺失且字节不是合法 UTF-8 —— 后者不是猜类型，而是确认「JSON 字符串装不下这些字节」。插件侧照原样编码，**不要**自行转成文本——把任意字节当文本直出会损坏数据。
- **`mq.consume` 位置由入参决定（ADR-035）**：`group`（消费组）与 `offset`（显式绝对起点）由调用方给、插件透传，插件**不替调用方选路线**。返回值带 `next_offset`（不透明游标：本批末条 +1 / 空批回显起点 / 未指定 -1），供调用方续读——宿主不解释该值含义。

### 4.3 `Connect` 的统一语义

- 不同 kind 的连接语义不同（db 建连接 / mq 建 client / file 建 SSH+SFTP 会话），但对宿主是**同一个** `Handler.Connect(ctx, instanceID, cfg)`：请求带 `instanceID` + `ConnConfig`，插件自管 per-instance 连接表（`map[string]*conn`，加锁）。
- **`Connect` 是连接型能力的前置，不是协议固定步骤**：db/mq/file 命令必须 `Connect`；无连接语义的插件（echo、纯内存 cache）返回 nil，宿主侧跳过这一步（08 §2.1 L5）。
- `Connect` 必须**幂等可重入**（重复调用先释放旧句柄）：宿主按 instance 复用进程，超时硬取消后会重建。
- **`types.ConnConfig` 的字段与来源（ADR-018）**：

  | 字段 | 内容 | 来源 |
  |---|---|---|
  | `DSN` | 连接串（db/mq 必需；file 缺省为 `root`） | `instance.config.dsn`，或 `credentials.dsn` 解析值（后者优先） |
  | `Params` | 开放键值表：`instance.config` 全部键的**平面化**字符串（标量原样、`[]` 以 `,` 连接、嵌套用 JSON）+ `credentials` 解析值同名并入 + file 类的 `root` | 宿主组装，插件按键名取用（`brokers`/`host`/`port`/`user`/`root`/`sslmode`…） |
  | `Timeout` | 命令级超时上限 | CLI `--timeout`（ADR-010） |

- **`Params` 是宿主→插件的唯一配置通道**：宿主不认识 `brokers`/`sslmode` 这类键名（保持"零驱动感知"），插件缺键时应 **fail-closed** 报 `CONNECT_FAILED`/`BAD_ARGUMENT`，**不得**改从环境变量取值（违反 T9 最小环境）。
- **凭据值的可见面**：`instance.config` 中形如 `env:VAR` / `file:path` / `keyring:name` 的值（05 §3.2 内联引用的写法）由**宿主**在组装 `ConnConfig` 时解析为明文；明文只进入本次 RPC 报文，**绝不**进插件 `cmd.Env`（T9）。
- **SASL / TLS 归插件（ADR-034）**：连接安全层（Kafka SASL 机制、TLS 校验、CA）是插件知识，宿主源码不出现 `sasl`/`tls` 字样。机制实现取自三方库，插件不复刻；`sasl_password` 里的 `@name` 引用由宿主解析后以明文进入本次 `ConnConfig`。
- **`root` 归属**：`root`（允许访问的根目录）是 **instance config 字段**（`~/.loom/config.yaml` 的 instance 级配置），不是连接参数也不是能力入参。定义见 05 §1.7。
- **路径安全**：宿主 `internal/pathroot` 对 `file` 的 `path` 目标做根内归一化校验，越界 → `PATH_VIOLATION`(3)（05 §2）；远程符号链接不受本地校验约束，依赖服务端 chroot/jail。

## 5. SDK 职责（插件作者不用写的部分）

`plugin.Serve(&meta, map[string]any{...})` 一行完成（`meta` 提供 kind/driver/版本——SDK 据此生成日志前缀与握手元数据，插件二进制无需自省 manifest 路径，L5）：

1. gRPC/netrpc 服务注册与生命周期（基于 hashicorp/go-plugin）。
2. **stdout 保护（顺序关键，H8）**：Serve 内**先捕获真实 fd1**（`fd1 := os.NewFile(1, "stdout")`），把它交给 go-plugin 的握手输出——net/rpc 握手的 magic-cookie 行与监听地址行**必须写真实 stdout（fd1）**，宿主从 StdoutPipe 读取；**随后**才把包级 `os.Stdout` 重定向到 stderr，保护应用层输出。顺序颠倒会掐断握手，插件起不来（08 M1 有 stdout 混沌测试）。
3. Handshake 与版本协商：静态（manifest）+ 运行时版本交换（SDK 版本 → 宿主比对）。
4. 结构化错误封装：插件返回 `error` → SDK 转 `types.PluginError{Code, Message}` 跨进程回传（SDK 内置 `E_*` 常量对应 §3.2 稳定 code）。 线协议形态是**单行 JSON**（`types.Wire`），宿主侧 `DecodeWireError` 还原为 `*PluginError`；
不靠 `<CODE>: ` 文本前缀切分——目标系统报错本身带冒号（`dial tcp 127.0.0.1:3310`），
前缀解析会把它误当 code 而退化成 GENERIC（ADR-101）。
5. **不注入任何权限开关**：SDK/插件不得根据宿主给的信息改写连接权限（无 `default_transaction_read_only`、无 `query_only`）——权限来自账号（N4）。
6. deadline 重建 ctx（ADR-010）：请求报文携带宿主 `DeadlineUnixNano`；SDK 服务端用 `context.WithDeadline(context.Background(), deadline)` 重建 ctx 传入插件的 `Query(ctx, …)` 等方法。取消是**软取消**；宿主侧强杀是进程粒度（见 6.4）。
7. 日志前缀：SDK 的 logger 自动加 `[plugin:<kind>-<driver>]`（来自 `meta`）并输出到 stderr。

### 5.1 sdk/testing：插件单测 mock host

- `sdk/testing.Host` 让插件**无真实 loom 宿主**跑单测：挂载实现 → 探测能力 → 调用接口，
  与 `sdk/plugin/serve.go` 的注册分派与通配实例路由（ADR-012）**完全同构**。
- 插件测试里 `testing.New(map[string]any{"*": impl})` 挂实现，`h.Invoke(ctx, instanceID, capability, params)`
  走宿主视角的调用序列；未实现的能力由插件自身的 `Invoke` default 分支返回 `SERVICE_NOT_AVAILABLE`。
- 用途：验证"我的 impl 在宿主眼里行为正确"（能力分派、错误码、入参/出参形状），
  **不**复刻进程边界/握手/信封（那些由宿主 M1 集成测试覆盖）。
- 使用示例与完整指南见 [plugin-guide.md](plugin-guide.md) §4。

## 6. 插件生命周期（宿主管理）

```
discovered → manifest 校验通过 → spawned（进程拉起）→ handshake（版本协商）
   → ready → serving requests
   → crash（子进程退出）→ backoff（指数退避，最大 30s）→ respawn
   → 宿主优雅退出 → 通知 Close → 进程退出
```

- 宿主对每个 `plugin` 启动一个进程；进程内按 `plugin:instance` 注册独立 go-plugin 服务对象（ADR-010）。进程在宿主生命周期内保持（请求期间与空闲均不回收），直到宿主优雅退出或崩溃后按退避重启。空闲回收列为未来优化，不在本版本。
- 崩溃恢复：`PLUGIN_CRASHED`(4) 信封 + stderr 记录崩溃原因 + 退避重启（F9/N6）。
- 优雅退出（N14）：宿主收到 SIGINT/SIGTERM → 停止接收新命令 → 通知所有插件 `Close` → 释放 → 退出 0。
- **6.4 超时与取消（ADR-010 权威定义）**：
  - 宿主命令超时（默认 30s，上限 300s）到达 → 宿主向插件发 `Cancel{InstanceID}`（软取消，SDK 端 ctx 取消）；
  - 插件未在宽限期（默认 2s）内返回 → 宿主**关闭该插件进程连接**（硬取消，进程粒度）——同一进程上其他 instance 的在途调用会一并中断（影响面 = 该插件进程，文档明示）；
  - 插件若需要 instance 间完全隔离，可自行把每个 instance 部署为独立进程（插件方选择）；宿主不承诺同进程隔离。

## 7. 生态工具：loom plugin 子命令

| 命令 | 行为 | 校验 |
|---|---|---|
| `loom plugin init --kind db --driver mydb [--dir ./mydb]` | 生成 plugin.yaml + `go.mod` + `main.go` 骨架（含 mock 连接与测试）。**骨架即契约**：`output_schemas`/`write_capabilities`/`boundaries` 按 kind 预置完整，入参示范 `array`/`object`/`enum`/`default`，`.go` 写出前过 `go/format`，`go.mod` 的 `go` 指令取宿主自身版本 | 生成即 gofmt 合规；自带 `TestHostInvoke`（遍历全部能力 Invoke）与 `TestOutputSchemasMatchInvoke`（ADR-044 插件侧 golden 对账） |
| `loom plugin build [--dir ./mydb]` | 构建出 `loom-plugin-db-mydb[.exe]`（CGO_ENABLED=0，-ldflags -s -w） | 产物命名合法、体积有上限告警 |
| `loom plugin install [--dir ./mydb]` | 校验 manifest → 复制二进制到插件目录 → 写 `~/.loom/plugins/index.json` | sdkVersion 匹配、二进制可执行、capabilities 合法；**并对账 `plugin.yaml` ↔ 二进制 manifest**（kind/driver/version/sdkVersion/capabilities 集合，不一致 → `MANIFEST_MISMATCH` exit 4，不落盘，ADR-048） |
| `loom plugin check [--dir ./mydb] [--strict]` | 只读体检：manifest 自洽、sdkVersion、`plugin.yaml` ↔ manifest、schema 覆盖、**边界参数是否真的在入参里**、写能力分类（ADR-052） | 默认只报告（`ok=true` exit 0，逐项 `pass/warn/fail`）；`--strict` 有 fail 项 → `MANIFEST_MISMATCH` exit 4。不建连、不执行能力、不写目录 |
| `loom plugin uninstall <plugin>` | 从目录与 index 移除 | — |
| `loom plugin adopt [<kind:driver>\|--all] [--dir <plugin-dir>]` | 为**已部署但未登记**的二进制建立哈希基线（ADR-051）：文件名 ↔ manifest 自述对账、sdk 兼容校验、已登记不覆盖；哈希一致但版本漂移时只刷新登记元数据（ADR-053）。幂等 | 身份不符/版本不符 → 落 `skipped` 带理由；一次落盘，报告与写入同源 |
| `loom status` | 展示插件发现/加载/存活/版本/健康；`registry` 段对账 `index.json` ↔ 插件目录（missing/orphan/sha256_mismatch，ADR-049）与登记元数据 ↔ manifest 自述（`manifest_drift`，ADR-053）；偏差进 `warnings`；加 `--check` 才对每个实例真的 `Connect` 一次（只读、不改 config，ADR-142） | — |
| `loom doctor` | 检查 go 版本、插件目录权限、配置权限、keyring 可用性 | — |

**三步走（对外口径）**：
```bash
loom plugin init --kind db --driver mydb     # 1. 模板
# 编辑 plugin.yaml + 实现接口（4.1/4.2/4.3 对应方法）
loom plugin build                             # 2. 构建
loom plugin install                           # 3. 安装 → loom schema 立即可见
```

> 动手向完整指南（含 mock host 单测、常见坑）见 [plugin-guide.md](plugin-guide.md)。

## 8. 与宿主零耦合（N8）+ 插件间完全独立（强制）

- 插件 `go.mod` **只能** require `github.com/waylondev/loom/sdk`（+ 所需协议驱动），**不得** require 宿主（路径或 module）。仓库内 12 个第一方插件用 `require v0.0.0` + `replace => ../sdk`，不依赖任何已发布版本即可构建（07 §3.2）；但 **`plugin init` 生成的骨架写真实模块版本**（当前**已发布**的 `v0.3.0`；只写代理上能解析的号，否则 tidy 落空转 git 一路超时），让外部作者 `go mod tidy` 一次就过——骨架是给外面人用的，不该把仓库内的 replace 习惯当成默认。
- **SDK 可 `go get`（ADR-056）**：module 地址就是托管地址 `github.com/waylondev/loom/sdk`，随仓库打 `sdk/vX.Y.Z` tag（当前已发布 `sdk/v0.3.1`；下一批 SDK 改动对应 `sdk/v0.3.2`，发布后再把骨架常量 bump 上去）。外部作者两种接法：`require github.com/waylondev/loom/sdk v0.3.1`（走 proxy，**这是 `plugin init` 骨架默认写法**），或 `replace` 指向本机 clone 的 `sdk/`（离线/改 SDK 时用）。仓库内 12 个第一方插件用后者（`require v0.0.0` + `replace => ../../sdk`），因此本地与 CI 构建**不依赖已发布 tag**。**tag 号与握手号是两套**：`sdk/vX.Y.Z` 管 `go get` 解析（发过的号不能回收，`sdk/v0.3.0` 已发布、`sdk/v0.2.0` 早已作废），`types.SDKVersion`（=0.3.0）管插件与宿主的协议握手；骨架 go.mod 写前者、plugin.yaml 的 `sdkVersion` 写后者。示例见 `examples/sdk-plugin/`（独立 module，CI 单独编译）。
- **两个版本不是同一个数字（ADR-057）**：sdk/vX.Y.Z 是 **module 版本**，只管 go get 拿的是哪份代码；manifest 的 sdkVersion（= types.SDKVersion，现 0.3.0）是**协议版本**，宿主在握手时**精确比对**，不等即 SDK_VERSION_MISMATCH（exit 4）。只有 wire 可见面（信封字段集、能力名、错误码、types 跨 wire 类型、Canonical 语义）变化才动协议版本，且必须宿主 + 全部第一方插件同批发布、先写 ADR；改注释或内部 helper 只动 module 版本。所以按 sdk/v0.3.0 编译的插件，sdkVersion 仍写 0.3.0 —— 填 module 版本会被 plugin adopt/check 判为不兼容。
- **插件间零依赖（完全独立）**：每个插件是独立的 Go module（`github.com/waylondev/loom/plugins/<dir>`）与独立二进制，**不得** import 其他插件（module 或包路径）、不得共享状态/全局变量/文件；插件间唯一的交流面是宿主（config/信封），插件彼此不可见、不可调用、不可感知对方存在。删除/替换任一插件不影响其余插件与宿主。插件的对外身份是二进制名 `loom-plugin-<kind>-<driver>`，module 路径只是构建期身份（不承诺 `go get`）。
- CI 对插件模块做 import 审查：包路径不得匹配 `cmd/loom` / `internal/*`（宿主内部），亦不得匹配 `loom-plugin-*`（其他插件）。
- SDK 本身不含任何协议驱动；插件自行引入（DRY，N8）。

## 9. 错误码与日志（对插件作者的要求）

- 插件返回 `error`；不自行设计错误码体系（SDK 转译）。需要给出**具体**错误码时用 `types.E(code, msg)`，码值取 03 §3.2 稳定清单，其余情况交给 SDK 转译。
- **错误码跨进程保真（ADR-017）**：net/rpc（gob）只传 error 的**文本**，故 SDK 约定错误文本为 `<CODE>: <message>`；宿主 `sdk/client` 用 `types.DecodeWireError` 还原为 `*PluginError`（未知前缀降级 `GENERIC`）。插件侧**无需做任何事**——照旧 `return types.E(...)` 即保住 code→exit 映射。
- 错误语义要**可判**：连接/握手失败用 `CONNECT_FAILED`，语句执行为失败（约束冲突、类型错误）用 `GENERIC`——不得把语句错误报成连接错误，否则 agent 会按"重试连接"语义处理（ADR-024 实测发现的问题）。
- **ctx 结局不自己判（ADR-079）**：`context.DeadlineExceeded` 实现了 `net.Error`，先判 `net.Error` 会把"我方时钟到了"说成 5；把 `Canceled` 混进 6 又会把 Ctrl-C 说成超时。分类函数里统一用 `types.CtxCodeOf(err)`（或 `types.CtxCode(ctx)`），非空就按它返回，**再**走驱动类型 / `net.Error`。文案仍由现场给。
- 禁止写 stdout；日志用 SDK logger（自动前缀到 stderr）。
- 错误消息中禁止包含 DSN/密码（SDK 代脱敏，另见 05 §4.5）。
- 插件不得读写 `~/.loom/` 配置。

## 10. 驱动实现要求：官方/事实标准客户端（ADR-024 / AGENTS §6）

- **插件必须用官方或事实标准客户端连接目标系统**，禁止自研协议实现（如自写 RESP/MySQL 握手/HTTP 分帧）。
  已批准清单见 AGENTS.md §6.2（pgx / go-redis / kafka-go / pkg-sftp / modernc-sqlite）。
- **禁止"本地替代后端"**：插件不得自起内存服务冒充连接（自起空库 + 忽略 `DSN` 会让"能连上"成为假象）。
  测试可用内存服务端，但**生产代码路径只允许真连 `ConnConfig.DSN`**。
- **连接失败必须 fail-closed**：`DSN` 缺失 → `BAD_ARGUMENT`(2)；连不上 → `CONNECT_FAILED`(5)；不得静默降级到本地/默认地址。
- **`db.write` 的 `sql` 入参整串一次下发**：不切分、不改写、不自行包事务。多语句/复合语句/显式事务
  由驱动与服务端解释；`affected` 取该次执行的**真实变更行数**（多语句为各句之和，含级联副作用与否依库语义），
  不得只取最后一条语句的计数；无法取得时给 0，不猜。
- **错误文本原样保留（N16/ADR-028）**：`error.message` 用驱动/目标系统的原始文本，不加插件名前缀、不"友好化"；
  只允许把 DSN 里的凭据替换为 `***`。类别由 `error.code` 表达（连接失败 `CONNECT_FAILED`，语句失败 `GENERIC`）。
- 若确实需要自研（无库可用），须按 AGENTS.md §6.1 在 `docs/02` 立 ADR 并登记否决候选。