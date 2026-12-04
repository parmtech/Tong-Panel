#!/usr/bin/env bash
# Disposable source-guest lab: bundle one installed WordPress tenant's database,
# private configuration, and user content, then encrypt the bounded bundle.
set -Eeuo pipefail
[[ "${TONG_DISPOSABLE_WORDPRESS_RESTORE:-}" == 1 ]] || { echo 'source bundle helper is restricted to the disposable restore VM' >&2; exit 2; }
db_name="${1:?database name required}"
table_prefix="${2:?table prefix required}"
admin_user="${3:?administrator login required}"
tenant="${4:-a}"
[[ "$tenant" == a || "$tenant" == b ]] || { echo 'unsupported disposable WordPress tenant' >&2; exit 2; }
tenant_id="tenant-$tenant"
if [[ "$tenant" == a ]]; then blog_title='Tong Tenant Alpha Lab'; else blog_title='Tong Tenant Beta Lab'; fi
db_client_config="/home/ci/wp-tenant-$tenant.cnf"
site="/srv/tong/tenants/$tenant_id/sites/site-$tenant/public/wordpress"
artifact="/home/ci/tenant-$tenant-wordpress.backup.tpbk"
database_marker="private-wp-restore-db-tenant-$tenant-v1"
upload_marker_value="private-wp-restore-upload-tenant-$tenant-v1"
work="$(mktemp -d /home/ci/tong-wordpress-backup.XXXXXX)"
payload="$work/payload"
cleanup() {
  status=$?
  trap - EXIT
  rm -rf -- "$work"
  exit "$status"
}
trap cleanup EXIT
umask 077
[[ "$db_name" =~ ^tp_wp_${tenant}_[0-9a-f]{16}$ ]]
[[ "$table_prefix" == "tenant_${tenant}_" ]]
[[ "$admin_user" =~ ^tong_admin_${tenant}_[0-9a-f]{16}$ ]]
mkdir -m 0700 "$payload"

# Reject pre-existing links before the upload-marker check writes tenant data.
# The synthetic lab assumes no hostile concurrent writer while its fixture
# services are active; check both trees again after web/FPM quiescence below.
reject_wordpress_content_links() {
  python3 - /srv/tong/tenants/tenant-a/sites/site-a/public/wordpress/wp-content \
    /srv/tong/tenants/tenant-b/sites/site-b/public/wordpress/wp-content <<'PY_SOURCE_LINKS'
import os
import pathlib
import stat
import sys

for source in sys.argv[1:]:
    root = pathlib.Path(source)
    if not stat.S_ISDIR(root.lstat().st_mode):
        raise SystemExit('WordPress content root must be a real directory')
    def reject_walk_error(error):
        raise SystemExit('could not inspect WordPress content tree')
    for directory, directories, files in os.walk(root, followlinks=False, onerror=reject_walk_error):
        for name in directories + files:
            info = (pathlib.Path(directory) / name).lstat()
            # A regular hardlink can name another tenant's private inode even
            # without concurrent writers. Directories legitimately have links.
            if not (stat.S_ISDIR(info.st_mode) or
                    (stat.S_ISREG(info.st_mode) and info.st_nlink == 1)):
                raise SystemExit('unsafe WordPress source content member')
PY_SOURCE_LINKS
}

reject_wordpress_content_links

# Put and verify each tenant's upload marker while the source guest web server
# is still running, before either tenant's coordinated backup snapshot.
upload_marker="$site/wp-content/uploads/tong-restore-marker.txt"
quiesced_marker=/home/ci/wordpress-backup-source-quiesced
if [[ ! -e "$quiesced_marker" ]]; then
  for source_tenant in a b; do
    source_id="tenant-$source_tenant"
    source_site="/srv/tong/tenants/$source_id/sites/site-$source_tenant/public/wordpress"
    source_marker="$source_site/wp-content/uploads/tong-restore-marker.txt"
    source_marker_value="private-wp-restore-upload-tenant-$source_tenant-v1"
    content_owner="$(stat -c '%U' "$source_site/wp-content")"
    [[ "$content_owner" =~ ^[a-z_][a-z0-9_-]*$ ]]
    [[ "$content_owner" != root ]]
    sudo -u "$content_owner" install -d -m 0755 "$source_site/wp-content/uploads"
    # Exclusive creation refuses existing files, symlinks and hardlinks without
    # truncating or chmodding their inode. Run as the tenant's content owner.
    sudo -u "$content_owner" python3 - "$source_marker" "$source_marker_value" <<'PY_CREATE_MARKER'
import os
import sys

with open(sys.argv[1], 'x', encoding='utf-8') as marker:
    os.fchmod(marker.fileno(), 0o644)
    marker.write(sys.argv[2] + '\n')
PY_CREATE_MARKER
    [[ "$(cat "$source_marker")" == "$source_marker_value" ]]
    source_upload="$(curl --silent --show-error --insecure --fail --max-time 15 \
      --resolve "$source_id.example.test:443:127.0.0.1" \
      "https://$source_id.example.test/wordpress/wp-content/uploads/tong-restore-marker.txt")"
    [[ "$source_upload" == "$source_marker_value" ]]
  done
else
  [[ -f "$quiesced_marker" && "$(stat -c '%a' "$quiesced_marker")" == 600 && "$(cat "$quiesced_marker")" == quiesced ]]
  [[ "$(cat "$upload_marker")" == "$upload_marker_value" ]]
fi

# This disposable fixture has no live users or background writers. Stop web
# and FPM service before creating the coordinated database/filesystem snapshot.
if [[ ! -e "$quiesced_marker" ]]; then
  for nginx_config in /home/ci/nginx-e2e.conf /home/ci/nginx-https-e2e.conf; do
    pidfile="$(sed -n 's/^pid //p' "$nginx_config" | tr -d ';')"
    if [[ -n "$pidfile" && -s "$pidfile" ]]; then
      nginx_pid="$(sudo cat "$pidfile")"
      sudo nginx -s quit -p /etc/nginx/ -c "$nginx_config"
      for _ in {1..30}; do
        sudo kill -0 "$nginx_pid" 2>/dev/null || break
        sleep 1
      done
      if sudo kill -0 "$nginx_pid" 2>/dev/null; then
        echo 'Nginx did not quiesce before the WordPress backup snapshot' >&2
        exit 1
      fi
    fi
  done
  if [[ -s /run/tong/php-fpm-e2e.pid ]]; then
    fpm_pid="$(sudo cat /run/tong/php-fpm-e2e.pid)"
    sudo kill -QUIT "$fpm_pid"
    for _ in {1..30}; do
      sudo kill -0 "$fpm_pid" 2>/dev/null || break
      sleep 1
    done
    if sudo kill -0 "$fpm_pid" 2>/dev/null; then
      echo 'PHP-FPM did not quiesce before the WordPress backup snapshot' >&2
      exit 1
    fi
  fi
  printf '%s\n' 'quiesced' > "$quiesced_marker"
  chmod 0600 "$quiesced_marker"
else
  [[ -f "$quiesced_marker" && "$(stat -c '%a' "$quiesced_marker")" == 600 && "$(cat "$quiesced_marker")" == quiesced ]]
fi

# Verify the source trees again after both fixture services have quiesced and
# immediately before the coordinated database/filesystem snapshot.
reject_wordpress_content_links

# This database marker and upload marker prove the application payload survives
# independently of WordPress's default installation rows.
mariadb --defaults-extra-file="$db_client_config" "$db_name" -e \
  "INSERT INTO ${table_prefix}options (option_name, option_value, autoload) VALUES ('tong_restore_marker', '$database_marker', 'no') ON DUPLICATE KEY UPDATE option_value=VALUES(option_value)"
mariadb-dump --defaults-extra-file="$db_client_config" --single-transaction "$db_name" > "$payload/database.sql"
# Pin every source directory without following links, then copy from the
# validated descriptor. A pathname replacement cannot redirect the read. The
# fixture has no concurrent writers after quiescence; this is not a snapshot of
# a file being modified through the same inode.
python3 - "$site/wp-config.php" "$payload/wp-config.php" <<'PY_COPY_CONFIG'
import os
import shutil
import stat
import sys

flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
parts = sys.argv[1].split('/')
if parts[0] != '' or any(part in ('', '.', '..') for part in parts[1:]):
    raise SystemExit('invalid WordPress config source path')
parent = os.open('/', flags)
try:
    for component in parts[1:-1]:
        child = os.open(component, flags, dir_fd=parent)
        os.close(parent)
        parent = child
    descriptor = os.open(parts[-1], os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
    try:
        info = os.fstat(descriptor)
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise SystemExit('WordPress config must be a regular unshared file')
        # Retain raw-descriptor ownership even if wrapping fails.
        with os.fdopen(descriptor, 'rb', closefd=False) as source:
            with open(sys.argv[2], 'xb') as destination:
                os.fchmod(destination.fileno(), 0o600)
                shutil.copyfileobj(source, destination)
    finally:
        os.close(descriptor)
finally:
    os.close(parent)
PY_COPY_CONFIG
cp -a "$site/wp-content" "$payload/wp-content"
# Never follow a preserved intermediate link, even if the source changed after
# the pre-copy inspection. Only unlink the final entry through pinned no-link
# directory descriptors; unlink does not follow a final symlink either.
python3 - "$payload" <<'PY_REMOVE_LAB'
import os
import sys

flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
with_fds = []
try:
    parent = os.open(sys.argv[1], flags)
    with_fds.append(parent)
    content = os.open('wp-content', flags, dir_fd=parent)
    with_fds.append(content)
    try:
        plugins = os.open('mu-plugins', flags, dir_fd=content)
    except FileNotFoundError:
        pass
    else:
        with_fds.append(plugins)
        try:
            os.unlink('tong-lab-isolation.php', dir_fd=plugins)
        except FileNotFoundError:
            pass
finally:
    for descriptor in reversed(with_fds):
        os.close(descriptor)
PY_REMOVE_LAB

python3 - "$payload" "$db_name" "$table_prefix" "$admin_user" "$tenant" "$blog_title" "$db_client_config" <<'PY'
import configparser
import hashlib
import json
import os
import pathlib
import re
import stat
import sys

root = pathlib.Path(sys.argv[1])
database, prefix, admin_user, tenant, blog_title, credentials_path = sys.argv[2:]
credentials = configparser.ConfigParser()
if not credentials.read(credentials_path) or 'client' not in credentials:
    raise SystemExit('private tenant client file is unavailable')
user = credentials['client'].get('user', '')
password = credentials['client'].get('password', '')
if not re.fullmatch(rf'tp_wp_{tenant}_[0-9a-f]{{16}}', database) or not re.fullmatch(rf'tu_wp_{tenant}_[0-9a-f]{{16}}', user):
    raise SystemExit('invalid disposable database identity')
if not re.fullmatch(r'[0-9a-f]{64}', password) or not re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]{0,15}', prefix) or not re.fullmatch(r'[a-z0-9_]{1,64}', admin_user):
    raise SystemExit('invalid disposable database secret or table prefix')
allowed = {'database.sql', 'wp-config.php', 'wp-content'}
seen = set()
total = 0
count = 0
for path in root.rglob('*'):
    relative = path.relative_to(root).as_posix()
    info = path.lstat()
    if relative.split('/')[0] not in allowed or not (stat.S_ISREG(info.st_mode) or stat.S_ISDIR(info.st_mode)):
        raise SystemExit('unsafe WordPress backup member')
    count += 1
    # Reserve one archive entry for manifest.json, which is written below.
    if count > 2047:
        raise SystemExit('WordPress backup exceeds the archive entry cap')
    if stat.S_ISREG(info.st_mode):
        total += info.st_size
        if info.st_size > 16 * 1024 * 1024 or total > 64 * 1024 * 1024:
            raise SystemExit('WordPress backup exceeds file or expanded-size cap')
        seen.add(relative)
if not {'database.sql', 'wp-config.php', 'wp-content/uploads/tong-restore-marker.txt'} <= seen:
    raise SystemExit('required WordPress backup members are missing')
manifest = {
    'format_version': 1,
    'tenant_id': f'tenant-{tenant}',
    'core_version': '7.1.4',
    'database_name': database,
    'database_user': user,
    'database_password': password,
    'table_prefix': prefix,
    'blog_title': blog_title,
    'admin_user': admin_user,
    'database_sha256': hashlib.sha256((root / 'database.sql').read_bytes()).hexdigest(),
    'config_sha256': hashlib.sha256((root / 'wp-config.php').read_bytes()).hexdigest(),
    'upload_marker_sha256': hashlib.sha256((root / 'wp-content/uploads/tong-restore-marker.txt').read_bytes()).hexdigest(),
}
(root / 'manifest.json').write_text(json.dumps(manifest, separators=(',', ':')) + '\n', encoding='utf-8')
os.chmod(root / 'manifest.json', 0o600)
PY

python3 - "$payload" <<'PY'
import pathlib, sys
root = pathlib.Path(sys.argv[1])
total = sum(p.stat().st_size for p in root.rglob('*') if p.is_file())
if total > 64 * 1024 * 1024:
    raise SystemExit('WordPress bundle exceeds the file archive expanded-size cap')
PY
tar -C "$payload" -czf "$work/tenant-$tenant-wordpress.tar.gz" manifest.json database.sql wp-config.php wp-content
[[ "$(stat -c '%s' "$work/tenant-$tenant-wordpress.tar.gz")" -le $((30 * 1024 * 1024)) ]]
/home/ci/tong-p1-dev/bin/tongbackup encrypt --tenant "$tenant_id" --key-file /home/ci/wrapping.key \
  --output "$artifact" < "$work/tenant-$tenant-wordpress.tar.gz"
[[ "$(stat -c '%a' "$artifact")" == 600 ]]
chown ci:ci "$artifact"
if grep -aFq "$database_marker" "$artifact" ||
   grep -aFq "$upload_marker_value" "$artifact" ||
   grep -aFq "$blog_title" "$artifact"; then
  echo 'encrypted WordPress backup contains a plaintext fixture marker' >&2
  exit 1
fi
db_password="$(python3 -c 'import configparser, sys; c=configparser.ConfigParser(); c.read(sys.argv[1]); print(c["client"]["password"])' "$db_client_config")"
if grep -aFq "$db_password" "$artifact"; then
  echo 'encrypted WordPress backup contains a plaintext database credential' >&2
  exit 1
fi
printf '%s\n' 'PASS: bounded WordPress SQL/config/wp-content bundle encrypted after source web/FPM quiescence; plaintext stays on source guest'
