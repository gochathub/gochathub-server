#!/usr/bin/env bash
# Run on v1 in /opt/stacks/gochathub by Brian. Writes a 0600 .env; refuses to overwrite.
# SECRETS_KEY / RC_PAT_KEY: pass the OLD values via env to keep sealed data readable
#   (SECRETS_KEY=... RC_PAT_KEY=... ./setup.sh), otherwise fresh ones are generated.
set -euo pipefail
cd "$(dirname "$0")"
[ -e .env ] && { echo ".env exists; refusing to overwrite" >&2; exit 1; }
umask 077
r() { openssl rand -hex 24; }
cat > .env <<EOF
POSTGRES_PASSWORD=$(r)
MINIO_ROOT_USER=gochathub
MINIO_ROOT_PASSWORD=$(r)
SECRETS_KEY=${SECRETS_KEY:-$(r)}
RC_PAT_KEY=${RC_PAT_KEY:-$(r)}
TURNSTILE_SECRET=${TURNSTILE_SECRET:-}
TURNSTILE_HOSTNAME=${TURNSTILE_HOSTNAME:-}
VAPID_SUBSCRIBER=${VAPID_SUBSCRIBER:-mailto:btafoya@briantafoya.com}
EOF
mkdir -p backups webui data/postgres data/minio
echo "wrote .env (key names):"; sed -E 's/=.*/=<redacted>/' .env
