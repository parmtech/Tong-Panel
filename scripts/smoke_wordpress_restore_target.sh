#!/usr/bin/env bash
# Disposable fresh guest ONLY. Plaintext WordPress data never leaves this guest.
set -Eeuo pipefail
[[ "${TONG_DISPOSABLE_WORDPRESS_RESTORE:-}" == 1 ]] || {
  echo 'WordPress restore requires the explicit disposable-guest lab gate' >&2
  exit 2
}
cd /home/ci
umask 077
key=/home/ci/wrapping.key
backup_tool=/home/ci/tongbackup
sites_test=/home/ci/sites.test
public_a=/srv/tong/tenants/tenant-a/sites/site-a/public
public_b=/srv/tong/tenants/tenant-b/sites/site-b/public
[[ -x "$backup_tool" ]] || backup_tool=/home/ci/tong-p1-dev/bin/tongbackup
[[ -x "$sites_test" ]] || sites_test=/home/ci/tong-p1-dev/tests/sites.test
test -x "$backup_tool"
test -x "$sites_test"
test -f "$key"
# Bind cleanup records to this invocation, including failure before CREATE.
cleanup_token="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
[[ "$cleanup_token" =~ ^[0-9a-f]{64}$ ]]
for tenant in a b; do
  test ! -e "/home/ci/wordpress-restore-identifiers-$tenant.json"
  test ! -L "/home/ci/wordpress-restore-identifiers-$tenant.json"
done
cleanup() {
  status=$?
  trap - EXIT
  set +e
  sudo nginx -s quit -p /etc/nginx/ -c /home/ci/wp-restore-nginx.conf >/dev/null 2>&1
  if [[ -s /run/tong/wp-restore-fpm.pid ]]; then
    sudo kill -TERM "$(sudo cat /run/tong/wp-restore-fpm.pid)" >/dev/null 2>&1
  fi
  cleanup_status=0
  TONG_WORDPRESS_RESTORE_CLEANUP_TOKEN="$cleanup_token" python3 <<'PY'
import json, os, pathlib, re, stat, subprocess
for tenant in ('a', 'b'):
    path = pathlib.Path(f'/home/ci/wordpress-restore-identifiers-{tenant}.json')
    if not path.exists():
        continue
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600 or info.st_size > 4096:
        raise SystemExit('unsafe restore cleanup identity file')
    data = json.loads(path.read_text())
    if (set(data) != {'database', 'user', 'database_created', 'user_created', 'cleanup_token'} or
        not re.fullmatch(fr'tp_wp_{tenant}_[0-9a-f]{{16}}', data['database']) or
        not re.fullmatch(fr'tu_wp_{tenant}_[0-9a-f]{{16}}', data['user']) or
        type(data['database_created']) is not bool or type(data['user_created']) is not bool):
        raise SystemExit('restore cleanup identity is outside disposable tenant namespace')
    if data['cleanup_token'] != os.environ['TONG_WORDPRESS_RESTORE_CLEANUP_TOKEN']:
        raise SystemExit('restore cleanup identity belongs to another invocation')
    statement = ''
    if data['user_created']:
        statement += "DROP USER IF EXISTS '%s'@'localhost';\n" % data['user']
    if data['database_created']:
        statement += "DROP DATABASE IF EXISTS `%s`;\n" % data['database']
    if statement:
        subprocess.run(['sudo', 'mariadb', '--protocol=socket', '-uroot'], input=statement.encode(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True, timeout=30)
PY
  cleanup_status=$?
  rm -f -- "$key" \
    /home/ci/tenant-a-wordpress.backup.tpbk /home/ci/tenant-b-wordpress.backup.tpbk \
    /home/ci/wordpress-restore-a.tar.gz /home/ci/wordpress-restore-b.tar.gz \
    /home/ci/wordpress-restore-identifiers-a.json /home/ci/wordpress-restore-identifiers-b.json \
    /home/ci/wp-restore-tenant-a.cnf /home/ci/wp-restore-tenant-b.cnf \
    /home/ci/wp-wrong-key-a /home/ci/wp-wrong-key-b \
    /home/ci/wp-wrong-key-a.tar.gz /home/ci/wp-wrong-key-b.tar.gz \
    /home/ci/wp-wrong-tenant-a.tar.gz /home/ci/wp-wrong-tenant-b.tar.gz
  sudo rm -f -- /home/ci/wp-restore-nginx.conf /home/ci/wp-restore-fpm.conf
  if [[ "$status" == 0 && "$cleanup_status" != 0 ]]; then
    echo 'restored WordPress SQL fixture cleanup failed' >&2
    status=1
  fi
  exit "$status"
}
trap cleanup EXIT
chmod 0600 "$key"
sudo apt-get update
sudo apt-get install -y --no-install-recommends nginx php-fpm php-cli php-mysql mariadb-server curl
sudo systemctl start mariadb
sudo install -d -o ci -g ci -m 0755 "$public_a" "$public_b"

restore_tenant() {
  local tenant="$1" tenant_id="tenant-$1" other_tenant="tenant-$2"
  local backup="/home/ci/tenant-$1-wordpress.backup.tpbk"
  local bundle="/home/ci/wordpress-restore-$1.tar.gz"
  local identifiers="/home/ci/wordpress-restore-identifiers-$1.json"
  local public="/srv/tong/tenants/tenant-$1/sites/site-$1/public"
  local wrong_tenant_output="/home/ci/wp-wrong-tenant-$1.tar.gz"
  local wrong_key="/home/ci/wp-wrong-key-$1"
  local wrong_key_output="/home/ci/wp-wrong-key-$1.tar.gz"
  test -f "$backup"
  test ! -e "$bundle"
  test ! -e "$identifiers"
  test ! -e "$public/wordpress"
  chmod 0600 "$backup"
  [[ "$(stat -c '%s' "$backup")" -le $((34 * 1024 * 1024)) ]]

  # Authentication must finish before any site tree or database is provisioned.
  if "$backup_tool" decrypt --tenant "$other_tenant" --key-file "$key" --output "$wrong_tenant_output" < "$backup" >/dev/null 2>&1; then
    echo "WordPress backup for $tenant_id was accepted as $other_tenant" >&2
    exit 1
  fi
  test ! -e "$wrong_tenant_output"
  head -c 32 /dev/urandom > "$wrong_key"
  chmod 0600 "$wrong_key"
  if "$backup_tool" decrypt --tenant "$tenant_id" --key-file "$wrong_key" --output "$wrong_key_output" < "$backup" >/dev/null 2>&1; then
    echo "WordPress backup for $tenant_id accepted the wrong wrapping key" >&2
    exit 1
  fi
  test ! -e "$wrong_key_output"
  test ! -e "$public/wordpress"
  TONG_WORDPRESS_RESTORE_TENANT="$1" TONG_WORDPRESS_RESTORE_ROOT="$public" TONG_WORDPRESS_RESTORE_BUNDLE="$bundle" \
    "$backup_tool" decrypt --tenant "$tenant_id" --key-file "$key" --output "$bundle" < "$backup"
  [[ "$(stat -c '%a' "$bundle")" == 600 ]]
  TONG_WORDPRESS_RESTORE_CLEANUP_TOKEN="$cleanup_token" TONG_WORDPRESS_RESTORE_TENANT="$1" TONG_WORDPRESS_RESTORE_ROOT="$public" TONG_WORDPRESS_RESTORE_BUNDLE="$bundle" \
    "$sites_test" -test.run '^TestRestoreWordPressBackupForCleanGuest$' -test.v -test.timeout=5m
  test ! -e "$bundle"
  test -f "$public/wordpress/wp-config.php"
}
restore_tenant a b
restore_tenant b a

# Reuse the reviewed renderer; each tenant serves its own restored WordPress tree.
TONG_TWO_TENANT_SITE_PREVIEW_DIR=/home/ci/wp-restore-preview \
  "$sites_test" -test.run '^TestWriteTwoTenantSitePreviewsForCleanVM$' -test.timeout=1m
mapfile -t pool_users < <(awk -F ' = ' '/^user = / { print $2 }' /home/ci/wp-restore-preview/php-fpm-pools.conf)
[[ "${#pool_users[@]}" == 2 && "${pool_users[0]}" != "${pool_users[1]}" ]]
# Phase 1 -- create BOTH pool users (and their run dirs) before any check
# runs as either of them. The cross-user check in phase 2 runs sudo as the
# OTHER tenant's pool user, so no check may run until both users exist.
for index in 0 1; do
  pool_user="${pool_users[$index]}"
  [[ "$pool_user" =~ ^[a-z_][a-z0-9_]*$ ]]
  if ! id -u "$pool_user" >/dev/null 2>&1; then
    sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$pool_user"
  fi
  if [[ "$index" == 0 ]]; then tenant=a; else tenant=b; fi
  sudo install -d -m 0755 "/run/tong/php/tenant-$tenant"
  sudo install -d -o "$pool_user" -g "$pool_user" -m 0700 "/srv/tong/tenants/tenant-$tenant/run/site-$tenant/tmp" "/srv/tong/tenants/tenant-$tenant/run/site-$tenant/sessions"
done
# Phase 2 -- per-tenant checks. Both pool users exist by now, so the
# cross-user check below may run sudo as either tenant's pool user.
# (Run 47283821406 failed here when the phases were merged: iteration 0
# ran sudo as pool_users[1] before iteration 1 had created it.)
for index in 0 1; do
  pool_user="${pool_users[$index]}"
  if [[ "$index" == 0 ]]; then tenant=a; else tenant=b; fi
  wordpress_root="/srv/tong/tenants/tenant-$tenant/sites/site-$tenant/public/wordpress"
  sudo chown -R "$pool_user:$pool_user" "$wordpress_root"
  sudo find "$wordpress_root" -type d -exec chmod 0755 {} +
  sudo find "$wordpress_root" -type f ! -name wp-config.php -exec chmod 0644 {} +
  sudo chmod 0600 "$wordpress_root/wp-config.php"
  sudo -u www-data test -r "$wordpress_root/readme.html"
  sudo -u www-data test ! -r "$wordpress_root/wp-config.php"
  other_index=$((1-index))
  sudo -u "${pool_users[$other_index]}" test ! -r "$wordpress_root/wp-config.php"

  # Lab-only controls are deliberately reintroduced, not copied as app backup data.
  sudo install -d -o "$pool_user" -g "$pool_user" -m 0700 "$wordpress_root/wp-content/mu-plugins"
  sudo tee "$wordpress_root/wp-content/mu-plugins/tong-lab-isolation.php" >/dev/null <<'PHP'
<?php
if (!defined('DISABLE_WP_CRON')) define('DISABLE_WP_CRON', true);
if (!defined('WP_HTTP_BLOCK_EXTERNAL')) define('WP_HTTP_BLOCK_EXTERNAL', true);
add_filter('pre_wp_mail', static function () { return true; });
PHP
  sudo chown "$pool_user:$pool_user" "$wordpress_root/wp-content/mu-plugins/tong-lab-isolation.php"
  sudo chmod 0644 "$wordpress_root/wp-content/mu-plugins/tong-lab-isolation.php"
done
sudo install -d -o "${pool_users[1]}" -g "${pool_users[1]}" -m 0755 /srv/tong/tenants/tenant-b/sites/site-b/public
printf '%s\n' 'fresh-restore-tenant-b-static' | sudo tee /srv/tong/tenants/tenant-b/sites/site-b/public/index.html >/dev/null
sudo chmod 0644 /srv/tong/tenants/tenant-b/sites/site-b/public/index.html
cat > /home/ci/wp-restore-fpm.conf <<'FPM'
[global]
daemonize = yes
pid = /run/tong/wp-restore-fpm.pid
error_log = /tmp/tong-wp-restore-fpm.log
include = /home/ci/wp-restore-preview/php-fpm-pools.conf
FPM
fpm_bin="$(command -v php-fpm || true)"
if [[ -z "$fpm_bin" ]]; then
  for candidate in /usr/sbin/php-fpm[0-9]*; do
    if [[ -x "$candidate" ]]; then fpm_bin="$candidate"; break; fi
  done
fi
test -n "$fpm_bin"
sudo "$fpm_bin" -t -y /home/ci/wp-restore-fpm.conf
sudo "$fpm_bin" -D -y /home/ci/wp-restore-fpm.conf
for _ in {1..30}; do
  [[ -S /run/tong/php/tenant-a/site-a.sock && -S /run/tong/php/tenant-b/site-b.sock ]] && break
  sleep 1
done
test -S /run/tong/php/tenant-a/site-a.sock
test -S /run/tong/php/tenant-b/site-b.sock
sudo systemctl stop nginx
cat > /home/ci/wp-restore-nginx.conf <<'NGINX'
user www-data;
worker_processes 1;
pid /run/tong/wp-restore-nginx.pid;
error_log /tmp/tong-wp-restore-nginx.log;
events { worker_connections 64; }
http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;
    include /home/ci/wp-restore-preview/nginx-sites.conf;
}
NGINX
sudo nginx -t -p /etc/nginx/ -c /home/ci/wp-restore-nginx.conf
sudo nginx -p /etc/nginx/ -c /home/ci/wp-restore-nginx.conf
homepage_a="$(curl --silent --show-error --fail --max-time 30 --resolve tenant-a.example.test:80:127.0.0.1 http://tenant-a.example.test/wordpress/)"
[[ "$homepage_a" == *'Tong Tenant Alpha Lab'* && "$homepage_a" != *'Tong Tenant Beta Lab'* ]]
homepage_b="$(curl --silent --show-error --fail --max-time 30 --resolve tenant-b.example.test:80:127.0.0.1 http://tenant-b.example.test/wordpress/)"
[[ "$homepage_b" == *'Tong Tenant Beta Lab'* && "$homepage_b" != *'Tong Tenant Alpha Lab'* ]]
upload_a="$(curl --silent --show-error --fail --max-time 30 --resolve tenant-a.example.test:80:127.0.0.1 http://tenant-a.example.test/wordpress/wp-content/uploads/tong-restore-marker.txt)"
[[ "$upload_a" == private-wp-restore-upload-tenant-a-v1 ]]
upload_b="$(curl --silent --show-error --fail --max-time 30 --resolve tenant-b.example.test:80:127.0.0.1 http://tenant-b.example.test/wordpress/wp-content/uploads/tong-restore-marker.txt)"
[[ "$upload_b" == private-wp-restore-upload-tenant-b-v1 ]]
fallback="$(curl --silent --show-error --fail --max-time 30 --resolve tenant-b.example.test:80:127.0.0.1 http://tenant-b.example.test/)"
[[ "$fallback" == fresh-restore-tenant-b-static ]]
wp_db_a="$(python3 -c 'import json; print(json.load(open("/home/ci/wordpress-restore-identifiers-a.json"))["database"])')"
wp_db_b="$(python3 -c 'import json; print(json.load(open("/home/ci/wordpress-restore-identifiers-b.json"))["database"])')"
if mariadb --defaults-extra-file=/home/ci/wp-restore-tenant-a.cnf "$wp_db_b" --batch --skip-column-names -e 'SELECT option_value FROM tenant_b_options WHERE option_name="blogname"' >/dev/null 2>&1; then
  echo 'restored WordPress tenant A database user unexpectedly read tenant B data' >&2
  exit 1
fi
if mariadb --defaults-extra-file=/home/ci/wp-restore-tenant-b.cnf "$wp_db_a" --batch --skip-column-names -e 'SELECT option_value FROM tenant_a_options WHERE option_name="blogname"' >/dev/null 2>&1; then
  echo 'restored WordPress tenant B database user unexpectedly read tenant A data' >&2
  exit 1
fi
for tenant in a b; do
  if mariadb --defaults-extra-file="/home/ci/wp-restore-tenant-$tenant.cnf" mysql --batch --skip-column-names -e 'SELECT User FROM user LIMIT 1' >/dev/null 2>&1; then
    echo "restored WordPress tenant $tenant database user unexpectedly read privileged database data" >&2
    exit 1
  fi
done
printf '%s\n' 'PASS: both tenant-bound encrypted WordPress bundles restored on a fresh guest; distinct homepages/uploads, cross-tenant file and database access denied'
