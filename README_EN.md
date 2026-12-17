# quick2api

**A Go gateway that turns your own Amazon Quick accounts into OpenAI Chat Completions / Responses and Anthropic Messages compatible APIs.** Claude Code, Codex and OpenAI-compatible clients work by changing the base URL; tool calls use a native channel, a multi-account pool schedules itself, and a web console is built in.

[![Release](https://img.shields.io/github/v/release/Jinxuans/AWS-Quick2API?sort=semver)](https://github.com/Jinxuans/AWS-Quick2API/releases)
[![License: MIT](https://img.shields.io/github/license/Jinxuans/AWS-Quick2API)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/Jinxuans/AWS-Quick2API)](go.mod)
![Platforms](https://img.shields.io/badge/platform-linux%20%7C%20macOS%20%7C%20windows%20%7C%20docker-blue)

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/overview-dark.png">
    <img src="docs/screenshots/overview-light.png" alt="quick2api console overview: pool status bar, quota, 24-hour traffic and recent requests" width="860">
  </picture>
</p>

> [!IMPORTANT]
> **Disclaimer**
>
> - This is an **unofficial** third-party open-source project. It has no affiliation, authorization or endorsement from Amazon, AWS or Amazon Quick; product names are used only to say what it is compatible with.
> - You must hold your own Amazon Quick accounts legitimately and follow the AWS terms of service and applicable laws. Restrictions, suspensions or charges on an account are your own responsibility.
> - This project does **not provide, sell or distribute** any account or credential.
> - Provided "as is" under the MIT license, without warranty of any kind.

[中文](README.md) · [Docs index (Chinese)](docs/README.md) · [Releases](https://github.com/Jinxuans/AWS-Quick2API/releases)

## Why quick2api

- **Tool calls just work.** Many gateways parse tags out of model text, and a stray format loses the call. quick2api forwards Quick's structured `tool_call` frames and returns tool names exactly as the client declared them. The skill that holds the client's tools is preloaded every turn, so the first tool call in a fresh session succeeds. Parallel tool calls from one model step come back together, so Claude Code can run them concurrently.
- **Long conversations are not replayed.** A matching history reuses the cloud session and only the new turn is sent. `/v1/responses` supports `previous_response_id`. When the history diverges at a user message, the gateway branches from that message instead of re-importing the whole conversation (a re-import of a long one takes one to several minutes and rewrites the prompt cache).
- **The account pool schedules itself.** New conversations are weighted by remaining session quota × remaining monthly quota × free connections. Rate-limited or exhausted accounts cool down automatically, and when nothing is available the gateway answers `429` with `Retry-After`. Tokens are refreshed ahead of time, each account can have its own egress proxy, and accounts can be added or removed with a hot reload.
- **A key for every person or client.** Each inference key can limit models, expiry, daily requests, total tokens, concurrency, requests per minute and source IPs. Two metering modes (`upstream` / `local`), a 31-day usage CSV per key, Prometheus metrics, and a recipe for connecting as a new-api channel.
- **Every request is traceable.** One JSONL log per conversation records routing, session reuse path, usage and latency. Optionally the conversation text and images are recorded and searchable in the console, and the request drawer shows which account served a request and how long each stage took.
- **Updates without downtime.** One-click update from GitHub Releases with `SHA256SUMS` verification. On Linux / macOS the new process takes over from the old one, requests are not rejected, and the process ID stays the same.
- **One file to run.** Static binaries for 6 platforms (Linux / macOS / Windows × amd64 / arm64) and Docker images for `linux/amd64` and `linux/arm64`. The console is compiled in; the first start needs no config file, and the admin password and API key are generated for you.
- **A console included.** Pool status bar, first-run guide, an API Key page with ready-made Claude Code / Codex snippets, a request drawer, online config editing, light / dark theme, Chinese / English UI, usable on a phone.
- **Conservative defaults.** Listens on loopback only; `/v1/*` is never open without a key; placeholder keys refuse to start.

## Works with

| Client | Protocol and address | Notes |
| :--- | :--- | :--- |
| Claude Code | Anthropic Messages: `http://127.0.0.1:18082` (`/v1/messages`) | Config in [Quick start](#quick-start) |
| Codex CLI | OpenAI Responses: `http://127.0.0.1:18082/v1` (`/v1/responses`) | Supports `previous_response_id`; config in [Quick start](#quick-start) |
| Cherry Studio, OpenAI SDKs, etc. | OpenAI Chat Completions: `http://127.0.0.1:18082/v1` | Enter the base URL and key in the client |
| new-api, One API and similar gateways | Channel type OpenAI Compatible | See [gateways](docs/billing-and-gateways.md#接入-new-api-等聚合网关) (Chinese) |

The console's API Key page also generates ready-made snippets for Claude Code, Codex CLI, OpenAI-compatible clients and CC Switch. Model IDs are three tiers: `quick-fast`, `quick-balanced`, `quick-smart`; reasoning effort is set with `reasoning_effort` or a model-name suffix, see [models](docs/models.md#支持的模型与推理控制) (Chinese).

## Screenshots

<table>
  <tr>
    <td width="50%"><img src="docs/screenshots/accounts.png" alt="Accounts: status bar, filters, quota meters and bulk actions"><br><sub><b>Accounts</b>: the status bar is segmented by real counts and filters the list; quota, cooldown countdowns and bulk actions are in the table.</sub></td>
    <td width="50%"><img src="docs/screenshots/keys.png" alt="API Key page: per-key limits, usage and client snippets"><br><sub><b>API keys</b>: one key per client, each with its own model, quota and IP limits, plus ready-made client config.</sub></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/screenshots/requests.png" alt="Requests: list and request detail drawer"><br><sub><b>Requests</b>: upstream and local token counts side by side; open a row for the processing steps, or search conversation text.</sub></td>
    <td width="50%"><img src="docs/screenshots/login-en.png" alt="English login page of the console"><br><sub><b>Chinese / English</b>: a language switch on the login page and in the sidebar, plus light and dark themes.</sub></td>
  </tr>
</table>

<p align="center"><img src="docs/screenshots/accounts-mobile.png" alt="Accounts page on a phone" width="280"><br><sub>On narrow screens the sidebar folds into a menu, so the pool and requests are readable on a phone.</sub></p>

## Quick start

You need one or more Amazon Quick accounts **that you hold yourself**; the project provides none. The first start needs no config file.

**Option A: Docker Compose**

```bash
git clone https://github.com/Jinxuans/AWS-Quick2API.git && cd AWS-Quick2API
mkdir -p data && sudo chown -R 10001:10001 data   # Linux: give the data dir to the container user; skip chown on macOS / Windows
docker compose up -d
docker compose logs | grep -E 'generated (random admin password|API key) ->'
```

The image is `ghcr.io/jinxuans/aws-quick2api:latest`, all data lives in `./data` on the host, and the port is published to host loopback `127.0.0.1:18082` only. Upgrade with `docker compose pull && docker compose up -d`.

**Option B: prebuilt binary**

Download the archive for your platform from [Releases](https://github.com/Jinxuans/AWS-Quick2API/releases) (`.tar.gz` for Linux / macOS, `.zip` for Windows; check it against `SHA256SUMS`). No Go toolchain needed:

```bash
# Linux amd64 example; <version> looks like v1.2.3, use the matching file name on other platforms
curl -LO https://github.com/Jinxuans/AWS-Quick2API/releases/download/<version>/quick2api_<version>_linux_amd64.tar.gz
tar xzf quick2api_<version>_linux_amd64.tar.gz && cd quick2api_<version>_linux_amd64
./quick2api            # Windows: .\quick2api.exe; to change settings, cp config.example.yaml config.yaml and add -config config.yaml
```

**Admin password and API key.** Both are generated on first start and **printed to stderr only** (terminal, `journalctl -u quick2api` or `docker compose logs`). The admin user name is fixed as `root`; the password is on the `generated random admin password -> …` line and is not saved to disk. To fix it, set `QUICK2API_ADMIN_PASSWORD`. The inference key starts with `sk-q2a-` and is also written to `data/api_key.txt`, which later starts reuse (with Docker the file belongs to the container user, so use `sudo cat`).

**Add the first account.** Open `http://127.0.0.1:18082/admin/`, sign in as `root`, go to **Accounts** → **Add account** → "OAuth login" → **Log in a new account**, sign in on the `quick.aws.com` page that opens and click **Allow** on the AWS authorization page. If the browser is not on the gateway's machine (for example a remote VPS), paste the `localhost` address the browser stops at back into the console. Other methods (CLI login, JSON import, Windows desktop import) are described in [accounts](docs/accounts.md) (Chinese).

> Keep only gateway-dedicated accounts in the pool: the gateway turns off an account's built-in skills and periodically cleans its Agent Files and memories. Do not put an account you use day to day in the pool; see [fixed behavior](docs/configuration.md#固定行为) (Chinese).

**Send a request**

```bash
export API_KEY="$(cat data/api_key.txt)"
curl http://127.0.0.1:18082/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"quick-fast","messages":[{"role":"user","content":"Hello!"}]}'
```

**Claude Code** (`~/.claude/settings.json`):

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:18082",
    "ANTHROPIC_AUTH_TOKEN": "<the key in data/api_key.txt>",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "quick-balanced",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "quick-smart",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "quick-fast"
  }
}
```

**Codex** (`~/.codex/config.toml`; before launching run `export QUICK2API_API_KEY="$(cat data/api_key.txt)"`):

```toml
model_provider = "quick2api"
model = "quick-smart"

[model_providers.quick2api]
name = "Quick2API"
base_url = "http://127.0.0.1:18082/v1"
wire_api = "responses"
env_key = "QUICK2API_API_KEY"
```

## Documentation

The detailed documentation is in Chinese; the [docs index](docs/README.md) lists every page:

- [Configuration](docs/configuration.md): `config.yaml`, fixed behavior, reverse proxy, request logs, environment variables
- [Accounts](docs/accounts.md): login methods, hot reload, `doctor` / `smoke` / `calibrate`
- [Console guide](docs/console.md): pages, first-run guide, API Key page, theme and language
- [Deployment and updates](docs/deployment.md): build from source, one-click and seamless update, systemd / Nginx / Docker
- [Client usage and HTTP reference](docs/api.md), [billing, gateways and metrics](docs/billing-and-gateways.md), [features and models](docs/models.md)

## FAQ

**An account got cooled down. What now?** A transient rate limit (`rate_limited`) backs off exponentially from 1 to 15 minutes; an exhausted quota (`usage_blocked`) queries `profile/usage` and sets a cooldown from the session or monthly quota. Cooldown state is stored in the account file and survives restarts. The Accounts page shows a live countdown and can clear a cooldown by hand. When every account is unavailable, requests get `429` with `Retry-After`.

**Where are the logs?** Request logs are in `data/logs/`, one JSONL per conversation, metadata only by default. The console's Requests and Logs pages show them. Conversation text is not recorded unless you enable `request_log_content`; see [request log](docs/configuration.md#请求日志).

**How do I update?** Click "one-click update" in the Version and updates card on the console's Settings page; with Docker run `docker compose pull && docker compose up -d`. See [updating from the console](docs/deployment.md#在控制台更新) and [seamless update](docs/deployment.md#无缝更新).

**How many concurrent requests?** Each account holds at most 5 Quick connections, and requests queue when all are busy (a `429` after 60 seconds). The global cap `max_concurrent_turns` defaults to 200, and each key can also set its own concurrency and requests per minute. More accounts, more concurrency.

**Where does my data go?** The gateway talks to the Amazon Quick / AWS sign-in endpoints that belong to your accounts, to GitHub (only when you check for or apply an update in the console), and to the alert webhook if you set one. "Probe egress IP" calls `api.ipify.org`. There is no code that reports usage to the project author; metrics stay in local memory and the data directory, and conversation text is not recorded by default and only written to local files when enabled.

**Can the pool contain my everyday account?** Not recommended. The gateway turns off the account's built-in skills, deletes its Agent Files and resets its memory, which you will also see in the Quick web and desktop apps.

## Security notes

- **Placeholder keys refuse to start.** A value containing `replace`, `change-me`, `your-key` and similar in `api_keys` / `admin_api_keys` is a startup error; keys shorter than 16 characters get a weak-key warning.
- **`/v1` auth throttling.** 20 missing or wrong keys from one client IP within 5 minutes earns a `429` and a 5-minute lock. Behind a reverse proxy, add the proxy to `trusted_proxies`; see [reverse proxy and client IP](docs/configuration.md#反向代理与客户端-ip).
- **Trimmed `/healthz`.** Anonymous remote callers only get `{"status","service"}`; version and account counts go to direct loopback callers, console sessions and admin keys.
- **Loopback by default.** `listen_addrs` defaults to `127.0.0.1:18082` and Compose publishes to host loopback only. Put Nginx or another reverse proxy in front for public use; see [production deployment](docs/deployment.md#生产环境部署指南).
- **Console login.** 8 wrong passwords from one IP lock it for 5 minutes; inference keys cannot call `/admin/*`.
- **Credential files.** `config.yaml` and `data/` hold tokens and keys: keep them `0600` (directory `0700`) and out of public repositories. With conversation recording on, text is written to disk verbatim.

## License

[MIT License](LICENSE). Based on [anon0v0/quick2api](https://github.com/anon0v0/quick2api) (MIT); the cloud-session transport is ported from [hnewcity/QuickWay](https://github.com/hnewcity/QuickWay) (MIT). See [NOTICE](NOTICE).
