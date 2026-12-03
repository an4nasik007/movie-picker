#!/bin/sh
set -eu
cd "$(dirname "$0")"

if [ ! -f .env ]; then
  python3 - <<'PY'
from pathlib import Path
import secrets

template = Path('.env.example').read_text()
template = template.replace('replace-with-local-database-password', secrets.token_hex(24))
template = template.replace('replace-with-at-least-32-random-characters', secrets.token_hex(32))
Path('.env').write_text(template)
PY
  chmod 600 .env
  echo 'Created .env with local random secrets.'
fi

exec docker compose up --build "$@"
