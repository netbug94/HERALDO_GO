#!/usr/bin/env bash
# Puts a backup made by BACKUP.sh back in place, replacing Heraldo's current
# data. Works after NUKE.sh or on a new machine too.
#   bash scripts/RESTORE.sh                         uses the newest backup
#   bash scripts/RESTORE.sh backups/heraldo-XYZ.tar uses that one
set -euo pipefail
cd "$(dirname "$0")/.."

file="${1:-}"
if [[ -z "$file" ]]; then
  file="$(ls -1t backups/heraldo-*.tar 2>/dev/null | head -n 1 || true)"
  if [[ -z "$file" ]]; then
    echo "No backups found in backups/. Pass the file: bash scripts/RESTORE.sh path/to/backup.tar"
    exit 1
  fi
fi
if [[ ! -f "$file" ]]; then
  echo "Backup not found: $file"
  exit 1
fi
dir="$(cd "$(dirname "$file")" && pwd)"
name="$(basename "$file")"

echo "Restore $file?"
echo "This replaces Heraldo's current data (WhatsApp link, Google login, settings, history)."
read -r -p "Type restore to continue: " answer
if [[ "$answer" != "restore" ]]; then
  echo "Cancelled. Nothing was changed."
  exit 1
fi

# Make sure the container and data volume exist (they won't after NUKE.sh).
docker compose up --no-start --build
docker compose stop heraldo
docker run --rm -v heraldo-go-data:/data -v "$dir:/in:ro" alpine sh -c \
  "find /data -mindepth 1 -delete && tar -xf '/in/$name' -C /data && chown -R 65532:65532 /data"
docker compose start heraldo
docker compose ps
echo "Restored $file."
