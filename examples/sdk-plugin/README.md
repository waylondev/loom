# 示例：一个外部 module 用 loom-sdk 写插件

这个目录是独立的 Go module——它**不是** loom 的一部分，和任何第三方项目一样，只依赖
`github.com/waylondev/loom/sdk`。它存在的目的是把 B 方案（SDK 作为独立 module 被外部依赖）
钉成可执行的事实，而不是文档里的承诺。

## 它做了什么

给 loom 增加一个全新 kind `sys:env`，能力 `sys.info`：返回宿主 hostname / os / arch / pid / 环境变量数量。
宿主侧改动 **0 行**——只加一行 config 实例、放一个二进制。

## 三步跑通

```bash
cd examples/sdk-plugin
go build -o loom-plugin-sys-env .          # 或 .exe（Windows）

# 放到 LOOM_HOME/plugins/ 下，config.yaml 加：
#   hostenv:
#     plugin: "sys:env"

loom sys info --instance hostenv
```

输出与内置插件逐字节同构（同一套 10 个顶层键），`loom schema plugin sys:env` 也能自省到它的入参/出参 schema。

## 在仓库外怎么用

把 `go.mod` 里的 `replace` 删掉，`require github.com/waylondev/loom/sdk v0.3.0` 走你配置的 GOPROXY 即可
（tag 为 `sdk/v0.3.0`；本批 SDK 改动对应的 `sdk/v0.3.1` 发布后再 bump）。离线、或要改 SDK 本体时，才把 `replace` 指到本机 `loom/sdk`。

## 注意两个版本号

- `require ... v0.3.0` 是**模块版本**（Go 子模块 tag，管 `go get` 解析，发过的号不能回收）；
- `plugin.yaml` 的 `sdkVersion: 0.2.0` 是**握手版本**（`types.SDKVersion`，管插件与宿主协议自洽）。

两者不随彼此变动：改握手号会打断所有已装插件，改模块号回退则让 go.mod 指向旧代码。

## CI 里怎么验

`scripts/check-sdk-external.sh local` 用一个临时模块从"外部作者视角"编一次最小探针；
CI 的 `build-vet-test` 另跑本目录 `go build ./...`，防止示例腐烂。
