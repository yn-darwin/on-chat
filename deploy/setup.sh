#!/usr/bin/env bash
# 在 GCE 实例上执行：sudo bash setup.sh <域名>。首次安装和后续更新都用它。
set -euo pipefail

domain=${1:?用法: sudo bash setup.sh <域名>}
[[ $domain =~ ^[A-Za-z0-9.-]+$ ]] || { echo "域名格式不对: $domain" >&2; exit 1; }
dir=$(cd "$(dirname "$0")" && pwd)

if ! command -v caddy >/dev/null; then
  apt-get update
  apt-get install -y debian-keyring debian-archive-keyring apt-transport-https curl gnupg
  curl -1sLf https://dl.cloudsmith.io/public/caddy/stable/gpg.key |
    gpg --dearmor --yes -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
  curl -1sLf https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt \
    -o /etc/apt/sources.list.d/caddy-stable.list
  chmod o+r /usr/share/keyrings/caddy-stable-archive-keyring.gpg /etc/apt/sources.list.d/caddy-stable.list
  apt-get update
  apt-get install -y caddy
fi

id onchat &>/dev/null || useradd --system --no-create-home --shell /usr/sbin/nologin onchat

install -m 0755 "$dir/onchat" /usr/local/bin/onchat
sed "s/chat\.example\.com/$domain/" "$dir/onchat.service" >/etc/systemd/system/onchat.service
sed "s/chat\.example\.com/$domain/" "$dir/Caddyfile" >/etc/caddy/Caddyfile
caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile

systemctl daemon-reload
systemctl enable onchat caddy
systemctl restart onchat
systemctl reload-or-restart caddy
sleep 1
systemctl --no-pager --lines=5 status onchat
