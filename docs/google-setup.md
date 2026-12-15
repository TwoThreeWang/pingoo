# 第一次连接 Google

[公开图文向导](https://pingoo.c2v2.com/guide) · [无密钥练习](https://pingoo.c2v2.com/tour) · [返回 README](../README.md)

云端用户先[注册](https://pingoo.c2v2.com/register)，用邮件里的初始密码登录，再点「开始设置」。自部署用户在自己的实例操作。向导只在当前浏览器记录所选数据源和步骤。换电脑后可从目录跳到对应步骤。

## 1. 我需要哪些权限？

| 你想看 | 需要提前准备 | 向导选项 |
| --- | --- | --- |
| 访客、页面、入口和来源 | 已收集数据的 GA4 媒体资源，能添加查看者 | 仅 Google Analytics 4 |
| 搜索词、排名、点击与曝光 | 已验证的 Search Console 网站，能添加用户 | 仅 Search Console |
| 两类都要 | 以上两项 | 两个都有 |

都没用过？先[为网站配置 GA4](https://support.google.com/analytics/answer/14183469?hl=zh-Hans) 或[验证 Search Console 网站](https://support.google.com/webmasters/answer/9008080?hl=zh-Hans)。Pingoo 只能读取 Google 已收集的数据。无法管理权限时请对应资源的管理员协助。

## 2. 在 Google Cloud 建项目

打开[项目选择器](https://console.cloud.google.com/)，选择「新建项目 / New Project」，名称可填 `pingoo`。已有专用项目可以复用。

![右上角 New Project](../web/static/learn/project2.png)

创建后在顶部切换到这个项目。后续所有 API 和服务账号都需要在同一项目下操作。

![检查当前项目](../web/static/learn/project1.png)

## 3. 启用需要的 API

进入「API 和服务 → 库」，逐个打开下表中所需的链接。检查项目，再点「启用 / Enable」。已启用时通常会显示「管理 / Manage」。

![Google Cloud 的 API 和服务入口](../web/static/learn/enable.png)

| 来源 | 需要启用的接口 |
| --- | --- |
| GA4 | [Analytics Admin API](https://console.cloud.google.com/apis/library/analyticsadmin.googleapis.com) 用于列出媒体资源，[Analytics Data API](https://console.cloud.google.com/apis/library/analyticsdata.googleapis.com) 用于读取报表 |
| Search Console | [Search Console API](https://console.cloud.google.com/apis/library/searchconsole.googleapis.com) 用于读取搜索表现 |

## 4. 创建服务账号

打开[服务账号](https://console.cloud.google.com/iam-admin/serviceaccounts)，点「创建服务账号」，名称填 `pingoo`，点「创建并继续」。图中项目、名称与邮箱都是公开示例。

![填写服务账号名称](../web/static/learn/create.png)

跳过两处可选授权，**不给服务账号任何项目角色**。点「完成」，复制 Email 列中以 `iam.gserviceaccount.com` 结尾的邮箱。接下来用它向你的网站申请读取权限。

![在列表中复制服务账号邮箱](../web/static/learn/skip.png)

## 5. 下载服务账号 JSON

点进这个服务账号，选「密钥 / Keys → 添加密钥 → 创建新密钥 → JSON → 创建」。下载文件后妥善保管。组织策略禁止创建时请联系管理员，参阅 [Google 密钥管理说明](https://docs.cloud.google.com/iam/docs/keys-create-delete?hl=zh-cn)。

![选择 JSON 类型](../web/static/learn/key.png)

## 6. 授权 GA4（只用搜索时跳过）

打开 [Google Analytics](https://analytics.google.com/)，先选对目标媒体资源。

~~~text
左下角「管理 / Admin」
  → 媒体资源访问权限管理 / Property access management
    → 右上角 ＋ → 添加用户 / Add users
      → 粘贴服务账号邮箱 → 查看者 / Viewer → 取消邮件通知 → 添加
~~~

按媒体资源逐个授权即可。在账号层级添加会扩大可见范围。详见 [Google Analytics 用户管理](https://support.google.com/analytics/answer/9305788?hl=zh-Hans)。

## 7. 授权 Search Console（只用 GA4 时跳过）

打开 [Search Console](https://search.google.com/search-console)，左上角选择网站。

~~~text
设置 / Settings → 用户和权限 / Users and permissions
  → 添加用户 / Add user → 同一个服务账号邮箱
    → 受限 / Restricted → 添加
~~~

没有添加按钮请找[资源所有者](https://support.google.com/webmasters/answer/7687615?hl=zh-Hans)。网域资源一般显示为 `sc-domain:example.com`，网址前缀资源形如 `https://www.example.com/blog/`。核对协议、子域名和目录，选择与你要分析的页面范围一致的资源。

## 8. 上传与测试

回到 Pingoo 向导「保存并测试」，选文件或粘贴完整 JSON，点「保存」。只有你信任的实例才能接收此文件。以下界面来自本地测试环境，账号、授权结果和同步数据均为模拟。

![首次上传服务账号密钥](../web/static/learn/upload.png)

向导保存成功后会自动测试，也可点「测试连接」。GA4 检查可见数量和第一个媒体资源的报表读取权限，Search Console 检查可见网站。零个资源时回到授权步骤核对邮箱。若提示 API disabled，回到第 3 步核对项目。

![逐项核对权限结果](../web/static/learn/check.png)

## 9. 添加网站

有 GA4 时点「导入网站」，只勾选需要的网站。逐行核对自动匹配，有偏差就手动改选。只用 GA4 时可以不连接搜索资源。

![导入时核对媒体资源和搜索资源](../web/static/learn/import.png)

只有 Search Console 时点「手动添加」，填写名称和域名，选择时区，如果显示 GA 媒体资源则留空，选中或填写上面授权的搜索资源，然后保存。

![仅使用 Search Console 时手动添加网站](../web/static/learn/manual.png)

## 10. 等待首次同步

导入后会在后台同步。打开「设置 → 同步」核对每个网站的成功日期，搜索数据通常滞后几天。先看近 7 天，点开一条机会或异常，核对对应页面和日期。没有数据时先看[故障排查](troubleshooting.md)。

![查看各来源最后同步日期](../web/static/learn/sync.png)

## 如何更换或撤销密钥？

每个 Pingoo 用户使用一份服务账号配置，更换会影响该账号下所有网站。正常轮换时先创建新密钥，在「设置 → 连接」替换并验证，确认同步正常后在 Google Cloud 删除旧密钥。怀疑泄露时先在 Google Cloud 停用泄露的密钥，核查访问记录。停止使用时还可在 GA4 和 Search Console 移除对应邮箱。请勿将 JSON 发给客服或提交到代码仓库。

<a id="credits"></a>

## 截图来源

Google Cloud 控制台图片原样引用自 Google Codelabs 的 [Code Review Automation](https://codelabs.developers.google.com/genai-for-dev-code-review)、[Search for and select Google APIs](https://codelabs.developers.google.com/search-for-and-select-google-apis) 和 [Build apps for Google Chat](https://codelabs.developers.google.com/codelabs/chat-apps-gemini)，遵循 [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)。菜单位置可能随版本和语言变化。GA4 和 Search Console 授权部分采用中英文菜单路径示意。
