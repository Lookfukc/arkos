# arkos 构建入口。
#
#   make            构建控制台前端，再编译出 bin/arkos
#   make build      只编译 Go（要先有控制台产物，否则二进制里的控制台页面是空的）
#   make test       跑全部测试
#   make dev        用源码直接跑起来，数据放在 ./data
#   make docker     构建 Docker 镜像
#
# 控制台产物不进版本库（internal/console/dist 被忽略），所以拿到代码后第一次要先 make。

VERSION ?= 0.1.0
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build web test vet dev clean docker

all: web build

# 走 npm 脚本而不是直接调 vite：Windows 上 esbuild 的临时文件会被杀毒软件占用，见 web/scripts/build.mjs
web:
	cd web && npm install && npm run build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/arkos .

# Go SDK 是一个独立的模块（sdk/go/go.mod），要进到目录里单独跑
test:
	go test ./internal/... .
	cd sdk/go && go test ./...

vet:
	go vet ./internal/... .
	cd sdk/go && go vet ./...

dev:
	go run .

clean:
	rm -rf bin

docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg VCS_REF=$(shell git rev-parse --short HEAD 2>/dev/null) -t arkos:$(VERSION) .
