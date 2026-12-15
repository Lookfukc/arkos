# ---------- 第一段：构建控制台静态页 ----------
FROM node:22-alpine AS web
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
FROM golang:1.26-alpine AS build
WORKDIR /src
# 国内网络可以换成镜像源：--build-arg GOPROXY=https://goproxy.cn,direct
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY} GOFLAGS=-mod=readonly CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/internal/console/dist ./internal/console/dist
ARG VERSION=0.1.0
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/arkos . \
    && mkdir /out/data /out/tmp

# ---------- 第三段：运行镜像，里面只有 arkos ----------
# 没有 shell、没有包管理器：除了 arkos 自己，没有任何能被执行的东西。
FROM scratch
COPY --from=build /out/arkos /arkos
# 数据目录预先建好并交给运行账号；挂载卷进来时沿用这个属主
COPY --from=build --chown=1000:1000 /out/data /data
# SQLite 排序量大、整理库时会写临时文件。镜像里没有 /tmp，这里建一个给运行账号，并告诉 SQLite 临时文件放这儿
COPY --from=build --chown=1000:1000 /out/tmp /tmp
USER 1000:1000
ENV ARKOS_DATA_DIR=/data
ENV SQLITE_TMPDIR=/tmp
# 管理口在二进制里默认只监听回环地址。容器里的回环地址外面映射不到，
# 所以镜像内改成监听容器的所有网卡，是否对外开放由运行时的端口映射决定
# （docker-compose.yml 里只映射到宿主机的 127.0.0.1）。
ENV ARKOS_CONSOLE_ADDRESS=:9001
VOLUME /data

# 9000 是 S3 数据口，9001 是管理口（控制台页面 + 管理接口）
EXPOSE 9000 9001
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/arkos", "healthcheck"]
ENTRYPOINT ["/arkos"]
