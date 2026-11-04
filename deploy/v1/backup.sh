#!/usr/bin/env bash
# Daily backup: Postgres dump + MinIO attachments tar. Keeps the newest 2 of each.
# cron (linuxuser): 30 2 * * * /opt/stacks/gochathub/backup.sh >> /opt/stacks/gochathub/backups/cron.log 2>&1
set -euo pipefail
cd "$(dirname "$0")"
umask 077
mkdir -p backups
ts=$(date +%Y%m%d-%H%M%S)
docker compose exec -T postgres pg_dump -U gochathub -Fc gochathub </dev/null > "backups/daily-db-$ts.dump"
tar -C data -cf "backups/daily-files-$ts.tar" minio
# ponytail: dump is only checked non-empty; test-restore periodically (see CLAUDE notes)
[ -s "backups/daily-db-$ts.dump" ]
for p in daily-db daily-files; do
  ls -1t backups/$p-* | tail -n +3 | xargs -r rm -f
done
echo "$ts ok: $(ls backups | grep -c '^daily-') files kept"
