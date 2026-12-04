#!/usr/bin/env bash
# Copies Heraldo's database (WhatsApp session, Google login, reminder history)
# to ./backups. Keep backups private: they can send WhatsApp messages as you.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p backups
out="backups/heraldo-$(date +%Y%m%d-%H%M%S).tar"
docker compose stop heraldo
docker run --rm -v heraldo-go-data:/data:ro -v "$PWD/backups:/out" \
  alpine tar -cf "/out/$(basename "$out")" -C /data .
docker compose start heraldo
chmod 600 "$out"
echo "Saved $out"
