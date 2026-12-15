# 备份与恢复

[安装](self-hosting.md) · [升级与回退](upgrade.md)

适用于仓库的自部署 Compose。外部 PostgreSQL 请使用对应的备份工具。**数据库、原始 `APP_SECRET`、版本信息缺一不可。** 网站统计、账号和加密后的凭据都在 PostgreSQL 中。静态文件和程序可以从对应版本重新构建。

## 做一次可检查的备份

在项目根目录执行。以下命令使用容器自带的 [pg_dump](https://www.postgresql.org/docs/16/app-pgdump.html)，不需要在宿主机安装 PostgreSQL。生成的目录位于仓库之外。

~~~sh
(
  set -eu
  umask 077
  dir="$HOME/pingoo-backups/$(date +%Y%m%d-%H%M%S)"
  mkdir -p "$dir"
  cp .env "$dir/.env"
  chmod 600 "$dir/.env"
  git rev-parse HEAD > "$dir/revision"
  docker compose -f docker-compose.selfhosted.yml exec -T db sh -c \
    'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "$dir/pingoo.dump"
  test -s "$dir/pingoo.dump"
  docker compose -f docker-compose.selfhosted.yml exec -T db pg_restore --list \
    < "$dir/pingoo.dump" > "$dir/contents.txt"
  test -s "$dir/contents.txt"
  printf '已完成备份 %s\n' "$dir"
)
~~~

只把最后打印成功的目录视为候选备份。如果配置由外部密钥管理系统覆盖，还要另外保存实际生效的密钥版本。`pg_restore --list` 只能检查归档目录，需通过下面的恢复演练确认数据可用。定期备份、升级前备份，并将备份加密后保存在另一台机器，限制数据库和解密密钥的访问。备份包含用户数据，不要上传到公开仓库。

## 在新环境还原

使用隔离的新主机或全新的 Compose 项目和空卷，避免写入现有实例。只恢复可信来源的备份。演练环境应禁用对外发信、模型调用和计划任务的外部访问，避免与生产实例重复处理任务。以下步骤使用 Bash 或 Zsh，在同一终端运行，先替换备份路径。

### 1. 建立空库，不启动应用

~~~sh
backup="$HOME/pingoo-backups/20261215-090000"
git clone https://github.com/TwoThreeWang/pingoo.git pingoo-restore
cd pingoo-restore
git checkout --detach "$(cat "$backup/revision")"
install -m 600 "$backup/.env" .env
docker compose -f docker-compose.selfhosted.yml up -d db
docker compose -f docker-compose.selfhosted.yml ps
~~~

确认 `db` 健康。保留原始 `APP_SECRET` 和数据库参数。若同机演练，先确认卷名不同，且新配置仅监听本机的空闲端口。不要让新应用提前运行迁移。如果备份来自未上传的本地提交，需要从保存的源码恢复对应版本。

### 2. 导入并检查

~~~sh
docker compose -f docker-compose.selfhosted.yml exec -T db sh -c \
  'pg_restore -U "$POSTGRES_USER" -d "$POSTGRES_DB" --no-owner --no-acl --exit-on-error' \
  < "$backup/pingoo.dump"
docker compose -f docker-compose.selfhosted.yml exec -T db sh -c \
  'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "SELECT count(*) FROM sites"'
~~~

[pg_restore](https://www.postgresql.org/docs/16/app-pgrestore.html) 报错就停止，不要对同一半成品库反复执行导入。检查版本、权限和是否确实为空库，在新的空库重试。到这里可以只做数据库恢复演练。

### 3. 恢复服务

正式切换前停止旧实例的应用，确保没有两个调度器同时运行。需要零丢失时先停写再做最后一次备份。演练环境没有完成隔离前不要启动应用。

~~~sh
docker compose -f docker-compose.selfhosted.yml up -d --build
curl -fsS http://127.0.0.1:5004/healthz
~~~

使用备份时的账号密码登录。核对站点数、最近同步日期、报告和已保存的连接是否可解密。确认无误再切换域名与外部服务。保留旧库和备份，直到新实例完成一次正常同步。
