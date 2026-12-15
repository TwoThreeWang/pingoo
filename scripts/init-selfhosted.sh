#!/bin/sh
# 只创建新配置，绝不覆盖运行中的实例。
set -eu
cd "$(dirname "$0")/.."
umask 077
if [ -e .env ] || [ -L .env ]; then
  echo '已有 .env，未做修改。升级请保留原配置，参阅 docs/upgrade.md。' >&2
  exit 1
fi
printf '管理员邮箱 (Admin email): '
IFS= read -r email
case "$email" in
  *@*@*|@*|*@|*[!a-zA-Z0-9._+@-]*) echo '请填写有效的管理员邮箱。' >&2; exit 1 ;;
  ?*@?*) ;;
  *) echo '请填写有效的管理员邮箱。' >&2; exit 1 ;;
esac
admin=$(openssl rand -hex 16)
secret=$(openssl rand -hex 32)
db=$(openssl rand -hex 24)
tmp=$(mktemp .env.init.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
while IFS= read -r line; do
  case "$line" in
    ADMIN_EMAIL=) line="ADMIN_EMAIL=$email" ;;
    ADMIN_PASSWORD=) line="ADMIN_PASSWORD=$admin" ;;
    APP_SECRET=) line="APP_SECRET=$secret" ;;
    DB_PASSWORD=) line="DB_PASSWORD=$db" ;;
  esac
  printf '%s\n' "$line"
done < .env.selfhosted.example > "$tmp"
ln "$tmp" .env
echo '已创建 .env。请在本机查看 ADMIN_PASSWORD，并安全备份 .env。'
