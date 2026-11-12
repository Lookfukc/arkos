#!/bin/bash
# ====================================================================
# 部署 memory-record 应用服务（仅 app，不动基础设施）
#   - 本地构建镜像 → 推送到服务器 → 重启该服务
# ====================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
ENV_FILE="${SCRIPT_DIR}/.env"

# ---------- 加载 .env ----------
if [ ! -f "$ENV_FILE" ]; then
    echo "❌ 未找到 $ENV_FILE，请先 cp .env.example .env"
    exit 1
fi
set -a
. "$ENV_FILE"
set +a

SSH_TARGET="${SERVER_USER}@${SERVER_HOST}"
# ---------- SSH 免密（密钥认证，Mac/Linux/Windows 通用） ----------
# 首次使用前在本地执行一次：ssh-keygen -t ed25519 && ssh-copy-id ${SERVER_USER}@${SERVER_HOST}
# BatchMode=yes：密钥没配好就直接失败，不弹密码框、不卡住
SSH_OPTS=(-o StrictHostKeyChecking=no -o BatchMode=yes -o ConnectTimeout=10)
SSH_CMD=(ssh "${SSH_OPTS[@]}")
SCP_CMD=(scp "${SSH_OPTS[@]}")

# 预检：免密未就绪立即退出，避免白跑后面的 docker build
if ! "${SSH_CMD[@]}" "${SSH_TARGET}" "true" >/dev/null 2>&1; then
    echo "❌ SSH 免密登录未就绪。请先执行：ssh-copy-id ${SSH_TARGET}"
    exit 1
fi

echo "=================================================="
echo "  部署 ${SERVICE_NAME} → ${SSH_TARGET}"
echo "=================================================="

# ===== 1. 本地构建镜像 =====
echo ">>> [1/6] 本地构建镜像 ${IMAGE_NAME}:${IMAGE_TAG} ..."
docker build --platform linux/amd64 -t "${IMAGE_NAME}:${IMAGE_TAG}" "${PROJECT_ROOT}"

# ===== 2. 导出镜像 =====
echo ">>> [2/6] 导出镜像..."
docker save "${IMAGE_NAME}:${IMAGE_TAG}" | gzip > /tmp/${IMAGE_NAME}.tar.gz

# 清理本地构建产生的 <none> 悬空镜像
echo ">>> 清理本地悬空镜像..."
docker image prune -f >/dev/null 2>&1 || true

# ===== 3. 清理服务器旧代码（每次部署前清空，避免残留文件冲突） =====
echo ">>> [3/6] 清理服务器旧目录 ${REMOTE_DIR} ..."
"${SSH_CMD[@]}" "${SSH_TARGET}" "rm -rf ${REMOTE_DIR} && mkdir -p ${REMOTE_DIR}"

# ===== 4. 同步代码（排除脚本、镜像、日志等；tar 管道免装 rsync，跨平台通用） =====
# 注：上一步已 rm -rf 整个 REMOTE_DIR，目录是空的，无需 --delete 语义
echo ">>> [4/6] 同步代码到服务器..."
tar czf - \
    --exclude='.git' \
    --exclude='node_modules' \
    --exclude='*.log' \
    --exclude='*.sh' \
    --exclude='.DS_Store' \
    --exclude='log' \
    --exclude='scripts' \
    --exclude='build' \
    --exclude='mysql' \
    --exclude='redis' \
    --exclude='nginx' \
    --exclude='resource' \
    --exclude='CLAUDE.md' \
    --exclude='README.md' \
    -C "${PROJECT_ROOT}" . \
    | "${SSH_CMD[@]}" "${SSH_TARGET}" "tar xzf - -C ${REMOTE_DIR}"

# ===== 5. 上传镜像 =====
echo ">>> [5/6] 上传镜像到服务器..."
"${SCP_CMD[@]}" /tmp/${IMAGE_NAME}.tar.gz "${SSH_TARGET}:/tmp/"

# ===== 6. 加载镜像 + 重启服务 =====
echo ">>> [6/6] 加载镜像并重启服务..."
"${SSH_CMD[@]}" "${SSH_TARGET}" bash <<REMOTE_CMDS
set -e

# 优先用 docker-compose（v1），其次 docker compose（v2）
if command -v docker-compose >/dev/null 2>&1; then
    COMPOSE="docker-compose"
elif docker compose version >/dev/null 2>&1; then
    COMPOSE="docker compose"
else
    echo "❌ 未检测到 docker-compose 或 docker compose"
    exit 1
fi

echo ">>> 加载镜像..."
docker load < /tmp/${IMAGE_NAME}.tar.gz

# 清理服务器端残留：先删停止的容器，再删 <none> 悬空镜像
echo ">>> 清理服务器悬空容器和镜像..."
docker container prune -f >/dev/null 2>&1 || true
docker image prune -f >/dev/null 2>&1 || true

echo ">>> 重启 ${SERVICE_NAME} 服务..."
cd ${REMOTE_DIR}
\${COMPOSE} stop ${SERVICE_NAME} || true
\${COMPOSE} rm -f ${SERVICE_NAME} || true
\${COMPOSE} up -d ${SERVICE_NAME}

echo ">>> 等待启动..."
sleep 3
docker ps --filter "name=${SERVICE_NAME}" --format "table {{.Names}}\t{{.Status}}\t{{.Ports}}"

# 清理临时镜像包
rm -f /tmp/${IMAGE_NAME}.tar.gz
REMOTE_CMDS

echo ""
echo "=================================================="
echo "  ✓ ${SERVICE_NAME} 部署完成"
echo "=================================================="
