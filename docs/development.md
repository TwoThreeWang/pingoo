# 本地开发与发布

[返回 README](../README.md) · [功能与运行参数](reference.md) · [部署](self-hosting.md)

## 运行

安装 Go 1.26、Make 和 PostgreSQL 16。创建专用开发数据库，复制 [.env.example](../.env.example) 到项目根目录 `.env`，配置连接、管理员邮箱、初始密码和至少 32 字符的随机 `APP_SECRET`。本地建议设置 `LISTEN_ADDR=127.0.0.1:5004`、`SELF_HOSTED=true`，需要调试邮件时再设置 `MAIL_DRYRUN=true` 并保护含邮件正文的本地日志。已有配置请保留。

~~~sh
make run
~~~

启动自动迁移。另一个终端执行 `make demo` 可写入模拟网站。访问 [首页](http://127.0.0.1:5004/)、[演示入口](http://127.0.0.1:5004/demo)、[图文向导](http://127.0.0.1:5004/guide)。界面资源使用 Go embed，改动后需重启编译。

| 命令 | 用途 |
| --- | --- |
| `make build` | 输出 `bin/pingoo` |
| `make migrate` | 连接配置的库、迁移并确保管理员存在 |
| `make test` | go vet 和不依赖 PostgreSQL 的测试，部分测试需要本机回环网络 |
| `make test-db` | 使用本地配置启用 PostgreSQL 集成测试 |
| `PINGOO_TEST_DATABASE_URL=... go test -count=1 ./...` | 显式指定测试数据库，避免将真实密码写进共享命令历史 |

测试在临时 schema 中建表并清理。只使用有建 schema 权限的独立测试库，不要指向生产库。排查单个用例时可运行 `PINGOO_TEST_DB=1 go test -count=1 -run TestSetupSingleSourceAndSyncRedirect ./internal/web`。

## 目录

~~~text
cmd/pingoo          入口和命令（serve、migrate、demo、compact）
internal/config     环境配置
internal/db         PostgreSQL 和嵌入式迁移
internal/store      用户、网站、套餐、模型、报告、会话
internal/google     Analytics Data、Admin 和 Search Console API
internal/syncer     每日同步与历史回填
internal/metrics    统计与对比
internal/signals    异常与优化机会
internal/llm        模型请求与工具调用
internal/agent      洞察、诊断、报告、问答
internal/scheduler  同步、简报和维护任务
internal/pow        浏览器人机校验
internal/mail       SMTP 和 MX 检查
internal/web        路由、处理函数和模板数据
web/                页面模板、脚本、样式和教程图片
~~~

## 发布检查

1. 在 [changelog.go](../internal/web/changelog.go) 最前面新增版本、日期与用户可见变化。页脚和设置页读取第一条。大改版、新功能、修复分别递增主、次、补丁版本。
2. 运行 `make test`、`make test-db` 和 `make build`。检查手机和桌面端的首页、演示、导入、授权和同步流程。确认部署示例中没有真实密钥。
3. [Compose 检查](../.github/workflows/compose.yml) 在拉取请求和主分支推送时用临时数据库验证首次启动、示例账号、备份与恢复。首次使用前在 GitHub 仓库启用 Actions。
4. 由维护者在确认的提交上创建形如 `vX.Y.Z` 的标签并发布 GitHub Release。标签必须与最新更新日志一致。[发布工作流](../.github/workflows/release.yml) 会再次执行 Compose 检查，然后用 Buildx 交叉构建并推送 `ghcr.io/仓库所有者小写/pingoo:vX.Y.Z`。仅提交代码或创建标签不会触发发布。
5. 确认仓库允许工作流写入 Packages，首次公开分发前在包设置中检查可见性。验证匿名拉取和两个架构的清单后，再通知用户可用的精确标签。不要覆盖已发布版本。

相关文档见 [GitHub 容器发布](https://docs.github.com/en/actions/tutorials/publish-packages/publish-docker-images) 和 [Docker 多平台构建](https://docs.docker.com/build/ci/github-actions/multi-platform/)。
