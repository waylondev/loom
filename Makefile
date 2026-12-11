# loom Makefile 兼容层（07 §2：与 Taskfile.yml 等价目标；Unix 语义，Windows 用 task 或 PowerShell）
# 目标：build / test / lint / fuzz / golden / release / deps

GO       ?= go
GOPROXY  ?= https://goproxy.cn,direct
LDFLAGS  ?= -s -w
HOST_BIN ?= loom

.PHONY: build build-host build-plugins test test-modules test-race vet lint fuzz golden deps release clean

# 构建宿主 + 依赖（Unix：全部插件）
build: build-host build-plugins

build-host:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) build -ldflags="$(LDFLAGS)" -o $(HOST_BIN) ./cmd/loom

# 全部第一方插件（独立 module，GOWORK=off）
build-plugins:
	mkdir -p dist/plugins
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/echo        -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-echo-echo .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/cache-memory -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-cache-memory .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/db-file     -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-db-file .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/db-redis    -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-db-redis .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/db-postgres -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-db-postgres .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/db-mysql    -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-db-mysql .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/db-oracle   -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-db-oracle .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/db-mongo    -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-db-mongo .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/mq-kafka    -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-mq-kafka .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/mq-mqtt     -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-mq-mqtt .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/file-sftp   -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-file-sftp .
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) build -C plugins/http      -ldflags="$(LDFLAGS)" -o ../../dist/plugins/loom-plugin-http-raw .

test:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test ./...

# sdk + 全部插件模块测试（与 CI 一致）
test-modules:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C sdk ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/echo ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/cache-memory ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/db-file ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/db-redis ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/db-postgres ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/db-mysql ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/db-oracle ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/mq-kafka ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/mq-mqtt ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/file-sftp ./...
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) GOWORK=off $(GO) test -C plugins/http ./...

test-race:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test -race ./...

vet:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) vet ./...

lint: vet
	gofmt -l .

fuzz:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test ./internal/pathroot/ -fuzz=FuzzWithin -fuzztime=30s

golden:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test ./internal/cli/... -run 'TestGoldenFiles|TestVersionGoldenShape|TestExemptCommandsNoInstanceNoPlugin'

deps:
	bash scripts/check-host-deps.sh

# 发布产物：当前平台（宿主 + 全部第一方插件）→ dist/release/*.tar.gz + sha256
# 三平台矩阵由 .github/workflows/release.yml 在 tag `v*` 上跑同一脚本（07 §3.2）。
release:
	bash scripts/release-package.sh

clean:
	rm -f $(HOST_BIN)
	rm -rf dist/