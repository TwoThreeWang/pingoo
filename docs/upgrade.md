# 升级、回退与镜像

[安装](self-hosting.md) · [备份与恢复](backup-restore.md) · [开发与发布](development.md)

升级前先读[更新日志](../internal/web/changelog.go)，记录 `git rev-parse HEAD`、部署目录、Compose 项目名、数据库版本和镜像标识。**先保存数据库备份并确认保留了原始 `.env`。** 迁移在程序启动时自动执行，必要时安排维护窗口，在最终备份前停止应用写入。

## 从源码升级

适用于使用自部署编排、位于 `main` 分支且没有本地修改的安装。若使用固定版本，请取回对应标签并检出目标版本。自定义代码应先解决合并问题。

~~~sh
git status --short
git pull --ff-only origin main
docker compose -f docker-compose.selfhosted.yml build pingoo
docker compose -f docker-compose.selfhosted.yml up -d --no-deps pingoo
docker compose -f docker-compose.selfhosted.yml logs --tail=80 pingoo
curl -fsS http://127.0.0.1:5004/healthz
~~~

确认数据库正在运行再用 `--no-deps`。如果新版需要新的数据库配置，请按对应发行说明操作。`bash build.sh selfhosted` 是跟随 main 的源码更新快捷方式。不要对固定镜像使用该脚本，它会重新构建本地镜像。

## 使用已发布镜像

工作流在正式发布 GitHub Release 时才构建 Linux amd64 和 arm64 镜像。请先查 [Releases](https://github.com/TwoThreeWang/pingoo/releases) 和 [GHCR 包](https://github.com/TwoThreeWang/pingoo/pkgs/container/pingoo) 确认对应标签存在、工作流已成功且有读取权限。仓库中的版本号与可下载标签可能不同。没有镜像时使用[源码安装](self-hosting.md)。

保留对应版本的 Compose 文件。把 `.env` 中的 `PINGOO_IMAGE` 设为 `ghcr.io/twothreewang/pingoo:vX.Y.Z`，用已确认的完整版本号替换 `vX.Y.Z`。首次安装仍需按安装教程生成管理员和数据库配置。

~~~sh
docker compose -f docker-compose.selfhosted.yml pull pingoo
docker compose -f docker-compose.selfhosted.yml up -d --no-build
docker compose -f docker-compose.selfhosted.yml ps
~~~

## 检查和回退

- 核对页脚版本号、登录状态、站点数、最近同步日期和已保存的模型。日志应没有迁移失败或持续重启。
- 构建或拉取失败时先修复错误，保留原容器。不要运行 `down -v`，不要删除数据库卷或改写 `APP_SECRET`。
- 新版启动后异常，先停止新应用并保留现场。如果明确数据库结构兼容，可切回原始代码或镜像，再运行上述相应步骤。
- 已执行不兼容迁移或无法确认兼容性时，按[恢复教程](backup-restore.md)把升级前备份导入新的空库，配合原版本验证后切换。备份之后的新写入需单独处理。不要直接在旧卷上切换 PostgreSQL 大版本。
