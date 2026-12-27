# SearXNG 部署包（P2-02）

给私有 Agent 工具提供搜索后端：SearXNG（JSON API）+ Caddy（Bearer 鉴权网关）。
Agent 侧客户端在 `internal/search`，支持 `off / local / vps` 三种模式、8 秒超时、重试 1 次、熔断 5 分钟、Top8 去重截断。

两种装法，二选一：

- **Docker 版**（下文「部署」）：SearXNG + Valkey（limiter 限流）+ Caddy，机器有 Docker 时用。
- **原生版**（下文「原生安装」）：无 Docker 的小 VPS（2 核 2GB / 50GB 足够）用，venv + gunicorn + systemd，
  省掉 Valkey、关 limiter，靠 Caddy Bearer 鉴权或 SSH 隧道保护。

## 两种部署形态

| 形态 | 场景 | Agent 配置 |
|---|---|---|
| local | SearXNG 跑在本机/家庭服务器，Agent 经回环或隧道访问 | `search.mode=local`，默认 `http://127.0.0.1:8888` |
| vps | SearXNG 跑在 VPS，Agent 远程访问 | `search.mode=vps`，`vps_url=https://你的域名`，API key 走环境变量/设置页（不落明文日志） |

## 部署（VPS 或本机相同）

```bash
cd deploy/searxng
cp .env.example .env
# 生成两个随机密钥填入 .env
openssl rand -hex 32   # -> SEARXNG_SECRET
openssl rand -hex 32   # -> SEARCH_API_TOKEN
chmod 600 .env
docker compose up -d
docker compose ps
```

验证（应返回 JSON 结果；无 token 应 401；访问 `/` 应 404）：

```bash
TOKEN=$(grep SEARCH_API_TOKEN .env | cut -d= -f2)
curl -s -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8888/search?q=searxng&format=json" | head -c 500
curl -s -o /dev/null -w '%{http_code}\n' "http://127.0.0.1:8888/search?q=x&format=json"  # 401
```

## 原生安装（无 Docker，2c2g VPS）

适用 Ubuntu 22.04/24.04（Debian 同理）。全程在 VPS 上以 sudo 执行；
SearXNG 只绑 `127.0.0.1:8080`，Caddy 只绑 `127.0.0.1:8888`，公网一个端口都不开，
Agent 经 SSH 隧道访问（或给 Caddy 绑域名走 HTTPS，见文末）。

### 内存预算（2GB 总量）

| 组件 | 常驻约 |
|---|---|
| SearXNG（gunicorn 2 worker） | 300–500MB（systemd `MemoryMax=700M` 封顶） |
| Caddy 单二进制 | 20–40MB |
| 系统 + sshd 等 | 200–300MB |
| 合计 | < 1.2GB，余量充足；磁盘 venv+源码约 1GB |

### 1. 系统依赖与专用用户

```bash
sudo apt update
sudo apt install -y git python3 python3-venv python3-dev build-essential \
  libxslt-dev zlib1g-dev libffi-dev libssl-dev curl
sudo useradd --system --home-dir /opt/searxng --shell /usr/sbin/nologin searxng
sudo mkdir -p /opt/searxng /etc/searxng
sudo chown searxng:searxng /opt/searxng
```

### 2. venv 安装 SearXNG

```bash
sudo -u searxng git clone https://github.com/searxng/searxng.git /opt/searxng/src
sudo -u searxng python3 -m venv /opt/searxng/venv
sudo -u searxng /opt/searxng/venv/bin/pip install -U pip setuptools wheel \
  pyyaml msgspec typing-extensions pybind11 gunicorn
sudo -u searxng /opt/searxng/venv/bin/pip install --use-pep517 --no-build-isolation -e /opt/searxng/src
```

### 3. settings.yml（开 JSON、关 limiter、省 Valkey）

把本目录 `settings-native.yml` 拷到 VPS 的 `/etc/searxng/settings.yml`，要点：
`search.formats` 只留 `json`（Agent 客户端必需，HTML 关闭）；
`server.limiter: false` 且无 redis 段（没有 Valkey 也不报错）；
`secret_key` 换成随机值：

```bash
sudo cp settings-native.yml /etc/searxng/settings.yml
sudo sed -i "s/CHANGE_ME_openssl_rand_hex_32/$(openssl rand -hex 32)/" /etc/searxng/settings.yml
sudo chown root:searxng /etc/searxng/settings.yml
sudo chmod 640 /etc/searxng/settings.yml
```

注意：关 limiter 后没有速率/机器人防护，**唯一的门是 Caddy 的 Bearer token 或 SSH 隧道**，
所以 8080/8888 绝不能绑公网（下面的配置都只绑回环）。

### 4. gunicorn + systemd

```bash
sudo tee /etc/systemd/system/searxng.service > /dev/null <<'EOF'
[Unit]
Description=SearXNG (private-agent search backend)
After=network-online.target
Wants=network-online.target

[Service]
User=searxng
Group=searxng
WorkingDirectory=/opt/searxng/src
Environment=SEARXNG_SETTINGS_PATH=/etc/searxng/settings.yml
ExecStart=/opt/searxng/venv/bin/gunicorn -w 2 --threads 2 \
  -b 127.0.0.1:8080 --timeout 30 --max-requests 500 --max-requests-jitter 50 \
  searx.webapp:app
Restart=on-failure
RestartSec=5
MemoryMax=700M
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload
sudo systemctl enable --now searxng
systemctl status searxng --no-pager
```

### 5. Caddy 单二进制 Bearer 鉴权

```bash
# 按架构下载官方静态二进制（amd64 示例；arm64 换 arm64）
curl -fsSL -o /tmp/caddy.tar.gz \
  "https://github.com/caddyserver/caddy/releases/latest/download/caddy_linux_amd64.tar.gz" \
  || echo "latest 直链不可用时到 caddyserver.com/download 手动下对应版本"
sudo tar -xzf /tmp/caddy.tar.gz -C /usr/local/bin caddy
sudo cp Caddyfile-native /etc/searxng/Caddyfile
# token 只放 EnvironmentFile（600），不进 Caddyfile/日志
echo "SEARCH_API_TOKEN=$(openssl rand -hex 32)" | sudo tee /etc/searxng/caddy.env > /dev/null
sudo chmod 600 /etc/searxng/caddy.env
sudo tee /etc/systemd/system/searxng-caddy.service > /dev/null <<'EOF'
[Unit]
Description=Caddy auth gate for SearXNG
After=network-online.target searxng.service
Wants=network-online.target

[Service]
User=searxng
Group=searxng
EnvironmentFile=/etc/searxng/caddy.env
ExecStart=/usr/local/bin/caddy run --config /etc/searxng/Caddyfile --adapter caddyfile
Restart=on-failure
RestartSec=5
MemoryMax=128M
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload
sudo systemctl enable --now searxng-caddy
```

> 不想装 Caddy 也可以只用 SSH 隧道直连 8080（见下），但那样没有 Bearer 层：
> 隧道本身靠 SSH 密钥保护，本机回环端口则对本机所有进程开放。推荐保留 Caddy。

### 6. 验证（VPS 本机）

```bash
TOKEN=$(sudo grep SEARCH_API_TOKEN /etc/searxng/caddy.env | cut -d= -f2)
# 带 token：应返回 JSON 结果
curl -s -H "Authorization: Bearer $TOKEN" \
  "http://127.0.0.1:8888/search?q=searxng&format=json" | head -c 500; echo
# 无 token：401；访问 /：404
curl -s -o /dev/null -w '%{http_code}\n' "http://127.0.0.1:8888/search?q=x&format=json"
curl -s -o /dev/null -w '%{http_code}\n' "http://127.0.0.1:8888/"
# 两个端口都只在回环监听；看内存
ss -tlnp | grep -E '8080|8888'
free -h
```

### 7. Agent 侧连接（二选一）

**SSH 隧道（推荐，零公网暴露）**：在跑 Agent 的机器上开隧道后按 local 配置：

```bash
ssh -N -L 8888:127.0.0.1:8888 user@你的VPS
```

```toml
[search]
mode = "local"
local_url = "http://127.0.0.1:8888"
api_key_env = "SEARXNG_API_KEY"   # 值 = VPS 上 /etc/searxng/caddy.env 的 SEARCH_API_TOKEN
```

**公网 HTTPS**：域名指向 VPS 时，把 `/etc/searxng/Caddyfile` 的 `:8888` 改成域名、
删 `bind 127.0.0.1` 与 `auto_https off`，防火墙只开 80/443，Agent 用
`mode="vps"` + `vps_url="https://域名"`。不要把 8888 明文 HTTP 开到公网。

### 更新与回滚（原生版）

```bash
# 更新 SearXNG
sudo -u searxng git -C /opt/searxng/src pull
sudo -u searxng /opt/searxng/venv/bin/pip install --use-pep517 --no-build-isolation -e /opt/searxng/src
sudo systemctl restart searxng
# 改 token：改 /etc/searxng/caddy.env 后 systemctl restart searxng-caddy，Agent 侧环境变量同步改

# 完全回滚/卸载（Agent 侧先 search.mode="off" 重启）
sudo systemctl disable --now searxng searxng-caddy
sudo rm /etc/systemd/system/searxng.service /etc/systemd/system/searxng-caddy.service
sudo systemctl daemon-reload
sudo rm -rf /opt/searxng /etc/searxng /usr/local/bin/caddy
sudo userdel searxng
```

## 安全边界（默认即安全）

- **SearXNG 本身不暴露端口**，只有 Caddy 能访问它；Caddy 只代理 `/search`，其余路径 404。
- **Bearer 鉴权**：没有 `SEARCH_API_TOKEN` 的请求一律 401。token 只放 `.env`（600）和 Agent 的密钥存储，禁止写进仓库/日志/UI 明文。
- **默认只绑 127.0.0.1:8888**。远程访问请走 SSH 隧道 / Cloudflare Tunnel / Tailscale，不要直接把 8888 发布到公网明文 HTTP（token 会明文传输；Agent 客户端也拒绝非回环的 `http://` vps 地址）。
- **限额**：Docker 版 limiter 开启（Valkey 支撑），容器内存上限 searxng 512MB / valkey 128MB / caddy 128MB，`cap_drop: ALL` + `no-new-privileges`；原生版关 limiter 省 Valkey，systemd `MemoryMax` 封顶（searxng 700M / caddy 128M），保护靠 Bearer token + 回环绑定。
- **JSON-only**：`settings.yml` 只启用 `json` 格式，HTML 界面关闭，这是一个纯 API 实例。
- 镜像默认 `:latest`，首次拉取后建议按 compose 文件注释 pin 到 digest。

## 公网 HTTPS（可选）

有域名指向 VPS 时：把 `Caddyfile` 的 `:8888` 改成你的域名、删掉 `auto_https off`，
compose 里 caddy 端口改 `"80:80"` + `"443:443"`，Caddy 自动签发证书。
此时 Agent 用 `search.mode=vps` + `https://域名`。防火墙只开 80/443，不要开 8888/8080。

## Agent 侧对接

- local：`search.mode=local`（可不填地址，默认 `http://127.0.0.1:8888`；若经隧道换了端口，填实际地址），token 作为 API key 传入客户端。
- vps：`search.mode=vps`，地址填 `https://域名`（或隧道回环地址），token 同上。
- 故障行为：后端挂掉时客户端 8 秒超时、重试 1 次、连续失败 3 次熔断 5 分钟，搜索节点结构化报错，不堵任务队列；回滚 = `search.mode=off` + Docker 版 `docker compose down` / 原生版 `systemctl disable --now searxng searxng-caddy`。

## 常见问题

- **返回 403/空结果**：部分引擎对 VPS IP 有验证码/风控。在 `settings.yml`（原生版 `/etc/searxng/settings.yml`）里禁用被墙引擎（文件里有示例）；Docker 版不要关 limiter 硬扛，原生版 limiter 本就关着，靠 token/隧道保护。
- **401**：token 不一致，检查 `.env`（原生版 `/etc/searxng/caddy.env`）与 Agent 侧配置；改 token 后重启 caddy（Docker 版 `docker compose up -d`，原生版 `systemctl restart searxng-caddy`）。
- **客户端报 search_bad_response**：`settings.yml` 的 `formats` 没启用 json，或地址填到了非根路径。
- **本地模式也要 token 吗**：要。回环端口也可能被本机其他进程/网页探测，鉴权不分内外。

## 未验证说明

本部署包在开发机上未实际拉起验证（无 Docker 环境，也未在真 VPS 上跑原生版）；
compose/settings/Caddyfile 与原生版步骤按上游文档编写，首次部署请按上面验证命令确认 JSON 返回与 401/404 行为。
