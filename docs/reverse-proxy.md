# 用域名和 HTTPS 访问

[安装](self-hosting.md) · [排错](troubleshooting.md)

以下示例假设域名为 `pingoo.example.com`，代理直接在宿主机运行，应用通过 `127.0.0.1:5004` 提供服务。请使用独立域名的根路径，页面上的链接从 `/` 开始。

1. 让域名的 A 记录指向服务器公网 IPv4。只有 IPv6 已能到达这台机器时才添加 AAAA。按需在云防火墙和主机防火墙放行 80、443，保留管理连接。无需向公网开放 5004、5432。
2. 确认 `.env` 里 `BIND_ADDRESS=127.0.0.1`，在服务器执行 `curl -fsS http://127.0.0.1:5004/healthz`，应返回 `ok`。
3. 二选一配置代理。若代理在另一个容器，容器内的 127.0.0.1 指向它自己。将代理和应用加入同一受控 Docker 网络，使用 `pingoo:5004` 作为上游。

## Caddy

按 [Caddy 反向代理指南](https://caddyserver.com/docs/quick-starts/reverse-proxy)安装 Caddy。在 Caddyfile 中添加以下站点。DNS 和端口可达时 Caddy 会自动申请证书。

~~~caddyfile
pingoo.example.com {
    reverse_proxy 127.0.0.1:5004
}
~~~

使用系统服务时，先运行 `sudo caddy validate --config /etc/caddy/Caddyfile`，通过后执行 `sudo systemctl reload caddy`。

## Nginx

以下配置适合已经有证书且 Nginx 为最外层代理的服务器。先准备证书和续签方案，把示例域名、证书路径替换为实际值。在现有的 `http` 配置中添加站点。

~~~nginx
server {
    listen 80;
    server_name pingoo.example.com;
    return 301 https://pingoo.example.com$request_uri;
}
server {
    listen 443 ssl;
    server_name pingoo.example.com;
    ssl_certificate /etc/letsencrypt/live/pingoo.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/pingoo.example.com/privkey.pem;
    location / {
        proxy_pass http://127.0.0.1:5004;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_buffering off;
        proxy_read_timeout 300s;
    }
}
~~~

运行 `sudo nginx -t`，确认通过后执行 `sudo systemctl reload nginx`。不要让 CDN 缓存登录、设置、报告和 htmx 响应。

## 配置访客 IP 和公开地址

- 在未设置代理信任时，登录后打开「设置 → 账号」检查当前会话来源地址。直接使用宿主机代理和 Docker 端口转发时，应用可能看到 Docker 网桥网关地址。确认该地址只代表可信代理后，在 `.env` 的 `TRUSTED_PROXIES` 填入直接相连的代理 IP，多个用逗号分隔。不要信任整个互联网或不相关的容器。否则登录限流和发信限额会失准。
- 普通直连代理留空 `REAL_IP_HEADER`。只有源站限制为指定 CDN、且中间代理能保证请求头真实时才设置，例如 `CF-Connecting-IP`。多层代理还需单独配置各层信任关系。
- 应用配置更改后运行 `docker compose -f docker-compose.selfhosted.yml up -d pingoo`。从外网访问 `https://pingoo.example.com/healthz` 后，通过 HTTPS 登录，在「管理后台 → 设置」将站点地址改为 `https://pingoo.example.com`，不带路径。改完后请使用 HTTPS 登录。
- 重新登录，核对已登录设备的来源地址。发一封测试邮件，确认其中的链接以自己的域名开头。
