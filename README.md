# onchat

链接即进的网页群聊：管理员建房间、发链接，访客点开就能聊，消息存 SQLite。
Go 标准库 + gorilla/websocket + 纯 Go SQLite，前端原生 JS，编译出来是单个二进制，无外部依赖，拷贝到任意机器即可运行。

## 快速运行

```bash
go build -o onchat .
./onchat -help # 查看总帮助；各子命令用 ./onchat serve -help、./onchat admin -help
./onchat serve   # 终端 1：聊天服务，访客走这个端口（默认 127.0.0.1:8080）
./onchat admin   # 终端 2：管理后台 http://127.0.0.1:8081/admin ，不用登录
```

两条命令在同一个目录下运行。端口被占用时换一个：`serve -listen 127.0.0.1:8090`、`admin -port 8091`。
`admin` 依赖正在运行的 `serve`（消息经它实时广播），Ctrl-C 关掉后后台端口随之消失。

### 升级命令行

Release 二进制内置版本号后，可直接自更新：

```bash
./onchat update -check   # 只检查最新版本
./onchat update          # 下载当前平台二进制，校验 SHA256 后替换自身
./onchat update -version v0.2.2 -force
./onchat version
```

更新会从 GitHub Releases 下载 `onchat_checksums.txt` 和对应平台资产，校验通过后才替换当前可执行文件；正在运行的 `serve` / `admin` 需重启后才会使用新版本。开发构建的版本号显示为 `dev`。

### 运行时参数

所有网络地址、域名、公网 IP、HTTPS 开关、证书路径、附件存储与限流选项均通过启动参数或环境变量在运行时传入，代码本身不绑定任何主机信息：

| 参数 | 默认值 | 环境变量 | 说明 |
| --- | --- | --- | --- |
| `serve -listen` | `127.0.0.1:8080` | `LISTEN_ADDR` | 访客服务监听地址 |
| `serve -base-path` | 空（根路径） | `BASE_PATH` | 可选，反向代理子路径前缀，例如 `/on-chat` |
| `serve -https` | `false` | `HTTPS` | 是否启用 HTTPS（未指定证书或 CA 时自动生成内存自签名证书） |
| `serve -tls-cert` | 无 | `TLS_CERT` | 可选，服务端 PEM 证书文件路径（需与 `-tls-key` 同时使用，支持热重载） |
| `serve -tls-key` | 无 | `TLS_KEY` | 可选，服务端 PEM 私钥文件路径（需与 `-tls-cert` 同时使用） |
| `serve -tls-ca-cert` | 无 | `TLS_CA_CERT` | 可选，用户自定义 CA 证书路径（与 `-tls-ca-key` 配合，动态为域名/IP 签发服务端证书） |
| `serve -tls-ca-key` | 无 | `TLS_CA_KEY` | 可选，用户自定义 CA 私钥路径（需与 `-tls-ca-cert` 同时使用） |
| `serve -tls-hosts` | 无 | `TLS_HOSTS` | 可选，自签名或 CA 签名证书额外写入 SAN 的域名/IP 列表（逗号分隔） |
| `serve -hsts` | `false` | `HSTS` | 可选，启用 HTTPS 时下发 HSTS 响应头（建议仅在使用受信任证书时开启） |
| `serve -http-redirect` | 无 | `HTTP_REDIRECT_ADDR` | 可选，启用 HTTPS 时监听 HTTP 并自动重定向到 HTTPS（如 `:80`） |
| `serve -domain` | 无 | `DOMAIN` | 可选，对外访问域名（与 `-public-ip`、`-public-url` 三选一） |
| `serve -public-ip` | 无 | `PUBLIC_IP` | 可选，对外访问公网 IP（与 `-domain`、`-public-url` 三选一） |
| `serve -public-url` | 按监听地址推断 | `PUBLIC_URL` | 可选，完整访客链接前缀（与 `-domain`、`-public-ip` 三选一） |
| `serve -attachments-dir` | `<db目录>/attachments` | `ATTACHMENTS_DIR` | 可选，附件文件存储目录（方便挂到独立数据盘） |
| `serve -max-upload-mb` | `0`（不限制） | `MAX_UPLOAD_MB` | 可选，单个附件大小上限（MB），`0` 表示不限制 |
| `serve -orphan-ttl` | `24h` | `ORPHAN_TTL` | 可选，未发送孤立附件的清理时间（如 `1h`、`24h`） |
| `serve -trusted-proxies` | 仅本机回环 | `TRUSTED_PROXIES` | 可选，受信任反向代理 IP/CIDR（逗号分隔），用于识别真实访客 IP |

### Nginx 子路径转发

让程序原生识别 `/on-chat` 前缀：

```bash
./onchat serve -listen 127.0.0.1:8090 -base-path /on-chat
```

Nginx 转发时保留完整 URI（`proxy_pass` 后不要加末尾 `/`），并放行 WebSocket：

```nginx
location /on-chat/ {
    proxy_pass http://127.0.0.1:8090;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_read_timeout 3600s;
}
```

访客链接形如 `https://你的域名/on-chat/room/<token>`。如果还要在同一域名暴露本机管理后台（`onchat admin -port 8091`），把 `/on-chat/admin` 和 `/on-chat/api/admin/` 转发到 `127.0.0.1:8091`；后台无登录，不要直接暴露到公网。
| `admin -port` | `8081` | `ADMIN_PORT` | 后台端口，固定监听 `127.0.0.1` |
| `admin -https` | `false` | `ADMIN_HTTPS` | 是否为本机管理后台启用 HTTPS |
| `admin -tls-cert` | 无 | `ADMIN_TLS_CERT` | 可选，管理后台服务端 PEM 证书文件路径 |
| `admin -tls-key` | 无 | `ADMIN_TLS_KEY` | 可选，管理后台服务端 PEM 私钥文件路径 |
| `admin -tls-ca-cert` | 无 | `ADMIN_TLS_CA_CERT` | 可选，用自定义 CA 签发管理后台本机证书 |
| `admin -tls-ca-key` | 无 | `ADMIN_TLS_CA_KEY` | 可选，自定义 CA 私钥文件路径 |
| `serve -db`、`admin -db` | `data/onchat.db` | `DB_PATH` | SQLite 文件，两条命令要一致 |
| `serve -admin-socket`、`admin -admin-socket` | `<db目录>/admin.sock` | `ADMIN_SOCKET` | 可选，自定义后台 Unix socket 路径（适合容器卷或超长目录） |

## 常见启动示例

### 1. 开箱即用自签名 HTTPS（免准备证书）

```bash
# 仅开启 HTTPS（内存自签名证书，自动包含本机 IP）
./onchat serve -listen :8443 -https

# 运行时指定公网 IP 或域名（后台复制的房间链接自动使用对应地址）
./onchat serve -listen :8443 -https -public-ip <你的公网IP>
./onchat serve -listen :8443 -https -domain <你的域名>

# 本地管理后台（默认 HTTP，只监听 127.0.0.1:8081，不暴露公网；如需 HTTPS 加 -https）
./onchat admin
```

### 2. 用自己的 CA 证书动态签发域名/IP 证书（私有 CA / mkcert 绿锁）

如果已经有自己的根 CA 或中间 CA（如自建 CA、`mkcert` 根证书），只需传入 `-tls-ca-cert` 与 `-tls-ca-key`，`onchat` 会在启动时自动把 `-domain`、`-public-ip`、`-tls-hosts` 与本机 IP 全部签入服务端证书 SAN 并附带完整证书链。只要设备信任了你的 CA 根证书，任意 IP / 域名 / 端口都能绿锁访问：

```bash
./onchat serve \
  -listen :8443 \
  -tls-ca-cert /path/to/ca.crt \
  -tls-ca-key /path/to/ca.key \
  -public-ip <你的公网IP> \
  -tls-hosts chat.local,192.168.1.10

# 本机后台也可以复用同一个 CA 签发本机证书
./onchat admin -tls-ca-cert /path/to/ca.crt -tls-ca-key /path/to/ca.key
```

### 3. 使用外部服务端 PEM 证书（支持续期热重载与 80 跳转）

```bash
./onchat serve \
  -listen :443 \
  -http-redirect :80 \
  -domain <你的域名> \
  -tls-cert /path/to/fullchain.pem \
  -tls-key /path/to/privkey.pem \
  -hsts

./onchat admin -tls-cert /path/to/admin-cert.pem -tls-key /path/to/admin-key.pem
```

### 4. 后台常驻与远程访问后台

```bash
mkdir -p data
nohup ./onchat serve -listen :8443 -https -public-ip <你的公网IP> > data/serve.log 2>&1 &
sleep 1
nohup ./onchat admin > data/admin.log 2>&1 &
```

在本地电脑通过 SSH 端口转发安全打开远程服务器上的本机后台：

```bash
ssh -N -L 8081:127.0.0.1:8081 <用户>@<服务器地址>
# 然后浏览器打开 http://127.0.0.1:8081/admin
```

## 跨平台编译与迁移

无任何外部运行时依赖，静态编译为单个二进制文件即可直接拷贝到其他机器运行：

```bash
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o onchat .

# 交叉编译示例
CGO_ENABLED=0 GOOS=linux  GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o dist/onchat-linux-amd64 .
CGO_ENABLED=0 GOOS=linux  GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o dist/onchat-linux-arm64 .
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o dist/onchat-darwin-arm64 .
```

所有持久化数据都集中在 `data/`（或 `-db` 所在目录）内，包含 `onchat.db`（房间与消息）与 `attachments/`（附件文件），迁移到其他机器时只需拷贝 `onchat` 和 `data/` 目录即可。

## 后台的访问控制

后台没有账号密码：

- 访客端口上没有任何后台页面和接口。
- `serve` 只在数据库旁的 `admin.sock` 上提供后台，只有运行服务的系统用户和 root 打得开。
- `onchat admin` 把它映射到 `127.0.0.1`。**它运行期间，能连到这个端口的人就是管理员**（包括同一台机器上的其他用户），不要把这个端口反代或对外开放。

## 行为约定

- 访客能看到房间历史：进房间先显示最新 50 条，可向上翻到最早。
- 访客显示为「访客 N」，按首次进入该房间的顺序编号；`visitor_id` 不会发给其他人。
- 「禁止访客发言」和「过期时间」只限制访客，管理员始终可看可发。
- 房间过期时在线访客立即断开，历史保留；管理员改过期时间即可重新开放。
- 管理后台可归档房间：归档后管理员和访客都只能查看历史、下载附件，不能发消息或上传文件；归档状态实时同步，取消归档后恢复发言。后台默认只看进行中的房间，可切换查看已归档或全部房间。
- 房间可开启「防外泄模式」：聊天区禁止选择、复制、剪切、右键、拖拽、打印和点击下载附件，并覆盖带访客身份与时间的水印。网页没有权限阻止操作系统截屏、录屏、拍照、开发者工具或网络层抓取，因此该模式用于提高普通复制/转发成本和泄露追溯，不能替代原生安全容器、DRM 或设备管控。
- 自己发的消息旁有已读圆环：绿色部分是已读比例，全部已读变成对勾，点开可看已读和未读名单。只有发送者看得到。
- 用户进入房间时会自动申请浏览器原生 Web Notification 权限；授权后，仅在页面后台或窗口失焦时通知他人发来的新消息，自己发送的消息不通知。右上角铃铛可随时关闭/重新开启，权限和开关保存在浏览器本地。页面完全关闭时不会收到离线推送，那需要额外的 Web Push / Service Worker 服务。
- 消息在对方屏幕上显示出来（至少露出一半）才算已读。未读名单只包含发送时已经进过房间的人；之后才进来的人，看到了才列入已读。清除浏览器数据或换设备会变成新访客，旧身份仍会留在未读名单里。
- 升级到带已读功能的版本之前的旧消息没有记录，不显示圆环。升级时已经打开的聊天页要刷新一次，才会开始记录已读。
- 单条消息最多 2000 字；访客每个连接可连发 5 条，之后每秒 1 条。
- 支持图片和其他文件，不限制单个文件大小（流式写入磁盘，支持断点续传/Range 下载），一次最多选择 10 个；文字和每个附件都会拆成独立消息，顺序为文字在前、附件依次在后。图片直接显示并标注格式，其他文件按类型显示图标（PDF、Office、压缩包、代码、3D 模型等）并可下载。附件文件存在数据库旁的 `attachments/` 目录中（兼容旧版内嵌在 SQLite 里的附件）。
- 选择文件后可附一段文字；上传或发送失败会保留文件和文字，便于重试。未发送的上传文件默认在 24 小时后清理（可通过 `-orphan-ttl` 调整）。
- 可一次选择多个图片/文件，也可在输入框或消息区直接粘贴、拖入；附件按钮为输入框左侧的 `+`。
- 访客另按 IP 限流，重连绕不过去：同时最多 100 个连接；新建连接可突发 100 次，发言可突发 30 条，之后两者都是每秒 2 次。IPv6 按 /64 计，同一出口的多人共用额度。
- 房间链接就是入场凭证，拿到链接的人都能看历史。
- 房间名称可留空，留空时自动生成随机 ID。

## 测试

```bash
go test -race ./...
```

## CI 与自动发布

- 推送到 `main` 或提交 Pull Request 时，GitHub Actions 会检查 `gofmt`、`go vet`、前端 JS 语法，并运行 `go test -race ./...`。
- 发布新版本只需推送 `v` 开头的 tag：

```bash
git tag v0.2.0
git push origin v0.2.0
```

- Release workflow 会先跑测试，再交叉编译 macOS（Intel/Apple Silicon）、Linux（amd64/arm64）和 Windows（amd64）二进制，生成 `onchat_checksums.txt`，并自动创建 GitHub Release。
- 也可以在 GitHub Actions 的 `Release` workflow 中手动输入已有 tag 重跑；若 Release 已存在，同名附件会被更新。
