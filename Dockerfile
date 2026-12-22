# ---------- 第一段：构建控制台静态页 ----------
# --platform=$BUILDPLATFORM：这一段始终在构建机的平台上跑。产物是不分平台的静态文件，
# 一次构建多个平台（docker buildx --platform …）时不用靠模拟，快得多。
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /src/web
# 国内网络可以换成镜像源：--build-arg NPM_CONFIG_REGISTRY=https://registry.npmmirror.com
ARG NPM_CONFIG_REGISTRY=https://registry.npmjs.org/
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
# 产物直接写进 /src/internal/console/dist，下一段取用
RUN npm run build

# ---------- 第二段：编译出一个静态二进制 ----------
# 元数据库是纯 Go 实现，不需要 CGO，所以运行镜像里可以什么都不带。
# 这一段也固定在构建机的平台上跑，要编哪个平台由下面的 TARGETOS / TARGETARCH 决定（交叉编译）。
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
# 国内网络可以换成镜像源：--build-arg GOPROXY=https://goproxy.cn,direct
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} GOFLAGS=-mod=readonly CGO_ENABLED=0
COPY go.mod go.sum ./
# 主模块通过 replace 引用 Go SDK（sdk/go），它的 go.mod 要先到位，go mod download 才读得到
COPY sdk/go/go.mod ./sdk/go/go.mod
RUN go mod download
COPY . .
COPY --from=web /src/internal/console/dist ./internal/console/dist
# 目标平台由 docker build / buildx 自动给出；不用 buildx 直接构建时是本机的平台，两个值留空也一样。
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=0.1.0
ARG VCS_REF=unknown
RUN GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
        -ldflags "-s -w -X main.version=${VERSION}" -o /out/arkos . \
    && mkdir /out/data /out/tmp

# ---------- 第三段：运行镜像，里面只有 arkos ----------
# 没有 shell、没有包管理器：除了 arkos 自己，没有任何能被执行的东西。
FROM scratch
# 镜像信息，docker inspect 和镜像仓库都会显示
ARG VERSION=0.1.0
ARG VCS_REF=unknown
ARG SOURCE_URL=https://github.com/Lookfukc/arkos
LABEL org.opencontainers.image.title="arkos" \
      org.opencontainers.image.description="S3 兼容的对象存储：单机和集群是同一个程序，数据口与管理口分开" \
      org.opencontainers.image.source="${SOURCE_URL}" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${VCS_REF}"
COPY --from=build /out/arkos /arkos
# 数据目录预先建好并交给运行账号；挂载卷进来时沿用这个属主
COPY --from=build --chown=1000:1000 /out/data /data
# Raft 日志库是 SQLite，回填时会写临时文件。镜像里没有 /tmp，这里建一个给运行账号，并告诉 SQLite 临时文件放这儿
COPY --from=build --chown=1000:1000 /out/tmp /tmp
USER 1000:1000
# 运行时能设的环境变量见 README 的「配置」。下面三个是镜像里的默认值，都可以在启动容器时覆盖。
ENV ARKOS_DATA_DIR=/data
ENV SQLITE_TMPDIR=/tmp
# 管理口在二进制里默认只监听回环地址。容器里的回环地址外面映射不到，
# 所以镜像内改成监听容器的所有网卡，是否对外开放由运行时的端口映射决定
# （docker-compose.yml 里只映射到宿主机的 127.0.0.1）。
ENV ARKOS_CONSOLE_ADDRESS=:9001
VOLUME /data

# 9000 是 S3 数据口，9001 是管理口（控制台页面 + 管理接口）。
# 9002 是节点之间通信的内部端口，只在多节点时用，不要开放给不可信的网络。
EXPOSE 9000 9001 9002
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/arkos", "healthcheck"]
ENTRYPOINT ["/arkos"]
