# 自部署 Pingoo

[返回 README](../README.md) · [升级已有实例](upgrade.md) · [排错](troubleshooting.md)

这份教程适合第一次安装。默认组合是一个 Pingoo 容器和一个 PostgreSQL 16 容器，数据库保存在 Docker 命名卷。应用只需启动一个实例。没有服务器或只想看看功能时，可先[练习导入](https://pingoo.c2v2.com/tour)。

## 1. 准备一台机器

- Linux 服务器建议从 2 核、2 GB 内存和 20 GB 可用磁盘开始估算。这是小规模试用建议，未做容量基准测试。网站数量、每天的页面和搜索词数量决定实际用量。编译、数据库整理和备份需要额外空间。
- macOS 或 Windows 可安装 [Docker Desktop](https://docs.docker.com/desktop/)，Windows 建议在启用 Docker 集成的 WSL 终端运行命令。
- Ubuntu 先执行 `sudo apt update && sudo apt install -y git curl openssl`。按 [Docker 官方 Ubuntu 教程](https://docs.docker.com/engine/install/ubuntu/)配置软件源并安装 Engine、Buildx 和 Compose 插件。若仅 Docker 需要管理员权限，下文每条 `docker` 命令前加 `sudo`。
- 下载源码和构建镜像需要访问 GitHub、Docker 镜像库和 Go 模块。同步需要访问 Google API。公网服务建议准备独立域名。

在终端检查工具。每项都应显示版本，`docker version` 应包含 Server。

~~~sh
git --version
openssl version
docker version
docker compose version
docker buildx version
~~~

## 2. 下载并配置

以下命令使用当前主分支。需要固定版本时，在配置前切换到[已发布且包含本教程的版本](https://github.com/TwoThreeWang/pingoo/releases)。下文都在克隆后的 `pingoo` 目录执行。

~~~sh
git clone https://github.com/TwoThreeWang/pingoo.git
cd pingoo
sh scripts/init-selfhosted.sh
~~~

按提示输入你能收信的管理员邮箱。脚本只在本机生成 `.env`，权限为 600。用自己的编辑器打开它，保存 `ADMIN_PASSWORD` 到密码管理器。初始密码不会发邮件。看到“已有 .env”请先确认是否已有安装，切勿为升级重新生成密钥。

<a id="manual"></a>

### 手动填写配置

采用上面的脚本即可跳过本节。仅对没有 `.env` 的新安装执行以下命令。

~~~sh
umask 077
cp -n .env.selfhosted.example .env
openssl rand -hex 32
~~~

用文本编辑器修改 `.env`，重复运行随机数命令，给每个敏感项使用不同的值。避免在共享终端显示这些值。

| 变量 | 如何填写 |
| --- | --- |
| `ADMIN_EMAIL` 与 `ADMIN_PASSWORD` | 首次创建管理员的 Gmail 邮箱（`@gmail.com`）和密码。密码至少 8 字符，推荐随机生成。每次启动会校验配置，已有管理员后改文件不会重置账号 |

升级前请在「设置 → 账号」将管理员登录邮箱改为 Gmail，并同步更新 `ADMIN_EMAIL`。升级后，非 Gmail 账号无法登录、使用旧会话或重置密码。仅修改配置文件无法换绑已有管理员账号。
| `APP_SECRET` | 至少 32 字符，建议 64 位随机十六进制。加密 Google 私钥、模型 Key 和 SMTP 密码等。恢复时必须保留原值 |
| `DB_USER` / `DB_NAME` | 新库默认均为 `pingoo`，建议保留 |
| `DB_PASSWORD` | 首次初始化数据库使用，修改文件无法更改已有数据库用户的密码 |
| `BIND_ADDRESS` / `SERVER_PORT` | 新模板默认 `127.0.0.1` / `5004`。旧配置未指定绑定地址时仍沿用所有网卡监听，请检查端口暴露范围 |
| `TRUSTED_PROXIES` / `REAL_IP_HEADER` | 没有代理时留空。部署到公网前阅读[代理指南](reverse-proxy.md) |
| `MAIL_DRYRUN` | 正常环境保持 `false`。测试模式会把含初始密码的正文写入日志 |

## 3. 启动并检查

~~~sh
docker compose -f docker-compose.selfhosted.yml up -d --build
docker compose -f docker-compose.selfhosted.yml ps
docker compose -f docker-compose.selfhosted.yml logs --tail=50 pingoo
curl -fsS http://127.0.0.1:5004/healthz
~~~

首次构建需要下载依赖。数据库健康后应用会自动执行迁移并创建管理员。预期 `db` 为 healthy，`pingoo` 正在运行，健康检查返回 `ok`。这是进程检查，仍需登录验证数据库。端口冲突可把 `SERVER_PORT` 改成 `5010`，重新执行 `up -d` 并更新后续地址。

## 4. 第一次登录

本机部署打开 [登录页](http://127.0.0.1:5004/login)。如果部署在远程 Linux 服务器，在**自己电脑**的另一个终端运行以下命令，把账号和主机换成自己的 SSH 地址。保持连接，再打开同一登录页。

~~~sh
ssh -N -L 5004:127.0.0.1:5004 username@server.example.com
~~~

1. 输入 `.env` 的管理员邮箱和初始密码。在「设置 → 账号」改密码。以后使用网页上修改的密码。
2. 打开「管理后台 → 设置」，填实际访问地址和默认时区。本机调试可用 `http://127.0.0.1:5004`。等[域名和 HTTPS](reverse-proxy.md)可用后再换成正式地址，邮件链接和安全 Cookie 都依赖它。
3. 单人使用可保持暂停注册。需要找回密码、每日邮件或团队注册时，先[配置 SMTP](smtp.md)并验证能收信。想让模型解释变化时再[添加模型](ai-models.md)。
4. 从概览点「开始设置」，按[图文指南](google-setup.md)导入自己的网站。自部署的 Google 密钥应上传到**自己的实例**。默认采用专业版数据保留时长，明细 180 天、每日总数 395 天。
5. 完成首轮[备份并验证能恢复](backup-restore.md)。

### 可选的公共演示

需要对外展示模拟数据时才运行。任何可访问这个实例的人都能进入共享演示。个人账号与演示隔离，请用隐私窗口访问 `/demo`。

~~~sh
docker compose -f docker-compose.selfhosted.yml exec -T pingoo /pingoo demo
~~~

## 5. 停止与维护

~~~sh
docker compose -f docker-compose.selfhosted.yml stop
docker compose -f docker-compose.selfhosted.yml start
~~~

仅修改 `.env` 后用 `docker compose -f docker-compose.selfhosted.yml up -d` 更新容器。`restart` 不会重读容器环境变量。`down` 会移除容器和网络，通常保留命名卷。**不要加 `-v`**，它会删除数据库卷。不要直接改部署目录名或 Compose 项目名，它们会影响卷名。

## 已有 PostgreSQL 或自行运营 SaaS

[自部署编排](../docker-compose.selfhosted.yml)固定连接内部 `db`，并强制启用 `SELF_HOSTED=true`。只需换成已有数据库时，可单独运行 Go 二进制。

1. 由数据库管理员创建专用数据库及能在其中建表、索引和执行迁移的用户。远程数据库请使用服务商提供的 TLS 参数。
2. 在干净目录按 [.env.example](../.env.example) 配置。设置 `SELF_HOSTED=true`、管理员和 `APP_SECRET`，再填 `DATABASE_URL` 或分项 `DB_*`。完整连接串优先。可用 `LISTEN_ADDR=127.0.0.1:5004` 仅监听本机。
3. 用 Go 1.26 执行 `make build`，在配置目录运行 `./bin/pingoo serve`，正式运行时交给服务管理器。容器内的 `localhost` 指该容器本身。

仓库的 [docker-compose.yml](../docker-compose.yml) 用于已有 `postgres_default` 外部网络、`pingoo:latest` 本地镜像和外部 PostgreSQL 的环境。使用前先确认网络、`DB_HOST` 和主机端口映射。它与新手教程的编排互斥。

只有自己运营分级服务时才选择 `SELF_HOSTED=false`。该模式默认允许注册，提供套餐、卡密和按月 AI 次数。上线前检查注册开关、发信配额、公开页面统计容器、隐私文案和运营方信息。详见[运行参考](reference.md)。
