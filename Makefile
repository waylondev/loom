# loom Makefile 兼容层（07 §2：与 Taskfile.yml 等价目标；Unix 语义，Windows 用 task 或 PowerShell）
# 目标：build / test / lint / fuzz / golden / release / size

GO       ?= go
GOPROXY  ?= https://goproxy.cn,direct
LDFLAGS  ?= -s -w
HOST_BIN ?= loom

.PHONY: build test test-race vet lint fuzz golden size release clean

# 构建宿主 + 依赖（Unix：全部插件）
build: build-host

build-host:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) build -ldflags="$(LDFLAGS)" -o $(HOST_BIN) ./cmd/loom

test:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test ./...

test-race:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test -race ./...

vet:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) vet ./...

lint: vet
	gofmt -l .

fuzz:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test ./internal/guard/ -fuzz=FuzzCheckDBSQL -fuzztime=30s

golden:
	CGO_ENABLED=0 GOPROXY=$(GOPROXY) $(GO) test ./internal/cli/... -run 'TestGoldenFiles|TestVersionGoldenShape|TestExemptCommandsNoInstanceNoPlugin'

size: build-host
	ls -la $(HOST_BIN)

release:
	goreleaser release --snapshot --clean

clean:
	rm -f $(HOST_BIN)
	rm -rf dist/