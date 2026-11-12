#!/bin/bash
# ====================================================================
# 部署基础设施容器（mysql/redis/minio/nginx/rabbitmq）
#   - 建数据目录
#   - 配置 Docker 镜像加速
#   - 部署 nginx.conf
#   - docker-compose up 这些服务（不动 memory-record，那个由 deploy-app.sh 管）
# ====================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
ENV_FILE="${SCRIPT_DIR}/.env"

# ---------- 加载 .env ----------
if [ ! -f "$ENV_FILE" ]; then
    echo "❌ 未找到 $ENV_FILE"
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

# 预检：免密未就绪立即退出
if ! "${SSH_CMD[@]}" "${SSH_TARGET}" "true" >/dev/null 2>&1; then
    echo "❌ SSH 免密登录未就绪。请先执行：ssh-copy-id ${SSH_TARGET}"
    exit 1
fi

# 基础设施服务列表（不含 memory-record）
INFRA_SERVICES=(mysql redis minio nginx rabbitmq)

echo "=================================================="
echo "  部署基础设施到 ${SSH_TARGET}"
echo "  服务: ${INFRA_SERVICES[*]}"
echo "=================================================="

# ===== 1. 上传 docker-compose.yaml =====
echo ">>> [1/6] 上传 docker-compose.yaml..."
"${SSH_CMD[@]}" "${SSH_TARGET}" "mkdir -p ${REMOTE_DIR}"
"${SCP_CMD[@]}" "${PROJECT_ROOT}/docker-compose.yaml" "${SSH_TARGET}:${REMOTE_DIR}/docker-compose.yaml"

# ===== 2. 上传 nginx.conf =====
echo ">>> [2/6] 上传 nginx.conf..."
"${SSH_CMD[@]}" "${SSH_TARGET}" "mkdir -p ${DATA_BASE}/nginx"
"${SCP_CMD[@]}" "${PROJECT_ROOT}/resource/nginx.conf" "${SSH_TARGET}:${DATA_BASE}/nginx/nginx.conf"

# ===== 3~6. 远程执行 =====
echo ">>> [3/6] 远程配置 Docker 镜像加速 / 建数据目录 / 启动基础设施..."
"${SSH_CMD[@]}" "${SSH_TARGET}" bash <<REMOTE_CMDS
set -e

# ---------- 检测 compose 命令 ----------
if command -v docker-compose >/dev/null 2>&1; then
    COMPOSE="docker-compose"
elif docker compose version >/dev/null 2>&1; then
    COMPOSE="docker compose"
else
    echo "❌ 未检测到 docker-compose 或 docker compose"
    exit 1
fi
echo ">>> 使用 \${COMPOSE}"

# ---------- 3. Docker 镜像加速 ----------
if ! docker info 2>/dev/null | grep -qE "Registry Mirrors"; then
    echo ">>> [3/6] 配置 Docker Hub 镜像加速..."
    mkdir -p /etc/docker
    [ -f /etc/docker/daemon.json ] && cp /etc/docker/daemon.json /etc/docker/daemon.json.bak.\$(date +%s)
    cat > /etc/docker/daemon.json <<'MIRROR_EOF'
{
  "registry-mirrors": [
    "https://docker.m.daocloud.io",
    "https://docker.1panel.live",
    "https://hub-mirror.c.163.com",
    "https://docker.mirrors.ustc.edu.cn"
  ]
}
MIRROR_EOF
    systemctl daemon-reload
    systemctl restart docker
    sleep 3
    echo "  ✓ 镜像加速已配置"
else
    echo ">>> [3/6] 镜像加速已配置，跳过"
fi

# ---------- 4. 创建数据目录 ----------
echo ">>> [4/6] 创建数据目录..."
for d in \\
    ${DATA_BASE}/mysql/conf ${DATA_BASE}/mysql/data \\
    ${DATA_BASE}/redis/data \\
    ${DATA_BASE}/minio/data ${DATA_BASE}/minio/config \\
    ${DATA_BASE}/nginx/html ${DATA_BASE}/nginx/ssl \\
    ${DATA_BASE}/rabbitmq/data \\
    ${REMOTE_DIR}/log; do
    if [ -d "\$d" ]; then
        echo "  ✓ 已存在: \$d"
    else
        mkdir -p "\$d"
        echo "  + 已创建: \$d"
    fi
done

# ---------- 5. 按需拉镜像 / 启动容器 ----------
cd ${REMOTE_DIR}

declare -a TO_START=()
declare -a TO_PULL=()

for svc in ${INFRA_SERVICES[*]}; do
    running=\$(docker ps --filter "status=running" --format '{{.Names}}' | grep -x "\${svc}" || true)
    if [ -n "\${running}" ]; then
        echo "  ✓ \${svc} 已在运行，跳过"
        continue
    fi

    img=\$(\${COMPOSE} config --images \${svc} 2>/dev/null | tail -1)
    if [ -n "\${img}" ] && docker image inspect "\${img}" >/dev/null 2>&1; then
        echo "  ✓ \${svc} 镜像已存在: \${img}"
    else
        echo "  + 需拉取 \${svc} 镜像: \${img}"
        TO_PULL+=("\${svc}")
    fi
    TO_START+=("\${svc}")
done

if [ \${#TO_PULL[@]} -gt 0 ]; then
    echo ">>> [5/6] 拉取镜像: \${TO_PULL[*]}"
    \${COMPOSE} pull \${TO_PULL[*]}
else
    echo ">>> [5/6] 所有镜像已就绪，跳过拉取"
fi

if [ \${#TO_START[@]} -gt 0 ]; then
    echo ">>> [6/6] 启动容器: \${TO_START[*]}"
    \${COMPOSE} up -d --no-deps \${TO_START[*]}
    sleep 5
else
    echo ">>> [6/6] 所有基础设施容器已在运行，无需启动"
fi

echo ""
echo ">>> 容器状态："
\${COMPOSE} ps
REMOTE_CMDS

echo ""
echo "=================================================="
echo "  ✓ 基础设施部署完成"
echo "  接下来：bash build/deploy-app.sh   (部署应用)"
echo "          bash build/check-ssl.sh     (检查证书)"
echo "=================================================="
