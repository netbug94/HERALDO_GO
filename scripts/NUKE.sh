#!/usr/bin/env bash
# Deletes Heraldo completely from Docker: its container, its image and its
# data volume (WhatsApp link, Google login, settings, reminder history).
# Other Docker projects on this machine are not touched.
# Your .env and the backups/ folder are kept. Run BACKUP.sh first if you
# might want the data back.
set -euo pipefail
cd "$(dirname "$0")/.."

echo "This deletes Heraldo's container, image and ALL its data."
echo "Afterwards you must link WhatsApp and connect Google again."
read -r -p "Type nuke to continue: " answer
if [[ "$answer" != "nuke" ]]; then
  echo "Cancelled. Nothing was deleted."
  exit 1
fi

docker compose down --volumes --rmi all --remove-orphans
echo "Heraldo is gone. Start fresh with: bash scripts/RISE.sh"
