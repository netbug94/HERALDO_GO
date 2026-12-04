#!/usr/bin/env bash
# Streams Heraldo's logs.
cd "$(dirname "$0")/.." && docker compose logs -f --tail=200
