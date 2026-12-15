# Pingoo 🐧

**每天一封简报，告诉你哪些网站有变化、哪些页面值得先改。**

[在线使用](https://pingoo.c2v2.com/) · [查看演示](https://pingoo.c2v2.com/demo) · [练习导入](https://pingoo.c2v2.com/tour) · [连接 Google](https://pingoo.c2v2.com/guide) · [自部署教程](docs/self-hosting.md) · [English](README.en.md)

Pingoo 把 Google Analytics 4（GA4）和 Google Search Console 的统计放在同一个看板。适合一个人维护多个网站，也可以只接其中一个数据源。常规统计、异常提醒和每日简报无需配置 AI。

[![Pingoo 多站概览，使用六个模拟网站](web/static/learn/overview.jpg)](https://pingoo.c2v2.com/demo)

## 先试哪一种？

| | 云端服务 | 自部署完整版 |
| --- | --- | --- |
| 开始 | [邮箱注册](https://pingoo.c2v2.com/register)，用邮件中的初始密码登录 | 自己运行应用和 PostgreSQL，使用初始化的管理员账号 |
| 网站与分析 | 默认免费版 3 个网站、每月 15 次 AI 分析，含每日简报，具体以[在线套餐](https://pingoo.c2v2.com/#pricing)为准 | 网站数和每月 AI 次数不限，服务器、模型和邮件费用自理 |
| 谁保管数据 | 信任云端运营方后再上传服务账号密钥 | 统计和密钥保存在自己的实例，备份与访问控制由管理员负责 |
| 维护 | 云端负责升级、邮件和模型配置 | 默认关闭公开注册，自行配置域名、邮件和可选模型 |

## 上传密钥前可以先体验

1. [进入只读演示](https://pingoo.c2v2.com/demo)，选择流量下降、搜索优化或广告收益场景。示例问答由模拟网站的统计计算，不会调用模型。还可以看[示例早报](web/static/learn/mail.jpg)和[周报](web/static/learn/weekly.jpg)。
2. [练习一次导入](https://pingoo.c2v2.com/tour)。勾选几个网站，检查匹配结果，整个过程在浏览器内模拟。
3. 登录后打开「开始设置」，按[图文教程](docs/google-setup.md)为专用 Google 服务账号授予所选网站的读取权限，上传 JSON、测试连接、导入网站。无需提供 Google 密码。

| 你想知道 | 在 Pingoo 里看哪里 |
| --- | --- |
| 昨天哪个站流量掉了？ | 概览 → 异常提醒 → [单页变化](web/static/learn/traffic.jpg)，对照入口和来源 |
| 哪些词差一点就能排到前面？ | 网站详情 → [搜索表现](web/static/learn/search.jpg)，核对曝光、点击和落地页 |
| 浏览量增加，收入为什么变少了？ | GA4 有广告数据时，查看[每千次浏览收入和页面收益](web/static/learn/ads.jpg) |
| 这周先改什么？ | [洞察](web/static/learn/insight.jpg) → 诊断 → 待办，周报回顾执行情况 |

## 自部署快速开始

准备 Git、OpenSSL 和带 Compose 插件的 Docker。新手可从[完整安装教程](docs/self-hosting.md)开始。已有实例请先看[升级说明](docs/upgrade.md)，保留原配置和数据卷。

~~~sh
git clone https://github.com/TwoThreeWang/pingoo.git
cd pingoo
sh scripts/init-selfhosted.sh
docker compose -f docker-compose.selfhosted.yml up -d --build
docker compose -f docker-compose.selfhosted.yml ps
curl -fsS http://127.0.0.1:5004/healthz
~~~

- 初始化脚本询问管理员邮箱，为新安装生成独立的管理员密码、数据库密码和应用密钥，已有 `.env` 会直接退出。也可[手动配置](docs/self-hosting.md#manual)。
- 返回 `ok` 后打开 [本机登录页](http://127.0.0.1:5004/login)。用 `.env` 中的 `ADMIN_EMAIL` 和 `ADMIN_PASSWORD` 首次登录，在「设置 → 账号」修改密码。**安全备份 `.env`，尤其要保留 `APP_SECRET`。**
- 默认仅本机可访问。在远程服务器安装时，可在自己的电脑运行 `ssh -N -L 5004:127.0.0.1:5004 用户名@服务器地址`，保持窗口打开，再访问上述地址。长期对外使用请配 [HTTPS](docs/reverse-proxy.md)。
- 进入「管理后台」设置站点地址、时区、[邮件](docs/smtp.md)和 [AI 模型](docs/ai-models.md)。只看统计可直接在个人设置连接 Google。

想在自己的实例体验演示？在项目目录运行以下命令，随后用隐私窗口访问 [本机演示](http://127.0.0.1:5004/demo)。这会在当前数据库创建独立的共享演示账号和六个模拟网站。

~~~sh
docker compose -f docker-compose.selfhosted.yml exec -T pingoo /pingoo demo
~~~

## 文档

- **使用** · [帮助中心](https://pingoo.c2v2.com/help) · [Google 授权与导入](docs/google-setup.md) · [功能与运行参数](docs/reference.md)
- **部署** · [安装与已有数据库](docs/self-hosting.md) · [域名和反向代理](docs/reverse-proxy.md) · [发信](docs/smtp.md) · [接入模型](docs/ai-models.md)
- **维护** · [备份与恢复](docs/backup-restore.md) · [升级、回退与镜像](docs/upgrade.md) · [故障排查](docs/troubleshooting.md)
- **开发** · [源码结构、测试与发布](docs/development.md) · [更新日志](internal/web/changelog.go) · [提交问题](https://github.com/TwoThreeWang/pingoo/issues)

Go 1.26、PostgreSQL 16、Go 模板与 htmx。模板和静态文件随程序编译，无需单独构建前端。当前按单应用实例运行。

## 数据与许可

Pingoo 通过服务账号读取已授权的资源，密钥在数据库中加密保存。使用外部模型时会将站点、路径、标题和搜索词替换为编号，并发送分析所需的统计证据。请根据自己的数据要求选择服务商，避免在提问和反馈里粘贴密钥或个人信息。

代码采用 [MIT](LICENSE) 许可。教程中引用的 Google Codelabs 图片遵循 [CC BY 4.0，详见来源说明](docs/google-setup.md#credits)。
