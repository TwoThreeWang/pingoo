#!/bin/bash
# 任何一步失败就停：拉代码或打包没成功时，不要去重启正在跑的容器
set -e
cd "$(dirname "$0")"

MODE="${1:-}"
FILE="${COMPOSE_FILE:-}"
if [ -z "$FILE" ]; then
  if [ "$MODE" = "selfhosted" ]; then
    FILE="docker-compose.selfhosted.yml"
  elif [ -f docker-compose.selfhosted.yml ] && (docker compose -f docker-compose.selfhosted.yml ps -q db 2>/dev/null | grep -q . || docker-compose -f docker-compose.selfhosted.yml ps -q db 2>/dev/null | grep -q .); then
    echo "检测到自部署数据库容器，自动切换为 docker-compose.selfhosted.yml"
    FILE="docker-compose.selfhosted.yml"
  else
    FILE="docker-compose.yml"
  fi
fi

compose() {
  if docker compose version >/dev/null 2>&1; then
    docker compose -f "$FILE" "$@"
  else
    docker-compose -f "$FILE" "$@"
  fi
}

echo "使用编排文件：$FILE"
echo '开始拉取最新代码'
git pull --ff-only origin main
echo '打包并更新容器'
if [ "$FILE" = "docker-compose.selfhosted.yml" ]; then
  compose build pingoo
  # 不使用 --remove-orphans，且不重建数据库容器，避免误删数据或同项目其他服务
  compose up -d --no-deps --force-recreate pingoo
else
  DOCKER_BUILDKIT=1 docker build -t pingoo:latest .
  # 不用先 down 也不用 --remove-orphans：避免误伤自部署 PostgreSQL 容器
  compose up -d --force-recreate pingoo
fi
