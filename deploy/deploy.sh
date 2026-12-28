#!/usr/bin/env bash
# 在本机执行：INSTANCE=onchat ZONE=asia-east2-a DOMAIN=chat.example.com ./deploy/deploy.sh
set -euo pipefail

: "${INSTANCE:?请设置 INSTANCE}" "${ZONE:?请设置 ZONE}" "${DOMAIN:?请设置 DOMAIN}"
[[ $DOMAIN =~ ^[A-Za-z0-9.-]+$ ]] || { echo "域名格式不对: $DOMAIN" >&2; exit 1; }
cd "$(dirname "$0")/.."

CGO_ENABLED=0 GOOS=linux GOARCH="${GOARCH:-amd64}" go build -trimpath -ldflags='-s -w' -o dist/onchat .
gcloud compute ssh "$INSTANCE" --zone "$ZONE" --command 'mkdir -p onchat-deploy'
gcloud compute scp --zone "$ZONE" dist/onchat deploy/setup.sh deploy/onchat.service deploy/Caddyfile "$INSTANCE:onchat-deploy/"
gcloud compute ssh "$INSTANCE" --zone "$ZONE" --command "sudo bash onchat-deploy/setup.sh $DOMAIN"
