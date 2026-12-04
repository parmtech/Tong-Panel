#!/usr/bin/env bash
# Disposable guest check: encrypted tenant dump, authenticated restore, and
# cross-tenant/key denial. The clean VM harness copies only the sealed artifact
# and externally held test key to a second fresh guest for the restore drill.
set -Eeuo pipefail
tenant="${1:-a}"
[[ "$tenant" == a || "$tenant" == b ]] || { echo 'unsupported disposable backup tenant' >&2; exit 2; }
tenant_id="tenant-$tenant"
if [[ "$tenant" == a ]]; then other_tenant_id=tenant-b; else other_tenant_id=tenant-a; fi
db_source="tp_backup_source_$tenant"
db_restore="tp_backup_restore_$tenant"
db_user="tu_backup_source_$tenant"
password="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
marker="private-tenant-restore-fixture-$tenant-v1"
artifact="/home/ci/tenant-$tenant.backup.tpbk"
key_copy="/home/ci/wrapping.key"
[[ ! -e "$artifact" ]] || { echo 'disposable backup artifact already exists' >&2; exit 2; }
work="$(mktemp -d /home/ci/tong-backup-source.XXXXXX)"
source_created=false
restore_created=false
user_created=false
cleanup() {
  status=$?
  trap - EXIT
  if [[ "$user_created" == true ]]; then
    sudo mariadb --protocol=socket -uroot -e "DROP USER IF EXISTS '$db_user'@'localhost'" >/dev/null 2>&1 || true
  fi
  if [[ "$source_created" == true ]]; then
    sudo mariadb --protocol=socket -uroot -e "DROP DATABASE IF EXISTS \`$db_source\`" >/dev/null 2>&1 || true
  fi
  if [[ "$restore_created" == true ]]; then
    sudo mariadb --protocol=socket -uroot -e "DROP DATABASE IF EXISTS \`$db_restore\`" >/dev/null 2>&1 || true
  fi
  rm -rf -- "$work"
  exit "$status"
}
trap cleanup EXIT

# Record ownership only after each individual CREATE succeeds. A collision or
# uncertain command outcome must never authorize deletion of an existing object.
sudo mariadb --protocol=socket -uroot -e "CREATE DATABASE \`$db_source\`"
source_created=true
sudo mariadb --protocol=socket -uroot -e "CREATE DATABASE \`$db_restore\`"
restore_created=true
sudo mariadb --protocol=socket -uroot <<SQL
CREATE USER '$db_user'@'localhost' IDENTIFIED BY '$password';
SQL
user_created=true
sudo mariadb --protocol=socket -uroot <<SQL
GRANT ALL PRIVILEGES ON \`$db_source\`.* TO '$db_user'@'localhost';
GRANT ALL PRIVILEGES ON \`$db_restore\`.* TO '$db_user'@'localhost';
CREATE TABLE \`$db_source\`.restore_marker (value VARCHAR(80) NOT NULL);
INSERT INTO \`$db_source\`.restore_marker VALUES ('$marker');
CREATE TABLE \`$db_restore\`.restore_guard (value VARCHAR(80) NOT NULL);
INSERT INTO \`$db_restore\`.restore_guard VALUES ('untouched-before-restore');
SQL

umask 077
cat > "$work/tenant.cnf" <<EOF
[client]
user=$db_user
password=$password
host=127.0.0.1
protocol=tcp
EOF
if [[ "$tenant" == a ]]; then
  [[ ! -e "$key_copy" ]] || { echo 'disposable wrapping key already exists' >&2; exit 2; }
  head -c 32 /dev/urandom > "$work/wrapping.key"
else
  [[ -f "$key_copy" && "$(stat -c '%a' "$key_copy")" == 600 ]] || {
    echo 'tenant A disposable wrapping key is unavailable' >&2
    exit 2
  }
  cp -- "$key_copy" "$work/wrapping.key"
fi
head -c 32 /dev/urandom > "$work/wrong.key"
chmod 600 "$work/tenant.cnf" "$work/wrapping.key" "$work/wrong.key"

mariadb-dump --defaults-extra-file="$work/tenant.cnf" --single-transaction "$db_source" |
  /home/ci/tong-p1-dev/bin/tongbackup encrypt --tenant "$tenant_id" --key-file "$work/wrapping.key" --output "$artifact"
[[ "$(stat -c '%a' "$artifact")" == 600 ]]
if grep -aFq "$marker" "$artifact"; then
  echo "encrypted backup contains the plaintext restore marker" >&2
  exit 1
fi

# Verify the actual encrypted dump before the existing restore. This is a
# separate read of the artifact, not an atomic verification/restore promise.
before_verify="$(sha256sum "$artifact" | cut -d ' ' -f 1)"
/home/ci/tong-p1-dev/bin/tongbackup verify --tenant "$tenant_id" --key-file "$work/wrapping.key" < "$artifact" > "$work/verify.out" 2> "$work/verify.err"
[[ ! -s "$work/verify.out" && ! -s "$work/verify.err" ]]
[[ "$(sha256sum "$artifact" | cut -d ' ' -f 1)" == "$before_verify" ]]
python3 - "$artifact" "$work/tampered.tpbk" <<'PY_TAMPER'
from pathlib import Path
import sys
data = bytearray(Path(sys.argv[1]).read_bytes())
if not data:
    raise SystemExit("empty synthetic backup")
data[-1] ^= 1
Path(sys.argv[2]).write_bytes(data)
PY_TAMPER
if /home/ci/tong-p1-dev/bin/tongbackup verify --tenant "$tenant_id" --key-file "$work/wrapping.key" < "$work/tampered.tpbk" > "$work/verify-bad.out" 2> "$work/verify-bad.err"; then
  echo "tampered backup unexpectedly verified" >&2
  exit 1
fi
[[ ! -s "$work/verify-bad.out" ]]
[[ "$(sha256sum "$artifact" | cut -d ' ' -f 1)" == "$before_verify" ]]
guard="$(mariadb --defaults-extra-file="$work/tenant.cnf" --batch --skip-column-names "$db_restore" -e 'SELECT value FROM restore_guard')"
[[ "$guard" == 'untouched-before-restore' ]]

if /home/ci/tong-p1-dev/bin/tongbackup decrypt --tenant "$other_tenant_id" --key-file "$work/wrapping.key" --output "$work/wrong-tenant.sql" < "$artifact" >/dev/null 2>&1; then
  echo "backup decrypted under the wrong tenant" >&2
  exit 1
fi
[[ ! -e "$work/wrong-tenant.sql" ]]
if /home/ci/tong-p1-dev/bin/tongbackup decrypt --tenant "$tenant_id" --key-file "$work/wrong.key" --output "$work/wrong-key.sql" < "$artifact" >/dev/null 2>&1; then
  echo "backup decrypted under the wrong key" >&2
  exit 1
fi
[[ ! -e "$work/wrong-key.sql" ]]

/home/ci/tong-p1-dev/bin/tongbackup decrypt --tenant "$tenant_id" --key-file "$work/wrapping.key" --output "$work/restore.sql" < "$artifact"
mariadb --defaults-extra-file="$work/tenant.cnf" "$db_restore" < "$work/restore.sql"
restored="$(mariadb --defaults-extra-file="$work/tenant.cnf" --batch --skip-column-names "$db_restore" -e 'SELECT value FROM restore_marker')"
[[ "$restored" == "$marker" ]]
guard="$(mariadb --defaults-extra-file="$work/tenant.cnf" --batch --skip-column-names "$db_restore" -e 'SELECT value FROM restore_guard')"
[[ "$guard" == 'untouched-before-restore' ]]
if [[ "$tenant" == a ]]; then
  install -m 0600 "$work/wrapping.key" "$key_copy"
fi
printf 'PASS: %s encrypted MariaDB fixture hides plaintext; reciprocal tenant and wrong-key denials preserve its restore guard\n' "$tenant_id"
