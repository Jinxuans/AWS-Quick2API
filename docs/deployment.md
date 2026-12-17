# 编译、发布与部署

从源码编译、发布与更新（含无缝更新）、systemd / Nginx + Let's Encrypt / Docker 的生产环境部署。　[← 返回 README](../README.md) · [文档索引](README.md)

## 编译、发布与更新

预编译版本的下载与启动见[快速开始](../README.md#快速开始)。本节说明从源码编译、发布新版本，以及在控制台更新程序。

### 环境要求

- Go `1.27` 及以上（编译需要 Go 工具链；GOTOOLCHAIN=auto 会在首次编译时自动下载所需版本；编译产物为纯静态单文件，运行时无需任何依赖）。

### 从源码编译

```bash
git clone https://github.com/Jinxuans/AWS-Quick2API.git
cd AWS-Quick2API

# 运行单元测试
go test -count=1 ./...

# 编译当前平台二进制
go build -trimpath -ldflags="-s -w" -o quick2api ./cmd/quick2api
```

**交叉编译 Linux amd64 静态二进制**（适用于在 Windows / macOS 上打包后上传至 Linux 服务器）：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o quick2api-linux-amd64 ./cmd/quick2api
```

查看当前程序的版本：

```bash
./quick2api -version
# quick2api v1.2.3 (commit 0123456789ab, go1.27.5 linux/amd64)
```

Release 里的程序会带上标签和提交；自己编译的显示 `dev` 和当前提交（工作区有未提交改动时带 `+dirty`）。要给自己编译的程序写上版本，用链接参数注入：

```bash
go build -trimpath -ldflags="-s -w -X quick2api/internal/buildinfo.Version=v1.2.3 -X quick2api/internal/buildinfo.Commit=$(git rev-parse HEAD)" -o quick2api ./cmd/quick2api
```

同样的版本也会出现在启动日志的第一行和 `quick2api doctor` 的 `runtime.version` 里。

### 发布新版本（维护者）

给要发布的提交打一个 `v` 开头的标签并推送，GitHub Actions 会先跑测试，通过后编译六个平台（Linux / macOS / Windows × amd64 / arm64），生成校验和，并把它们挂到同名的 Release 上（说明文字由 GitHub 按提交自动生成）：

```bash
git tag v1.0.0
git push origin v1.0.0
```

- 标签格式是 `v1.2.3`；带后缀的如 `v1.2.3-rc1` 会作为预发布版本，不会成为“最新版本”。
- 每次推送到 `main` 和每个 Pull Request 都会跑 `.github/workflows/ci.yml`：格式、编译、`go vet` 和全部测试。
- 想重新生成某个已有版本的文件，在 Actions 页面手动运行 `release`，填入那个标签。

### 在控制台更新

控制台「设置」页顶部的「版本与更新」卡片显示当前版本和 GitHub 上最新的稳定版（`v1.2.3` 形式的 Release；草稿和预发布版本不会被当作更新），并提供「检查更新」和「一键更新」两个按钮。

- **检查更新**不需要任何开关，同一次查询结果缓存 2 分钟，按钮最多每 10 秒强制重查一次。GitHub 匿名访问每个 IP 每小时只有 60 次，够用。服务器访问 GitHub 要走代理时，用 `proxy_url`。
- 发布仓库是私有的（或改了名、删除了）时 GitHub 匿名查不到，卡片显示「看不到仓库」，没法在线检查和一键更新，只能手动替换程序。
- **一键更新**在程序文件所在目录对运行用户可写时可用（见下面宝塔一节）；官方 Docker 镜像里程序文件不可写，升级用拉取新镜像。
- **只用管理员登录**：两个接口都只接受控制台的登录会话，API Key 一律返回 `403`。

点「一键更新」后依次发生：

1. 从该仓库自己的 Release 下载当前平台的压缩包和 `SHA256SUMS`，核对哈希；
2. 只取压缩包里 `quick2api_<版本>_<系统>_<架构>/quick2api`（Windows 是 `.exe`）这一个路径的文件，写成程序旁边的 `quick2api.new`；
3. 运行 `quick2api.new -version`，必须报出要安装的那个版本才继续（防止注入路径写错的程序混进来）；
4. 把当前程序改名为 `quick2api.prev`，再把新程序改名为 `quick2api`，两步都是改名，出错会自动恢复旧程序；
5. 开着无缝更新（Linux / macOS 默认）时交给新版本接管，不拒绝请求，见[「无缝更新」](#无缝更新)；否则新的 `/v1/*` 请求先返回 `503 server_restarting`（带 `Retry-After`），已经在处理的请求最多等 60 秒，然后保存会话状态、关闭监听并重启。确认框按实际方式提示。

重启不会改变进程号：Linux 和 macOS 用原地替换进程映像的方式启动新程序，所以宝塔、systemd、supervisor、Docker 都看不到进程变化，容器不会重启；Windows 会另起新进程再退出旧进程。空闲的云端会话按数据目录里的会话状态文件接回，只有重启那一刻还没结束的请求会断开。控制台的登录会话保存在数据目录的 `admin_sessions.json`，更新和重启后不用重新登录；页面会等新版本报出版本号后自动刷新。

旧版本保留为 `quick2api.prev`（Windows 是 `quick2api.prev.exe`），新版本有问题时停掉服务，把它改名回 `quick2api` 即可。每次更新只保留上一个版本。

**宝塔「Go 项目 / Go 网站」**：

- 运行用户对程序所在目录必须可写（要在同一目录里新建、改名文件），目录属于 `root` 而服务以 `www` 运行时，一键更新会提示“没法替换程序文件”，这时用 `chown` 把目录交给运行用户，或者继续手动替换。
- 项目的启动命令要指向程序文件本身（如 `/www/wwwroot/quick2api/quick2api`），不要指向每次更新都变化的路径。
- 更新后面板里的进程号不变，不需要在面板里点重启。

**限制**：

- 新程序能通过 `-version` 自检，但自检过了、真正启动时才出错（比如配置不兼容）时，不会自动回滚：Linux 上它会继续崩溃，需要手动把 `quick2api.prev` 改名回来。启动本身失败（文件无法执行）会自动换回旧版本。
- 仓库固定为 `Jinxuans/AWS-Quick2API`。用自己的 fork 或镜像时，只能通过环境变量 `QUICK2API_UPDATE_REPO`（`owner/name`）和 `QUICK2API_UPDATE_API_URL` 设置，不能在控制台里改：谁能发布 Release，谁就能在所有部署上运行代码，所以这个来源不放进可以在网页上编辑的配置。
- Release 里的 `SHA256SUMS` 与程序来自同一个地方，只能防下载损坏，防不了仓库或账号被盗。需要更强保证时不要点一键更新，手动下载并核对。

### 无缝更新

在 Linux 和 macOS 上，更新默认是新旧版本交接（`seamless_update: true`）：新版本先起来并接管监听端口，旧版本只把已经在流式输出的请求跑完，更新期间不拒绝新连接，新连接只在端口队列里等新版本接手的那几毫秒（交接那一瞬间已经连到旧进程的少数连接，请求照常由旧进程处理，响应带 `Connection: close`，客户端的下一个请求走新进程）。设为 `false`（或环境变量 `QUICK2API_SEAMLESS_UPDATE=false`）则回到单进程方式：更新时新请求先收到 `503 server_restarting`，已经在处理的请求最多等 60 秒，再换进程。改动后需重启进程。

- **只支持 Linux 和 macOS**。Windows 上这个设置被忽略，启动日志写一行 `seamless_update is not supported on windows; an update restarts the process`，更新走上面的单进程方式。
- **`ps` 里有两个 `quick2api` 进程**：你启动的进程（保持原来的进程号，宝塔、systemd、supervisor、Docker 看到的就是它）是主进程，只持有监听端口、转发信号、协调更新，不处理请求，也不占数据目录；它启动的工作进程才是原来的网关，持有数据目录的锁并处理请求。更新交接期间还会有第三个：还在跑请求的旧工作进程。
- **触发方式**：控制台一键更新装好新文件后自动交接；手动替换程序文件的话，给**主进程**发 `SIGUSR2`（`kill -USR2 <主进程号>`）。新工作进程在加载配置、检查 TLS 证书之后才请求接管，启动失败时旧版本继续服务，日志里写明原因；已经接管后才失败的，主进程把 `quick2api.prev` 换回来再起。同一时间只能有一次交接，旧工作进程还没跑完时再触发会报错 `a handoff is already running`。
- **信号**：`SIGTERM`、`SIGINT`、`SIGHUP` 发给主进程，由它转给工作进程，行为和没开时一样（`SIGTERM` 先排空请求再退出）；旧工作进程在交接期间收到 `SIGTERM` 会立刻取消它还在跑的请求。主进程在更新成功且程序文件换了之后，会原地换成新版本，进程号不变，主进程和工作进程之后是同一个版本。
- **要完整重启的改动**：`listen_addrs`（监听端口由主进程持有，工作进程找不到新地址会直接退出）、`tls_cert_file`、`tls_key_file`、证书内容、`data_dir`。无缝更新交接的是进程，不是这些设置：改了它们要停掉主进程再启动。
- **不会带过去的东西**：
  - 旧工作进程在交接期间记下的冷却和失败计数（它的请求还在使用账号，但新工作进程已经读了交接那一刻的账号文件，之后旧进程的账号文件不再写入）；
  - 交接期间旧进程对虚拟提示缓存的更新（新进程用交接那一刻写下的 `prompt_cache.bin`，这期间旧进程服务的对话下一轮可能按缓存写入计）；
  - 在旧工作进程上等工具结果的会话：旧进程退出时会删掉它们，客户端带着工具结果再来时，新工作进程按历史重新导入（和没开无缝更新时的重启一样，会写一次缓存）。工具结果请求一般由新工作进程处理；交接那一瞬间正好落在旧进程连接上的，由旧进程同样按历史重新导入。
- **交接期间每个账号的连接数**：旧进程还没关的连接，和它为交接后才到的请求新开的连接，都占着账号 5 条的名额，新工作进程把它们当作已占用；旧进程退出后名额释放。旧进程看不到新工作进程的连接，两边恰好同时用掉某个账号最后一个名额时，Quick 拒绝其中一次连接，网关像遇到其他连接上限一样换一个账号。
- 旧工作进程最多再等 30 分钟：超时后取消仍在跑的请求，客户端收到和重启时一样的 `server_restarting` 错误。


## 生产环境部署指南

推荐架构：**`quick2api` 仅监听本机回环 `127.0.0.1:18082` + `systemd` 守护进程 + `Nginx` TLS 反向代理**。

### 1. 准备目录与文件权限

```bash
sudo mkdir -p /opt/quick2api
sudo cp quick2api-linux-amd64 /opt/quick2api/quick2api
sudo chmod 0755 /opt/quick2api/quick2api

# 放置 config.yaml 并建立数据目录 data/（账号与自动生成的 API Key 都在其中，之后通过控制台登录或导入添加账号）
sudo cp config.example.yaml /opt/quick2api/config.yaml
sudo install -d -m 0700 /opt/quick2api/data

# 使用独立环境文件存放管理密码，避免明文写入 systemd unit 或 config.yaml
cat <<'EOF' | sudo tee /opt/quick2api/quick2api.env >/dev/null
QUICK2API_ADMIN_PASSWORD=请替换为高强度随机密码
EOF

# 严格收紧凭证文件权限
sudo chown -R root:root /opt/quick2api/{config.yaml,data,quick2api.env}
sudo chmod 0600 /opt/quick2api/{config.yaml,quick2api.env}
```

### 2. 配置 `systemd` 服务

创建 `/etc/systemd/system/quick2api.service`：

```ini
[Unit]
Description=quick2api OpenAI-compatible gateway for Amazon Quick
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/quick2api
EnvironmentFile=/opt/quick2api/quick2api.env
ExecStart=/opt/quick2api/quick2api -config /opt/quick2api/config.yaml
ExecReload=/bin/kill -HUP $MAINPID
Restart=always
RestartSec=3
LimitNOFILE=65535
# SIGTERM 后网关会等待处理中的请求，最长 60 秒。
# systemd 必须在这之后才发 SIGKILL，所以超时要比宽限期长。
TimeoutStopSec=90

[Install]
WantedBy=multi-user.target
```

启用并启动服务：

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now quick2api
sudo systemctl status quick2api

# 验证本机健康检查
curl -fsS http://127.0.0.1:18082/healthz
```

`config.example.yaml` 里的 `api_keys` 是空数组：首次启动会生成 `sk-q2a-` 开头的随机 Key，写入 `/opt/quick2api/data/api_key.txt`（`0600`），也只打印一次到服务日志（`journalctl -u quick2api`）。把这个 Key 交给客户端即可；自己指定 Key 时不要保留占位符，含 `replace`、`change-me` 等字样的值会让启动失败。

### 3. 配置 Nginx + Let's Encrypt HTTPS 反向代理

创建 `/etc/nginx/sites-available/quick.example.com`（将域名替换为你的实际域名）：

```nginx
server {
    listen 80;
    listen [::]:80;
    server_name quick.example.com;

    location /.well-known/acme-challenge/ {
        root /var/www/html;
    }

    location / {
        return 301 https://$host$request_uri;
    }
}

server {
    listen 443 ssl http2;
    listen [::]:443 ssl http2;
    server_name quick.example.com;

    ssl_certificate     /etc/letsencrypt/live/quick.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/quick.example.com/privkey.pem;
    ssl_protocols       TLSv1.2 TLSv1.3;

    # 允许上传较大的多模态图片请求（网关的请求体上限是 64 MB）
    client_max_body_size 64m;

    # 通用代理头（确保后端识别 HTTPS 以自动下发 Secure Cookie）
    # 客户端地址取 X-Forwarded-For 最右侧不受信的跳，这里两行都要保留；
    # 只设 X-Real-IP、不转发 X-Forwarded-For 时把 client_ip_header 设为 X-Real-IP。
    proxy_http_version 1.1;
    proxy_set_header Host              $host;
    proxy_set_header X-Real-IP         $remote_addr;
    proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;

    # /v1/ 聊天补全接口：关闭缓冲以保证 SSE 流式输出零延迟
    location /v1/ {
        proxy_pass http://127.0.0.1:18082;
        proxy_buffering off;
        proxy_cache off;
        # 不小于 1800 秒：max 强度的请求最长 30 分钟，非流式请求在结束前没有输出
        proxy_read_timeout 1800s;
        proxy_send_timeout 1800s;
        chunked_transfer_encoding on;
    }

    # 管理面板与健康检查
    location / {
        proxy_pass http://127.0.0.1:18082;
        proxy_read_timeout 120s;
    }
}
```

启用站点并签发证书：

```bash
sudo ln -s /etc/nginx/sites-available/quick.example.com /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx

# 若尚未签发证书，可使用 certbot 签发（推荐 ECDSA）：
sudo certbot certonly --webroot -w /var/www/html -d quick.example.com --key-type ecdsa
sudo systemctl reload nginx
```

> **反向代理注意点**：
> 1. `/v1/` 路由必须配置 `proxy_buffering off;` 和足够长的 `proxy_read_timeout`（不小于 `1800s`，`max` 强度的请求最长 30 分钟），否则深度思考（`thinking` / `max`）长耗时流式响应容易被代理提前掐断或整块缓冲。
> 2. 务必透传 `X-Forwarded-Proto $scheme`，`quick2api` 在检测到本机反代透传 HTTPS 时会自动为管理员会话 Cookie 启用 `Secure` 标记。

**不用 Nginx 的内置 HTTPS**：没有反向代理时，直接在 `config.yaml` 里设置证书和私钥，所有监听地址都会用 HTTPS（最低 TLS 1.2），控制台与 `/v1/*` 都走加密连接，管理员会话 Cookie 自动带 `Secure`：

```yaml
tls_cert_file: /etc/letsencrypt/live/quick.example.com/fullchain.pem
tls_key_file:  /etc/letsencrypt/live/quick.example.com/privkey.pem
```

只设置其中一个会拒绝启动。证书由 certbot 续期后需要重启进程（证书在启动时读入）；`listen_addrs` 仍建议只监听本机回环，或按需监听内网地址。

> **反向代理与 CSRF**：控制台的写请求会核对 `Origin` 是否等于 `Host`，或等于可信代理传来的 `X-Forwarded-Host`。Nginx 请保留 `proxy_set_header Host $host;`；如果面板或隧道改写了 Host，要么补上这个头，要么把代理地址加入 `trusted_proxies`。代理不在 `trusted_proxies` 里时，它传来的 `client_ip_header`、`X-Forwarded-*` 一律不采信（登录限流会把所有客户端当成同一 IP）。

### 4. Docker 部署（可选）

仓库根目录的 `Dockerfile` 构建一个非 root 运行的静态镜像（`linux/amd64` / `linux/arm64`），`compose.yaml` 给出可直接启动的配置；推送 `v` 开头的版本标签后，`.github/workflows/docker.yml` 会把镜像发布到 `ghcr.io/<仓库>`。最短步骤见[快速开始](../README.md#快速开始)的方式 A，这里补充配置文件、账号文件与反向代理的细节。

```bash
# 宿主机 ./data 即容器的 /data：config.yaml、accounts/、logs/ 和状态文件都直接放在这里
mkdir -p data
# Linux 上把目录交给容器内的用户（UID/GID 10001），否则程序无法写入
sudo chown -R 10001:10001 data

# 可选：放入配置文件与账号文件；不放则使用默认值与环境变量。
# config.example.yaml 的 api_keys 是空数组，首次启动会自动生成 Key 到 data/api_key.txt
cp config.example.yaml data/config.yaml
mkdir -p data/accounts && cp accounts.example.json data/accounts/my-account.json

export QUICK2API_ADMIN_PASSWORD='请替换为高强度管理密码'
docker compose up -d

# 健康检查
curl -fsS http://127.0.0.1:18082/healthz
```

- 镜像内固定 `QUICK2API_LISTEN=0.0.0.0:18082`（默认只监听容器回环，映射端口也访问不到）和 `QUICK2API_DATA_DIR=/data`（数据目录就是挂载点，`config.yaml` 与 `accounts/`、`logs/` 同级）。这两项由环境变量覆盖，控制台里不能改。镜像里的程序文件对运行用户不可写，控制台的一键更新不可用；升级用 `docker compose pull && docker compose up -d`。
- **Nginx 在宿主机上时**：容器看到的直连对端是 compose 网络（`<项目名>_default`，不是 docker 的 `bridge`）的**网关**，不是回环。只把这一个地址加入可信代理，而不是整个子网——子网里任何别的容器都能自己写一跳、自选地址。`compose.yaml` 给默认网络固定了 `192.168.250.0/24`、网关 `192.168.250.1`，并设置 `QUICK2API_TRUSTED_PROXIES=127.0.0.1/32,192.168.250.1/32`；自己改了子网时这三处一起改（`docker network inspect` 可查已占用的网段），否则 HTTPS 反代后的 Secure Cookie 不会启用、登录限流会把所有客户端当成同一个 IP。旧配置里写 `172.17.0.0/16` 的做法信任整个默认网桥，不要再用。
- `compose.yaml` 只把端口发布到宿主机回环 `127.0.0.1:18082`，对外仍按上面的 Nginx + Let's Encrypt 配置提供 HTTPS；`/v1/` 的 `proxy_buffering off` 与长超时同样适用。需要局域网直连时把端口改为 `18082:18082`：这时信任网关只在宿主机 nginx 是唯一经它访问容器的东西时成立——Docker Desktop、rootless Docker 用 userland proxy 转发发布端口，所有局域网客户端都会以网关地址出现，也就能用 `X-Forwarded-For` 自选地址；Linux 上 rootful docker 会保留每个客户端自己的地址。
- 首次启动生成的管理密码与 API Key 只打印到 stderr，用 `docker compose logs -f` 查看。备份只需复制宿主机的 `./data`。
