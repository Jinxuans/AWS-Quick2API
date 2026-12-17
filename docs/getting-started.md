# 快速开始（完整版）

Docker Compose、预编译二进制、凭证位置、添加第一个账号、第一个请求与 Claude Code / Codex 接入的完整步骤。　[← 返回 README](../README.md) · [文档索引](README.md)


需要一个或多个**你自己持有**的 Amazon Quick 账号（项目不提供账号）。第一次启动不需要写任何配置文件。

## 方式 A：Docker Compose

```bash
git clone https://github.com/Jinxuans/AWS-Quick2API.git && cd AWS-Quick2API
mkdir -p data && sudo chown -R 10001:10001 data   # Linux：把数据目录交给容器内用户；macOS / Windows 可省略 chown
docker compose up -d
docker compose logs | grep -E 'generated (random admin password|API key) ->'
```

`compose.yaml` 使用镜像 `ghcr.io/jinxuans/aws-quick2api:latest`，所有数据都在宿主机的 `./data`，端口只发布到宿主机回环 `127.0.0.1:18082`。升级用 `docker compose pull && docker compose up -d`；HTTPS 与反向代理见[生产环境部署指南](deployment.md#生产环境部署指南)。

## 方式 B：预编译二进制

到 [Releases](https://github.com/Jinxuans/AWS-Quick2API/releases) 下载对应平台的压缩包，不需要安装 Go：

| 系统 | 架构 | 文件 |
| :--- | :--- | :--- |
| Linux | amd64 / arm64 | `quick2api_<版本>_linux_<架构>.tar.gz` |
| macOS | amd64（Intel）/ arm64（Apple 芯片） | `quick2api_<版本>_darwin_<架构>.tar.gz` |
| Windows | amd64 / arm64 | `quick2api_<版本>_windows_<架构>.zip` |

压缩包里有程序本身、`config.example.yaml`、`accounts.example.json`、`README.md`、`LICENSE` 和 `NOTICE`。`SHA256SUMS` 是所有压缩包的校验和，下载后可以用 `sha256sum -c SHA256SUMS` 核对。

```bash
# Linux amd64 示例；<版本> 形如 v1.2.3，其他平台换成上表的文件名
curl -LO https://github.com/Jinxuans/AWS-Quick2API/releases/download/<版本>/quick2api_<版本>_linux_amd64.tar.gz
tar xzf quick2api_<版本>_linux_amd64.tar.gz && cd quick2api_<版本>_linux_amd64
./quick2api            # Windows：.\quick2api.exe
```

没有 `config.yaml` 时程序只用默认值与环境变量，并在工作目录下创建数据目录 `data/`（账号、自动生成的 Key、会话状态和请求日志都在其中）。要改监听地址等设置时，复制示例配置再启动：

```bash
cp config.example.yaml config.yaml    # 按需编辑；api_keys 保持空数组即可自动生成 Key
./quick2api -config config.yaml
```

## 找到管理密码与 API Key

首次启动会生成两个凭证，**只打印到标准错误 `stderr`**（终端、`journalctl -u quick2api` 或 `docker compose logs`），不会进入控制台的日志缓冲区：

| 凭证 | 在哪里找 |
| :--- | :--- |
| 管理员密码（用户名固定为 `root`） | stderr 里的 `generated random admin password -> …`。它不会落盘，没有设置时每次启动都会重新生成；想固定，就设置环境变量 `QUICK2API_ADMIN_PASSWORD`（Compose 里取消 `compose.yaml` 中对应行的注释）或 `config.yaml` 的 `admin_password`。 |
| 推理 API Key（`sk-q2a-` 开头） | stderr 里的 `generated API key -> …`，同时写入 `data/api_key.txt`（`0600`），之后每次启动复用，随时可以 `cat data/api_key.txt`（Docker 方式下该文件属于容器用户，用 `sudo cat`）。 |

只有 `api_keys` 为空（环境变量 `QUICK2API_API_KEYS` 与 `config.yaml` 都没设置）时才会自动生成；`/v1/*` 永远不会在没有 Key 的情况下对外开放。自己指定 Key 时不要保留示例里的占位符：`api_keys` / `admin_api_keys` 里含 `replace`、`change-me` 等字样的值会让启动直接报错；短于 16 个字符的 Key 只给出弱 Key 警告。

## 添加第一个账号

1. 打开 `http://127.0.0.1:18082/admin/`，用户名 `root`，密码见上。
2. 进入 **账号池**，点 **「添加账号」**，选「OAuth 登录」，再点 **「登录新账号」**；在打开的 `quick.aws.com` 页面登录，并在 AWS 授权页点 **「允许」**。账号写入 `data/accounts/`，并立即拉取配额。
3. 浏览器不在网关所在的机器上（例如远程 VPS）时，把浏览器停住的 `localhost` 地址粘贴回控制台，共两步；细节和其他接入方式（命令行登录、JSON 导入）见[账号接入与多账号池管理](accounts.md#账号接入与多账号池管理)。

> 池里只放网关专用的账号：网关会关掉账号的内置技能、定期清理它的 Agent Files 与记忆，见[固定行为](configuration.md#固定行为)。

## 发一个请求试试

```bash
export API_KEY="$(cat data/api_key.txt)"   # Docker 方式下该文件属于容器用户（UID 10001），用 sudo cat
curl http://127.0.0.1:18082/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"quick-fast","messages":[{"role":"user","content":"Hello!"}]}'
```

OpenAI Python SDK 等示例见[客户端调用示例](api.md#客户端调用示例)。

## 接入 Claude Code 与 Codex

**Claude Code**（`~/.claude/settings.json` 或环境变量）：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:18082",
    "ANTHROPIC_AUTH_TOKEN": "<data/api_key.txt 里的 Key>",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "quick-balanced",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "quick-smart",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "quick-fast"
  }
}
```

Claude Code 的默认模型名（`claude-*-sonnet-*` 等）也会按家族映射到 `balanced` / `smart` / `fast`，不配置模型别名也能用。

**Codex**（`~/.codex/config.toml`）：

```toml
model_provider = "quick2api"
model = "quick-smart"

[model_providers.quick2api]
name = "Quick2API"
base_url = "http://127.0.0.1:18082/v1"
wire_api = "responses"
env_key = "QUICK2API_API_KEY"
```

启动 Codex 前设置环境变量：`export QUICK2API_API_KEY="$(cat data/api_key.txt)"`（配置了 `api_keys` 时用其中的值）。两类客户端的兼容处理见[客户端兼容说明](api.md#客户端兼容说明)。

## 启动后的地址

- OpenAI 兼容 API：`http://127.0.0.1:18082/v1`
- Web 管理控制台：`http://127.0.0.1:18082/admin/`（用户名 `root`）
- 健康检查：`http://127.0.0.1:18082/healthz`（匿名的远程调用者只得到精简输出，见[「HTTP 接口速查」](api.md#http-接口速查)）
