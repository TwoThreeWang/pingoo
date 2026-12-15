# Pingoo

A daily briefing for people running multiple websites. Connect Google Analytics 4, Google Search Console, or both. Inspect traffic drops, landing pages, search opportunities and ad revenue in one place. Charts, rule-based alerts and daily email work without a language model.

[简体中文](README.md) · [Hosted service](https://pingoo.c2v2.com/) · [Read-only demo](https://pingoo.c2v2.com/demo) · [Practice importing sites](https://pingoo.c2v2.com/tour)

![Sample multi-site dashboard](web/static/learn/overview.jpg)

The interface and detailed guides are in Chinese. The demo uses six simulated websites. Its example answers use the sample metrics and its email preview sends no messages.

## Hosted or self-hosted?

- **Hosted** · [Register by email](https://pingoo.c2v2.com/register) and sign in with the initial password sent to you. The free plan includes a daily email digest. See [current plans](https://pingoo.c2v2.com/#pricing) for site limits and monthly AI allowances.
- **Self-hosted** · Run one app instance with PostgreSQL 16. You manage your data, backups, SMTP and optional OpenAI-compatible provider. Pingoo imposes no monthly AI task or site count limit in this mode. Provider charges and data retention still apply. Public registration is disabled by default.

## Start a fresh installation

Install Git, OpenSSL and Docker with the Compose plugin. On a remote host use an SSH tunnel or an HTTPS reverse proxy. Keep the existing configuration and database volume when [upgrading](docs/upgrade.md).

~~~sh
git clone https://github.com/TwoThreeWang/pingoo.git
cd pingoo
sh scripts/init-selfhosted.sh
docker compose -f docker-compose.selfhosted.yml up -d --build
docker compose -f docker-compose.selfhosted.yml ps
curl -fsS http://127.0.0.1:5004/healthz
~~~

Enter your administrator email at the prompt. The script creates a private `.env` and refuses to overwrite an existing file. For manual setup copy [.env.selfhosted.example](.env.selfhosted.example) to `.env`, set `ADMIN_EMAIL` and use separate `openssl rand -hex 32` outputs for `ADMIN_PASSWORD`, `APP_SECRET` and `DB_PASSWORD`.

When health returns `ok`, open [local login](http://127.0.0.1:5004/login) and use the initial credentials in `.env`. Change the password in account settings. Back up the database **and the original APP_SECRET**. Losing it prevents decryption of stored credentials. For the sample account, run `docker compose -f docker-compose.selfhosted.yml exec -T pingoo /pingoo demo` and open [the demo](http://127.0.0.1:5004/demo) in a private window.

## Connect your own sites

1. Create a dedicated Google Cloud service account with no project roles. Enable Analytics Admin and Analytics Data for GA4, Search Console API for search data, or all three.
2. Grant its email Viewer access to individual GA4 properties and Restricted access to selected Search Console properties. Keep the downloaded JSON private.
3. In [local setup](http://127.0.0.1:5004/setup), upload the key, check permissions, then import selected GA4 properties. For Search Console alone, add a site manually and select its search property. See the [illustrated walkthrough](docs/google-setup.md).
4. Set the public URL and timezone in the admin panel. Configure SMTP for password recovery and digests. If you enable an external model, it receives scoped statistics with identifiers replaced by placeholders.

[Installation](docs/self-hosting.md) · [HTTPS](docs/reverse-proxy.md) · [SMTP](docs/smtp.md) · [AI](docs/ai-models.md) · [Backup and restore](docs/backup-restore.md) · [Troubleshooting](docs/troubleshooting.md) · [Development](docs/development.md)

[MIT license](LICENSE). Google Codelabs screenshots are covered by [CC BY 4.0](docs/google-setup.md#credits).
