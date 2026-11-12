#!/bin/bash
# ====================================================================
# SSL 证书检查 / 签发 / 续期
#   - 未安装 acme.sh → 安装
#   - 证书不存在 → 签发 + 安装
#   - 证书存在但 30 天内到期 → 续期 + 安装
#   - 证书存在且有效 → 跳过
# ====================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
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

# 预检：免密未就绪立即退出
if ! "${SSH_CMD[@]}" "${SSH_TARGET}" "true" >/dev/null 2>&1; then
    echo "❌ SSH 免密登录未就绪。请先执行：ssh-copy-id ${SSH_TARGET}"
    exit 1
fi

echo "=================================================="
echo "  SSL 证书检查 → ${SSH_TARGET}"
echo "  域名: ${DOMAIN} (含 *.${DOMAIN})"
echo "=================================================="

"${SSH_CMD[@]}" "${SSH_TARGET}" \
    "DATA_BASE='${DATA_BASE}' DOMAIN='${DOMAIN}' \
     ACME_EMAIL='${ACME_EMAIL}' ALI_KEY='${ALI_KEY}' ALI_SECRET='${ALI_SECRET}' \
     bash -s" <<'REMOTE_CMDS'
set -euo pipefail

DATA_BASE="${DATA_BASE}"
DOMAIN="${DOMAIN}"
ACME_EMAIL="${ACME_EMAIL}"
ALI_KEY="${ALI_KEY}"
ALI_SECRET="${ALI_SECRET}"

CRT="${DATA_BASE}/nginx/ssl/${DOMAIN}.crt"
KEY="${DATA_BASE}/nginx/ssl/${DOMAIN}.key"
ACME_BIN="$HOME/.acme.sh/acme.sh"

GREEN="\033[32m"; YELLOW="\033[33m"; RED="\033[31m"; RESET="\033[0m"
info()  { printf "${GREEN}[INFO]${RESET}  %s\n"  "$*"; }
warn()  { printf "${YELLOW}[WARN]${RESET}  %s\n"  "$*"; }
err()   { printf "${RED}[ERR ]${RESET}  %s\n"  "$*" >&2; }

info "域名: ${DOMAIN}"
info "证书路径: ${CRT}"

# ---------- 1. acme.sh 是否安装 ----------
info "【1/4】检查 acme.sh..."
if [ -f "$ACME_BIN" ] && "$ACME_BIN" --version >/dev/null 2>&1; then
    info "  ✓ acme.sh 已安装"
else
    info "  + 安装 acme.sh（邮箱：${ACME_EMAIL}）..."
    curl https://get.acme.sh | sh -s "email=${ACME_EMAIL}"
    "$ACME_BIN" --set-default-ca --server letsencrypt
    info "  ✓ acme.sh 安装完成"
fi

# ---------- 2. 证书状态判断 ----------
need_issue=0   # 是否需要全新签发
need_renew=0   # 是否需要续期

info "【2/4】检查证书状态..."
if [ ! -s "$CRT" ] || [ ! -s "$KEY" ]; then
    warn "  证书文件不存在，需要全新签发"
    need_issue=1
else
    if openssl x509 -checkend 2592000 -noout -in "$CRT" 2>/dev/null; then
        # 30 天内不会过期
        end_date=$(openssl x509 -enddate -noout -in "$CRT" | cut -d= -f2)
        san=$(openssl x509 -in "$CRT" -noout -text | grep -A1 "Subject Alternative Name" | tail -1 | tr -d ' ')
        info "  ✓ 证书有效，到期：${end_date}"
        info "    SAN：${san}"
        info "  ✓ 跳过签发/续期"
        exit 0
    else
        end_date=$(openssl x509 -enddate -noout -in "$CRT" | cut -d= -f2)
        warn "  证书将在 30 天内到期（${end_date}），需要续期"
        need_renew=1
    fi
fi

# ---------- 3. 签发 或 续期 ----------
export Ali_Key="$ALI_KEY"
export Ali_Secret="$ALI_SECRET"

if [ "$need_issue" = "1" ]; then
    info "【3/4】签发通配符证书 *.${DOMAIN}（1~3 分钟）..."
    "$ACME_BIN" --issue --dns dns_ali \
        -d "${DOMAIN}" -d "*.${DOMAIN}" \
        --keylength ec-256
    info "  ✓ 签发成功"
elif [ "$need_renew" = "1" ]; then
    info "【3/4】续期证书..."
    "$ACME_BIN" --renew -d "${DOMAIN}" --ecc --force
    info "  ✓ 续期成功"
else
    info "【3/4】跳过"
fi

# ---------- 4. 安装到 nginx 目录 ----------
info "【4/4】安装证书到 ${DATA_BASE}/nginx/ssl/ ..."
mkdir -p "${DATA_BASE}/nginx/ssl"
"$ACME_BIN" --install-cert -d "${DOMAIN}" --ecc \
    --key-file       "$KEY" \
    --fullchain-file "$CRT" \
    --reloadcmd      "docker exec nginx nginx -s reload 2>/dev/null || true"
info "  ✓ 安装完成"

# 显示证书信息
end_date=$(openssl x509 -enddate -noout -in "$CRT" | cut -d= -f2)
info ""
info "证书到期时间：${end_date}"
info "acme.sh 自动续期已启用（cron 任务），通常无需手动跑本脚本"
REMOTE_CMDS

echo ""
echo "=================================================="
echo "  ✓ SSL 证书检查完成"
echo "=================================================="
