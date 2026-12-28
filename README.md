# onchat

链接即进的网页群聊：管理员建房间、发链接，访客点开就能聊，消息存 SQLite。
Go 标准库 + gorilla/websocket + 纯 Go SQLite，前端原生 JS，编译出来是单个二进制。

## 本地运行

```bash
go build -o onchat .
./onchat serve   # 终端 1：聊天服务，访客走这个端口（默认 127.0.0.1:8080）
./onchat admin   # 终端 2：管理后台 http://127.0.0.1:8081/admin ，不用登录
```

两条命令在同一个目录下运行。端口被占用时换一个：`serve -listen 127.0.0.1:8090`、`admin -port 8091`。
`admin` 依赖正在运行的 `serve`（消息经它实时广播），Ctrl-C 关掉后后台端口随之消失。

| 参数 | 默认值 | 环境变量 | 说明 |
| --- | --- | --- | --- |
| `serve -listen` | `127.0.0.1:8080` | `LISTEN_ADDR` | 访客服务监听地址 |
| `serve -public-url` | 按监听地址推断 | `PUBLIC_URL` | 后台里复制的访客链接前缀 |
| `admin -port` | `8081` | 无 | 后台端口，固定监听 `127.0.0.1` |
| `serve -db`、`admin -db` | `data/onchat.db` | `DB_PATH` | SQLite 文件，两条命令要一致 |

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
- 单条消息最多 2000 字；访客每个连接可连发 5 条，之后每秒 1 条。
- 支持图片和其他文件，单个最大 20 MB，一次最多选择 10 个；文字和每个附件都会拆成独立消息，顺序为文字在前、附件依次在后。图片直接显示并标注格式，其他文件按类型显示图标（PDF、Office、压缩包、代码、3D 模型等）并可下载。附件存在 SQLite 里，历史翻页和 `.backup` 备份都会包含。
- 选择文件后可附一段文字；上传或发送失败会保留文件和文字，便于重试。未发送的上传文件会在 24 小时后清理。
- 可一次选择多个图片/文件，也可在输入框或消息区直接粘贴、拖入；附件按钮为输入框左侧的 `+`。
- 访客另按 IP 限流，重连绕不过去：同时最多 100 个连接；新建连接可突发 100 次，发言可突发 30 条，之后两者都是每秒 2 次。IPv6 按 /64 计，同一出口的多人共用额度。
- 房间链接就是入场凭证，拿到链接的人都能看历史。
- 房间名称可留空，留空时自动生成随机 ID。

## 部署到 GCE

需要一个域名（Caddy 自动申请 HTTPS 证书用）。

一次性准备（区域按需改）：

```bash
gcloud compute addresses create onchat-ip --region=asia-east2
gcloud compute instances create onchat --zone=asia-east2-a --machine-type=e2-micro \
  --image-family=debian-13 --image-project=debian-cloud --address=onchat-ip --tags=onchat-web
gcloud compute firewall-rules create onchat-web --allow=tcp:80,tcp:443,udp:443 --target-tags=onchat-web
gcloud compute addresses describe onchat-ip --region=asia-east2 --format='value(address)'
```

把域名的 A 记录指向最后一条命令输出的 IP，然后部署（更新版本也是同一条命令）：

```bash
INSTANCE=onchat ZONE=asia-east2-a DOMAIN=chat.example.com ./deploy/deploy.sh
```

注意 `setup.sh` 会覆盖 `/etc/caddy/Caddyfile`，默认这台机器只跑本应用。

## 打开线上后台

在自己电脑上执行，它会在服务器上启动后台并用 SSH 隧道接回本机：

```bash
gcloud compute ssh onchat --zone=asia-east2-a -- -t -L 8081:127.0.0.1:8081 \
  sudo -u onchat onchat admin -db /var/lib/onchat/onchat.db
```

然后打开 <http://127.0.0.1:8081/admin>，用完按 Ctrl-C。

## 运维

```bash
sudo journalctl -u onchat -f                       # 日志
sudo systemctl restart onchat
sudo apt-get install -y sqlite3                    # 备份
sudo sqlite3 /var/lib/onchat/onchat.db ".backup /var/backups/onchat.db"
```

Caddy 默认不记访问日志。如果开启，日志里会出现房间链接。

## 测试

```bash
go test -race ./...
```
