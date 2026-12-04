#!/usr/bin/env bash
set -Eeuo pipefail
: "${VM_DISTRO:?}"
: "${VM_IMAGE_URL:?}"
: "${VM_CHECKSUM_ALGORITHM:?}"
: "${VM_IMAGE_CHECKSUM:?}"
: "${VM_EXPECTED_ID:?}"
: "${VM_EXPECTED_VERSION:?}"
: "${VM_RUNNER_TEMP:?}"
# Before traps exist, bound native diagnostics and preserve mktemp's status.
preflight_line=$((LINENO + 1))
if work="$(mktemp -d "$VM_RUNNER_TEMP/tong-clean-vm.XXXXXX" 2>/dev/null)"; then
  :
else
  status=$?
  printf '::error::clean_vm failure_stage=runner_preflight line=%d status=%d serial_console=withheld\n' \
    "$preflight_line" "$status" || true
  exit "$status"
fi
port=2222
pidfile="$work/qemu.pid"
serial="$work/serial.log"
vm_stage=runner_preflight
vm_failure_line=0
host_fail() {
  local status="$1" line="$2"
  vm_failure_line="$line"
  exit "$status"
}
cleanup() {
  status=$?
  cleanup_status=0
  trap - EXIT ERR
  cleanup_line=0
  if [[ -f "$pidfile" ]]; then
    cleanup_line=$((LINENO + 1))
    if pid="$(cat "$pidfile" 2>/dev/null)"; then
      kill "$pid" 2>/dev/null || true
      for _ in {1..20}; do
        kill -0 "$pid" 2>/dev/null || break
        sleep_line=$((LINENO + 1))
        if sleep 0.25 2>/dev/null; then :; else
          cleanup_status=$?
          cleanup_line=$sleep_line
          break
        fi
      done
    else
      cleanup_status=$?
    fi
  fi
  if [[ $status -ne 0 ]]; then
    failure_stage="${vm_stage:-unknown}"
    case "$failure_stage" in
      runner_preflight|source_guest_boot|source_guest_setup|source_guest_tests|ciphertext_staging|source_guest_shutdown|restore_guest_boot|restore_guest_setup|restore_guest_restore|cleanup) ;;
      *) failure_stage=unknown ;;
    esac
    failure_line="${vm_failure_line:-0}"
    [[ "$failure_line" =~ ^[0-9]+$ ]] || failure_line=0
    # Cloud images can write host private keys and other secrets to their
    # console. Never copy any serial content to CI, even a filtered tail:
    # a tail can begin inside a key block and arbitrary lines can hold secrets.
    # Only fixed phase labels and numeric shell metadata are reported.
    printf '::error::clean_vm failure_stage=%s line=%d status=%d serial_console=withheld\n' \
      "$failure_stage" "$failure_line" "$status" || true
  fi
  remove_line=$((LINENO + 1))
  if rm -rf "$work" 2>/dev/null; then
    :
  else
    remove_status=$?
    if [[ $cleanup_status -eq 0 ]]; then
      cleanup_status=$remove_status
      cleanup_line=$remove_line
    fi
  fi
  if [[ $status -eq 0 && $cleanup_status -ne 0 ]]; then
    printf '::error::clean_vm failure_stage=cleanup line=%d status=%d serial_console=withheld\n' \
      "$cleanup_line" "$cleanup_status" || true
  fi
  if [[ $status -ne 0 ]]; then exit "$status"; fi
  exit "$cleanup_status"
}
trap cleanup EXIT
trap 'status=$?; vm_failure_line=$LINENO; trap - ERR; exit "$status"' ERR
extract_guest_scripts() {
  awk '
    /^cat > .*guest-check\.sh.*<<.GUEST.$/ { if (inside) exit 1; inside=1; delimiter="GUEST"; starts++; next }
    /^cat > .*restore-check\.sh.*<<.RESTORE.$/ { if (inside) exit 1; inside=1; delimiter="RESTORE"; starts++; next }
    inside && $0 == delimiter { inside=0; closed++; print ""; next }
    inside { print }
    END { if (inside || starts != 2 || closed != 2) exit 1 }
  ' "$1"
}
# Validate both generated guest scripts before starting QEMU. Keeping this
# preflight here catches quoting or heredoc damage in this nested Bash program
# without paying for a full VM boot.
extract_guest_scripts "$0" 2>/dev/null > "$work/guest-scripts.syntax.sh"
bash -n "$work/guest-scripts.syntax.sh" 2>/dev/null
vm_stage=runner_preflight
if ! update_output="$(sudo apt-get update 2>&1)"; then
  printf '%s\n' "$update_output" >&2
  if ! grep -Fq 'Failed to fetch https://packages.microsoft.com/' <<<"$update_output" ||
     grep -E '^(Err:|E: Failed to fetch)' <<<"$update_output" | grep -v 'packages.microsoft.com' >/dev/null; then
    echo "apt update failed outside the optional Microsoft package feed" >&2
    host_fail 1 "$LINENO"
  fi
  mapfile -t microsoft_sources < <(sudo grep -RIlF -- 'packages.microsoft.com' /etc/apt/sources.list /etc/apt/sources.list.d 2>/dev/null || true)
  if [[ "${#microsoft_sources[@]}" -eq 0 ]]; then
    echo "Microsoft package feed failed but its source file could not be identified" >&2
    host_fail 1 "$LINENO"
  fi
  for source in "${microsoft_sources[@]}"; do
    sudo mv "$source" "$source.disabled-for-clean-vm"
  done
  sudo apt-get update
else
  printf '%s\n' "$update_output"
fi
sudo apt-get install -y --no-install-recommends qemu-system-x86 qemu-utils cloud-image-utils openssh-client curl ca-certificates
base="$work/base-image"
disk="$work/guest.qcow2"
seed="$work/seed.iso"
key="$work/ci_ed25519"
curl --fail --location --retry 3 --output "$base" "$VM_IMAGE_URL"
bash scripts/verify_vm_image_checksum.sh "$VM_CHECKSUM_ALGORITHM" "$VM_IMAGE_CHECKSUM" "$base"
ssh-keygen -q -t ed25519 -N "" -f "$key"
pub="$(cat "$key.pub")"
cat > "$work/user-data" <<EOF
#cloud-config
users:
  - name: ci
    gecos: Tong disposable VM check
    sudo: ALL=(ALL) NOPASSWD:ALL
    lock_passwd: true
    shell: /bin/bash
    ssh_authorized_keys:
      - $pub
ssh_pwauth: false
disable_root: true
EOF
cat > "$work/meta-data" <<EOF
instance-id: tong-$VM_DISTRO-$(date +%s)
local-hostname: tong-$VM_DISTRO
EOF
vm_stage=source_guest_boot
cloud-localds "$seed" "$work/user-data" "$work/meta-data"
qemu-img create -q -f qcow2 -F qcow2 -b "$base" "$disk" 8G
qemu-system-x86_64 -machine accel=tcg -cpu max -m 2048 -smp 2 -daemonize -pidfile "$pidfile" -serial "file:$serial" -monitor none -display none -drive "file=$disk,if=virtio,format=qcow2" -drive "file=$seed,if=virtio,format=raw,readonly=on" -netdev "user,id=net0,hostfwd=tcp:127.0.0.1:$port-:22" -device virtio-net-pci,netdev=net0
ssh_opts=(-i "$key" -p "$port" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=4)
scp_opts=(-i "$key" -P "$port" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null)
guest="ci@127.0.0.1"
ready=false
for _ in {1..60}; do
  if ssh "${ssh_opts[@]}" "$guest" true >/dev/null 2>&1; then ready=true; break; fi
  if ! kill -0 "$(cat "$pidfile")" 2>/dev/null; then echo "QEMU exited before SSH"; host_fail 1 "$LINENO"; fi
  sleep 5
done
[[ "$ready" == true ]] || { echo "Timed out waiting for clean VM SSH"; host_fail 1 "$LINENO"; }
vm_stage=source_guest_setup
# shellcheck source=scripts/vm_startup_transport.sh
source scripts/vm_startup_transport.sh
retry_guest_scp() {
  for attempt in {1..12}; do
    if scp "${scp_opts[@]}" "$@"; then return 0; fi
    echo "SCP attempt $attempt interrupted during guest startup; retrying" >&2
    sleep 5
  done
  echo "SCP transfer did not recover after guest startup" >&2
  return 1
}
# cloud-init can restart sshd after its initial key becomes reachable. Retry the
# wait command and file transfers across that expected one-time disconnect.
retry_guest_ssh "cloud-init status --wait"
retry_guest_scp "$VM_RUNNER_TEMP/tong-p1-UNSIGNED-dev-linux-amd64.tar.gz" "$VM_RUNNER_TEMP/SHA256SUMS" "$guest:/home/ci/"
retry_guest_scp "$VM_RUNNER_TEMP/tong-package-lab/tong-panel-dev-v1.deb" "$VM_RUNNER_TEMP/tong-package-lab/tong-panel-dev-v2.deb" "$VM_RUNNER_TEMP/tong-package-lab/PACKAGES.SHA256SUMS" "$guest:/home/ci/"
retry_guest_scp scripts/smoke_p1.py scripts/smoke_environment.py "$guest:/home/ci/"
retry_guest_scp scripts/p2_package_install_vm.sh "$guest:/home/ci/p2_package_install_vm.sh"
retry_guest_scp scripts/probe_https_isolation.py "$guest:/home/ci/probe_https_isolation.py"

retry_guest_scp scripts/run_dpkg_labs.py "$guest:/home/ci/run_dpkg_labs.py"
retry_guest_scp scripts/test_dpkg_failure_recovery_lab.py "$guest:/home/ci/test_dpkg_failure_recovery_lab.py"
retry_guest_scp scripts/test_dpkg_crash_recovery_lab.py "$guest:/home/ci/test_dpkg_crash_recovery_lab.py"
retry_guest_scp scripts/test_backup_verify_cli.py "$guest:/home/ci/test_backup_verify_cli.py"
retry_guest_scp scripts/test_backup_export_site_cli.py "$guest:/home/ci/test_backup_export_site_cli.py"
retry_guest_scp scripts/test_backup_restore_site_lab_cli.py "$guest:/home/ci/test_backup_restore_site_lab_cli.py"
retry_guest_scp scripts/test_backup_verify_site_cli.py "$guest:/home/ci/test_backup_verify_site_cli.py"
retry_guest_scp scripts/test_backup_inspect_restore_lab_cli.py "$guest:/home/ci/test_backup_inspect_restore_lab_cli.py"
retry_guest_scp scripts/smoke_wordpress_backup_source.sh "$guest:/home/ci/smoke_wordpress_backup_source.sh"
cat > "$work/guest-check.sh" <<'GUEST'
#!/usr/bin/env bash
set -Eeuo pipefail
smoke_stage=guest_setup
report_guest_failure() {
  local status="$1" line="$2" stage="${smoke_stage:-unknown}"
  case "$stage" in
    guest_setup|fpm_identity|site_runtime|https_isolation|acme_challenge_runtime|hidden_path|install_preflight|mariadb_isolation|encrypted_backup_restore|wordpress_backup_restore|p1_smoke|doctor|package_lifecycle) ;;
    *) stage=unknown ;;
  esac
  printf '::error::clean_guest failure_stage=%s line=%d status=%d\n' "$stage" "$line" "$status" >&2 || true
}
fail_guest() {
  local status="$1" line="$2"
  report_guest_failure "$status" "$line"
  exit "$status"
}
# Never print command source: it can include complete credential heredocs.
trap 'guest_status=$?; guest_line=$LINENO; trap - ERR; report_guest_failure "$guest_status" "$guest_line"; exit "$guest_status"' ERR
test "$(id -u)" -ne 0
test "$(uname -m)" = x86_64
. /etc/os-release
test "$ID" = "$1"
test "$VERSION_ID" = "$2"
printf 'Clean guest: %s (%s), uid=%s\n' "$PRETTY_NAME" "$VERSION_ID" "$(id -u)"
cd /home/ci
# This test runs unprivileged with a private dpkg database/root and inert hooks.
# It never uses the guest's real apt/dpkg database or installs Tong Panel.
TONG_DISPOSABLE_DPKG_LAB=1 python3 /home/ci/run_dpkg_labs.py failure
TONG_DISPOSABLE_DPKG_LAB=1 python3 /home/ci/run_dpkg_labs.py crash
sha256sum -c SHA256SUMS
tar -xzf tong-p1-UNSIGNED-dev-linux-amd64.tar.gz
test -x tong-p1-dev/bin/tongd
test -x tong-p1-dev/bin/tongctl
test -x tong-p1-dev/bin/tongbackup
python3 /home/ci/test_backup_verify_cli.py /home/ci/tong-p1-dev/bin/tongbackup
python3 /home/ci/test_backup_export_site_cli.py /home/ci/tong-p1-dev/bin/tongbackup
python3 /home/ci/test_backup_restore_site_lab_cli.py /home/ci/tong-p1-dev/bin/tongbackup
python3 /home/ci/test_backup_verify_site_cli.py /home/ci/tong-p1-dev/bin/tongbackup
python3 /home/ci/test_backup_inspect_restore_lab_cli.py /home/ci/tong-p1-dev/bin/tongbackup
test -x tong-p1-dev/tests/files.test
test -x tong-p1-dev/tests/api.test
test -x tong-p1-dev/tests/sites.test
grep -q 'UNSIGNED DEVELOPER PREVIEW ONLY' tong-p1-dev/DO_NOT_INSTALL.txt
./tong-p1-dev/tests/files.test -test.v -test.timeout=4m
./tong-p1-dev/tests/api.test -test.v -test.timeout=4m
./tong-p1-dev/tests/sites.test -test.v -test.timeout=4m
TONG_TEST_PINNED_WORDPRESS_RELEASE=1 ./tong-p1-dev/tests/sites.test -test.run '^TestPinnedWordPressCoreReleaseOnCleanGuest$' -test.timeout=5m
sudo apt-get update
sudo apt-get install -y --no-install-recommends nginx php-fpm php-cli php-mysql mariadb-server curl
command -v php >/dev/null
./tong-p1-dev/tests/sites.test -test.run '^TestWordPressDatabaseConfigParsesWithPHP$' -test.timeout=1m
sudo systemctl start mariadb
bash ./tong-p1-dev/tests/nginx-config-rollback.sh
TONG_NGINX_PREVIEW_PATH=/home/ci/nginx-site.conf ./tong-p1-dev/tests/sites.test -test.run '^TestRenderNginxVhostRequiresVerifiedCanonicalDomains$' -test.timeout=1m
TONG_PHP_FPM_PREVIEW_PATH=/home/ci/php-fpm-pool.conf ./tong-p1-dev/tests/sites.test -test.run '^TestRenderPHPFPMPoolRequiresVerifiedIsolatedSite$' -test.timeout=1m
cat > /home/ci/php-fpm-test.conf <<'FPM'
[global]
daemonize = no
error_log = /tmp/tong-php-fpm-test.log
include = /home/ci/php-fpm-pool.conf
FPM
fpm_bin="$(command -v php-fpm || true)"
if [[ -z "$fpm_bin" ]]; then
  for candidate in /usr/sbin/php-fpm[0-9]*; do
    if [[ -x "$candidate" ]]; then fpm_bin="$candidate"; break; fi
  done
fi
test -n "$fpm_bin"
pool_user="$(awk -F ' = ' '/^user = / { print $2; exit }' /home/ci/php-fpm-pool.conf)"
pool_group="$(awk -F ' = ' '/^group = / { print $2; exit }' /home/ci/php-fpm-pool.conf)"
test -n "$pool_user"
test "$pool_user" = "$pool_group"
# This account exists only in the disposable guest so FPM can load its pool.
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$pool_user"
sudo "$fpm_bin" -t -y /home/ci/php-fpm-test.conf
cat > /home/ci/nginx-test.conf <<'NGINX'
worker_processes 1;
pid /tmp/tong-nginx-test.pid;
error_log stderr;
events { worker_connections 64; }
http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;
    include /home/ci/nginx-site.conf;
}
NGINX
sudo nginx -t -p /etc/nginx/ -c /home/ci/nginx-test.conf
TONG_TWO_TENANT_SITE_PREVIEW_DIR=/home/ci/site-e2e ./tong-p1-dev/tests/sites.test -test.run '^TestWriteTwoTenantSitePreviewsForCleanVM$' -test.timeout=1m
awk -F ' = ' '/^user = / { print $2 }' /home/ci/site-e2e/php-fpm-pools.conf > /home/ci/site-e2e/pool-users.txt
test "$(wc -l < /home/ci/site-e2e/pool-users.txt)" -eq 2
pool_user_a="$(sed -n '1p' /home/ci/site-e2e/pool-users.txt)"
pool_user_b="$(sed -n '2p' /home/ci/site-e2e/pool-users.txt)"
test -n "$pool_user_a"
test -n "$pool_user_b"
test "$pool_user_a" != "$pool_user_b"
while IFS= read -r pool_user; do
  if ! id -u "$pool_user" >/dev/null 2>&1; then
    sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$pool_user"
  fi
done < /home/ci/site-e2e/pool-users.txt
sudo install -d -m 0755 /run/tong/php/tenant-a /run/tong/php/tenant-b
sudo install -d -o "$pool_user_a" -g "$pool_user_a" -m 0755 /srv/tong/tenants/tenant-a/sites/site-a/public
sudo install -d -o "$pool_user_b" -g "$pool_user_b" -m 0755 /srv/tong/tenants/tenant-b/sites/site-b/public
sudo install -d -o "$pool_user_a" -g "$pool_user_a" -m 0700 /srv/tong/tenants/tenant-a/run/site-a/tmp /srv/tong/tenants/tenant-a/run/site-a/sessions
sudo install -d -o "$pool_user_b" -g "$pool_user_b" -m 0700 /srv/tong/tenants/tenant-b/run/site-b/tmp /srv/tong/tenants/tenant-b/run/site-b/sessions
wp_db_a="tp_wp_a_$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
wp_db_b="tp_wp_b_$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
wp_user_a="tu_wp_a_$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
wp_user_b="tu_wp_b_$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
wp_password_a="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
wp_password_b="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
wp_admin_a="tong_admin_a_$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
wp_admin_b="tong_admin_b_$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
wp_admin_password_a="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
wp_admin_password_b="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
wp_db_a_created=false
wp_db_b_created=false
wp_user_a_created=false
wp_user_b_created=false
cleanup_wp_lab() {
  # Deletion authority comes only from a successful CREATE in this invocation.
  if [[ "$wp_user_a_created" == true ]]; then
    sudo mariadb --protocol=socket -uroot -e "DROP USER IF EXISTS '$wp_user_a'@'localhost'" >/dev/null 2>&1 || true
  fi
  if [[ "$wp_user_b_created" == true ]]; then
    sudo mariadb --protocol=socket -uroot -e "DROP USER IF EXISTS '$wp_user_b'@'localhost'" >/dev/null 2>&1 || true
  fi
  if [[ "$wp_db_a_created" == true ]]; then
    sudo mariadb --protocol=socket -uroot -e "DROP DATABASE IF EXISTS \`$wp_db_a\`" >/dev/null 2>&1 || true
  fi
  if [[ "$wp_db_b_created" == true ]]; then
    sudo mariadb --protocol=socket -uroot -e "DROP DATABASE IF EXISTS \`$wp_db_b\`" >/dev/null 2>&1 || true
  fi
  rm -f /home/ci/wp-tenant-a.cnf /home/ci/wp-tenant-b.cnf /home/ci/wp-tenant-a.json /home/ci/wp-tenant-b.json /home/ci/wordpress-backup-source-quiesced
  # Leave tenant-owned content to disposable-overlay teardown: cleanup must
  # never traverse a rejected wp-content/mu-plugins symlink.
  sudo rm -f /srv/tong/tenants/tenant-a/run/site-a/wp-install.json /srv/tong/tenants/tenant-b/run/site-b/wp-install.json /srv/tong/tenants/tenant-a/run/site-a/wp-install-lab.php /srv/tong/tenants/tenant-b/run/site-b/wp-install-lab.php /home/ci/wp-install-lab.php /home/ci/wp-install-a.log /home/ci/wp-install-b.log
}
trap cleanup_wp_lab EXIT
sudo mariadb --protocol=socket -uroot -e "CREATE DATABASE \`$wp_db_a\`"
wp_db_a_created=true
sudo mariadb --protocol=socket -uroot -e "CREATE DATABASE \`$wp_db_b\`"
wp_db_b_created=true
sudo mariadb --protocol=socket -uroot <<SQL
CREATE USER '$wp_user_a'@'localhost' IDENTIFIED BY '$wp_password_a';
SQL
wp_user_a_created=true
sudo mariadb --protocol=socket -uroot <<SQL
CREATE USER '$wp_user_b'@'localhost' IDENTIFIED BY '$wp_password_b';
SQL
wp_user_b_created=true
sudo mariadb --protocol=socket -uroot <<SQL
GRANT ALL PRIVILEGES ON \`$wp_db_a\`.* TO '$wp_user_a'@'localhost';
GRANT ALL PRIVILEGES ON \`$wp_db_b\`.* TO '$wp_user_b'@'localhost';
CREATE TABLE \`$wp_db_a\`.tong_lab_marker (value VARCHAR(32) NOT NULL);
CREATE TABLE \`$wp_db_b\`.tong_lab_marker (value VARCHAR(32) NOT NULL);
INSERT INTO \`$wp_db_a\`.tong_lab_marker VALUES ('tenant-a-db');
INSERT INTO \`$wp_db_b\`.tong_lab_marker VALUES ('tenant-b-db');
SQL
umask 077
cat > /home/ci/wp-tenant-a.cnf <<EOF
[client]
user=$wp_user_a
password=$wp_password_a
host=localhost
protocol=socket
EOF
cat > /home/ci/wp-tenant-b.cnf <<EOF
[client]
user=$wp_user_b
password=$wp_password_b
host=localhost
protocol=socket
EOF
printf '{"Name":"%s","User":"%s","Password":"%s","Host":"localhost","TablePrefix":"tenant_a_"}\n' "$wp_db_a" "$wp_user_a" "$wp_password_a" > /home/ci/wp-tenant-a.json
printf '{"Name":"%s","User":"%s","Password":"%s","Host":"localhost","TablePrefix":"tenant_b_"}\n' "$wp_db_b" "$wp_user_b" "$wp_password_b" > /home/ci/wp-tenant-b.json
chmod 0600 /home/ci/wp-tenant-a.cnf /home/ci/wp-tenant-b.cnf /home/ci/wp-tenant-a.json /home/ci/wp-tenant-b.json
sudo chown ci:ci /srv/tong/tenants/tenant-a/sites/site-a/public /srv/tong/tenants/tenant-b/sites/site-b/public
TONG_WORDPRESS_RUNTIME_ROOT=/srv/tong/tenants/tenant-a/sites/site-a/public TONG_WORDPRESS_RUNTIME_CREDENTIALS=/home/ci/wp-tenant-a.json TONG_WORDPRESS_RUNTIME_INSTALL=1 ./tong-p1-dev/tests/sites.test -test.run '^TestPrepareWordPressRuntimeForCleanVM$' -test.timeout=5m
sudo rm -f /srv/tong/tenants/tenant-a/sites/site-a/public/wordpress/wp-config.php
sudo cp -a /srv/tong/tenants/tenant-a/sites/site-a/public/wordpress /srv/tong/tenants/tenant-b/sites/site-b/public/wordpress
TONG_WORDPRESS_RUNTIME_ROOT=/srv/tong/tenants/tenant-b/sites/site-b/public TONG_WORDPRESS_RUNTIME_CREDENTIALS=/home/ci/wp-tenant-b.json ./tong-p1-dev/tests/sites.test -test.run '^TestPrepareWordPressRuntimeForCleanVM$' -test.timeout=1m
TONG_WORDPRESS_RUNTIME_ROOT=/srv/tong/tenants/tenant-a/sites/site-a/public TONG_WORDPRESS_RUNTIME_CREDENTIALS=/home/ci/wp-tenant-a.json ./tong-p1-dev/tests/sites.test -test.run '^TestPrepareWordPressRuntimeForCleanVM$' -test.timeout=1m
sudo chown -R "$pool_user_a:$pool_user_a" /srv/tong/tenants/tenant-a/sites/site-a/public/wordpress
sudo chown -R "$pool_user_b:$pool_user_b" /srv/tong/tenants/tenant-b/sites/site-b/public/wordpress
# The extractor stages privately; grant web traversal/read access only after
# assigning each tree to its tenant, keeping database credentials private.
for tenant in a b; do
  wp_root="/srv/tong/tenants/tenant-$tenant/sites/site-$tenant/public/wordpress"
  sudo find "$wp_root" -type d -exec chmod 0755 {} +
  sudo find "$wp_root" -type f ! -name wp-config.php -exec chmod 0644 {} +
done
sudo chmod 0600 /srv/tong/tenants/tenant-a/sites/site-a/public/wordpress/wp-config.php /srv/tong/tenants/tenant-b/sites/site-b/public/wordpress/wp-config.php
if mariadb --defaults-extra-file=/home/ci/wp-tenant-a.cnf "$wp_db_b" -e 'SELECT value FROM tong_lab_marker' >/dev/null 2>&1; then
  echo 'WordPress tenant A database user unexpectedly read tenant B data' >&2
  fail_guest 1 "$LINENO"
fi
if mariadb --defaults-extra-file=/home/ci/wp-tenant-b.cnf "$wp_db_a" -e 'SELECT value FROM tong_lab_marker' >/dev/null 2>&1; then
  echo 'WordPress tenant B database user unexpectedly read tenant A data' >&2
  fail_guest 1 "$LINENO"
fi
sudo tee /srv/tong/tenants/tenant-a/sites/site-a/public/index.php >/dev/null <<'PHP'
<?php
$other = @file_get_contents('/srv/tong/tenants/tenant-b/run/site-b/secret.txt');
echo $other === false ? 'tenant-a-isolated' : 'tenant-a-leaked';
PHP
sudo tee /srv/tong/tenants/tenant-b/sites/site-b/public/index.php >/dev/null <<'PHP'
<?php
$other = @file_get_contents('/srv/tong/tenants/tenant-a/run/site-a/secret.txt');
echo $other === false ? 'tenant-b-isolated' : 'tenant-b-leaked';
PHP
printf '%s\n' 'tenant-a-secret' | sudo tee /srv/tong/tenants/tenant-a/run/site-a/secret.txt >/dev/null
printf '%s\n' 'tenant-b-secret' | sudo tee /srv/tong/tenants/tenant-b/run/site-b/secret.txt >/dev/null
sudo chown "$pool_user_a:$pool_user_a" /srv/tong/tenants/tenant-a/sites/site-a/public/index.php /srv/tong/tenants/tenant-a/run/site-a/secret.txt
sudo chown "$pool_user_b:$pool_user_b" /srv/tong/tenants/tenant-b/sites/site-b/public/index.php /srv/tong/tenants/tenant-b/run/site-b/secret.txt
sudo chmod 0644 /srv/tong/tenants/tenant-a/sites/site-a/public/index.php /srv/tong/tenants/tenant-b/sites/site-b/public/index.php
sudo chmod 0600 /srv/tong/tenants/tenant-a/run/site-a/secret.txt /srv/tong/tenants/tenant-b/run/site-b/secret.txt
cat > /home/ci/php-fpm-e2e.conf <<'FPM'
[global]
daemonize = yes
pid = /run/tong/php-fpm-e2e.pid
error_log = /tmp/tong-php-fpm-e2e.log
include = /home/ci/site-e2e/php-fpm-pools.conf
FPM
sudo "$fpm_bin" -D -y /home/ci/php-fpm-e2e.conf
for _ in {1..30}; do
  [[ -S /run/tong/php/tenant-a/site-a.sock && -S /run/tong/php/tenant-b/site-b.sock ]] && break
  sleep 1
done
test -S /run/tong/php/tenant-a/site-a.sock
test -S /run/tong/php/tenant-b/site-b.sock
# The root-owned PID file may be 0600 under the credential-protecting umask.
# Elevate only this fixed, read-only fixture check; HTTPS probes stay unprivileged.
smoke_stage=fpm_identity
sudo python3 -I /home/ci/probe_https_isolation.py --check-fpm-master
smoke_stage=site_runtime
sudo systemctl stop nginx || true
cat > /home/ci/nginx-e2e.conf <<'NGINX'
user www-data;
worker_processes 1;
pid /run/tong/nginx-e2e.pid;
error_log /tmp/tong-nginx-e2e.log;
events { worker_connections 64; }
http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;
    include /home/ci/site-e2e/nginx-sites.conf;
}
NGINX
sudo nginx -t -p /etc/nginx/ -c /home/ci/nginx-e2e.conf
sudo nginx -p /etc/nginx/ -c /home/ci/nginx-e2e.conf
cleanup_site_services() {
  cleanup_wp_lab
  sudo systemctl stop mariadb >/dev/null 2>&1 || true
  sudo nginx -s quit -p /etc/nginx/ -c /home/ci/nginx-e2e.conf >/dev/null 2>&1 || true
  sudo nginx -s quit -p /etc/nginx/ -c /home/ci/nginx-https-e2e.conf >/dev/null 2>&1 || true
  if [[ -f /run/tong/php-fpm-e2e.pid ]]; then
    sudo kill -TERM "$(cat /run/tong/php-fpm-e2e.pid)" 2>/dev/null || true
  fi
}
trap cleanup_site_services EXIT
python3 - <<'PY'
from urllib.error import HTTPError
from urllib.request import Request, urlopen

def get(host, path="/"):
    req = Request("http://127.0.0.1" + path, headers={"Host": host})
    try:
        with urlopen(req, timeout=10) as response:
            return response.status, response.read().decode()
    except HTTPError as error:
        return error.code, error.read().decode()

for host, marker in [
    ("tenant-a.example.test", "tenant-a-isolated"),
    ("tenant-b.example.test", "tenant-b-isolated"),
]:
    status, body = get(host)
    assert status == 200 and marker in body, (host, status, body)
    hidden_status, _ = get(host, "/.private.php")
    assert hidden_status == 403, (host, hidden_status)
print("two-tenant Nginx/PHP-FPM smoke passed; cross-tenant reads denied and hidden files blocked")
PY
# Install lab isolation before the first WordPress HTTP request, including
# installer readiness which may otherwise perform translation lookups.
for tenant in a b; do
  if [[ "$tenant" == a ]]; then pool_user="$pool_user_a"; else pool_user="$pool_user_b"; fi
  plugin_dir="/srv/tong/tenants/tenant-$tenant/sites/site-$tenant/public/wordpress/wp-content/mu-plugins"
  sudo install -d -o "$pool_user" -g "$pool_user" -m 0700 "$plugin_dir"
  sudo tee "$plugin_dir/tong-lab-isolation.php" >/dev/null <<'PHP'
<?php
if (!defined('DISABLE_WP_CRON')) define('DISABLE_WP_CRON', true);
if (!defined('WP_HTTP_BLOCK_EXTERNAL')) define('WP_HTTP_BLOCK_EXTERNAL', true);
add_filter('pre_wp_mail', static function () { return true; });
PHP
  sudo chown "$pool_user:$pool_user" "$plugin_dir/tong-lab-isolation.php"
  sudo chmod 0644 "$plugin_dir/tong-lab-isolation.php"
done
# Verify the public/private split through the actual web worker identity.
for tenant in a b; do
  wp_root="/srv/tong/tenants/tenant-$tenant/sites/site-$tenant/public/wordpress"
  sudo -u www-data test -r "$wp_root/readme.html"
  sudo -u www-data test ! -r "$wp_root/wp-config.php"
done
for host in tenant-a.example.test tenant-b.example.test; do
  static_response="$(curl --silent --show-error --fail --max-time 30 --resolve "$host:80:127.0.0.1" "http://$host/wordpress/readme.html")"
  [[ "$static_response" == *WordPress* ]]
  response="$(curl --silent --show-error --fail --max-time 30 --resolve "$host:80:127.0.0.1" "http://$host/wordpress/wp-admin/install.php")"
  [[ "$response" == *"Welcome to the famous five-minute WordPress installation process"* ]]
done
for tenant in a b; do
  public_root="/srv/tong/tenants/tenant-$tenant/sites/site-$tenant/public/wordpress"
  probe_name="tong-db-probe-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n').php"
  if [[ "$tenant" == a ]]; then marker=tenant-a-db; else marker=tenant-b-db; fi
  sudo tee "$public_root/$probe_name" >/dev/null <<PHP
<?php
define('WP_INSTALLING', true);
require __DIR__ . '/wp-load.php';
echo DB_NAME . '|' . \$wpdb->get_var('SELECT value FROM tong_lab_marker LIMIT 1');
PHP
  if [[ "$tenant" == a ]]; then pool_user="$pool_user_a"; expected_db="$wp_db_a"; else pool_user="$pool_user_b"; expected_db="$wp_db_b"; fi
  sudo chown "$pool_user:$pool_user" "$public_root/$probe_name"
  sudo chmod 0644 "$public_root/$probe_name"
  result="$(curl --silent --show-error --fail --max-time 30 --resolve "tenant-$tenant.example.test:80:127.0.0.1" "http://tenant-$tenant.example.test/wordpress/$probe_name")"
  [[ "$result" == "$expected_db|$marker" ]]
  sudo rm -f "$public_root/$probe_name"
done
! find /srv/tong/tenants/tenant-a/sites/site-a/public/wordpress /srv/tong/tenants/tenant-b/sites/site-b/public/wordpress -maxdepth 1 -name 'tong-db-probe-*.php' -print -quit | grep -q .
printf '%s\n' 'two-tenant WordPress runtime passed; installer loads, each PHP-FPM pool reads its own DB marker, cross-tenant DB reads denied'
cat > /home/ci/wp-install-lab.php <<'PHP'
<?php
if ($argc !== 2) {
    exit(2);
}
$settings = json_decode(file_get_contents($argv[1]), true, 512, JSON_THROW_ON_ERROR);
$_SERVER['HTTP_HOST'] = $settings['host'];
$_SERVER['SERVER_NAME'] = $settings['host'];
$_SERVER['REQUEST_URI'] = '/wordpress/wp-admin/install.php';
$_SERVER['SCRIPT_NAME'] = '/wordpress/wp-admin/install.php';
$_SERVER['PHP_SELF'] = '/wordpress/wp-admin/install.php';
define('WP_INSTALLING', true);
define('DISABLE_WP_CRON', true);
define('WP_HTTP_BLOCK_EXTERNAL', true);
require $settings['root'] . '/wp-load.php';
require ABSPATH . 'wp-admin/includes/upgrade.php';
add_filter('pre_wp_mail', static function () { return true; });
$result = wp_install($settings['title'], $settings['admin_user'], $settings['admin_email'], false, '', $settings['admin_password']);
foreach (array('wp_version_check', 'wp_update_plugins', 'wp_update_themes') as $hook) {
    wp_unschedule_hook($hook);
}
if (!is_array($result) || empty($result['user_id']) || get_option('blogname') !== $settings['title'] ||
    get_option('siteurl') !== 'http://' . $settings['host'] . '/wordpress') {
    exit(1);
}
$admin = get_userdata((int) $result['user_id']);
if (!$admin || $admin->user_login !== $settings['admin_user'] || !$admin->has_cap('administrator')) {
    exit(1);
}
PHP
chmod 0644 /home/ci/wp-install-lab.php
for tenant in a b; do
  if [[ "$tenant" == a ]]; then
    pool_user="$pool_user_a"; host=tenant-a.example.test; title='Tong Tenant Alpha Lab'; admin_user="$wp_admin_a"; admin_password="$wp_admin_password_a"; database="$wp_db_a"; prefix=tenant_a_
  else
    pool_user="$pool_user_b"; host=tenant-b.example.test; title='Tong Tenant Beta Lab'; admin_user="$wp_admin_b"; admin_password="$wp_admin_password_b"; database="$wp_db_b"; prefix=tenant_b_
  fi
  credentials="/srv/tong/tenants/tenant-$tenant/run/site-$tenant/wp-install.json"
  runner="/srv/tong/tenants/tenant-$tenant/run/site-$tenant/wp-install-lab.php"
  sudo install -o "$pool_user" -g "$pool_user" -m 0700 /home/ci/wp-install-lab.php "$runner"
  printf '{"root":"/srv/tong/tenants/tenant-%s/sites/site-%s/public/wordpress","host":"%s","title":"%s","admin_user":"%s","admin_email":"admin-%s@example.invalid","admin_password":"%s"}\n' \
    "$tenant" "$tenant" "$host" "$title" "$admin_user" "$tenant" "$admin_password" | sudo tee "$credentials" >/dev/null
  sudo chown "$pool_user:$pool_user" "$credentials"
  sudo chmod 0600 "$credentials"
  logfile="/home/ci/wp-install-$tenant.log"
  if ! timeout 90s sudo -u "$pool_user" php -d display_errors=0 -d log_errors=0 "$runner" "$credentials" >"$logfile" 2>&1; then
    echo "isolated WordPress install failed for tenant $tenant; private diagnostic is withheld" >&2
    fail_guest 1 "$LINENO"
  fi
  sudo rm -f "$credentials" "$runner"
  rm -f "$logfile"
  installed_title="$(mariadb --defaults-extra-file="/home/ci/wp-tenant-$tenant.cnf" "$database" --batch --skip-column-names -e "SELECT option_value FROM ${prefix}options WHERE option_name='blogname'")"
  installed_admin="$(mariadb --defaults-extra-file="/home/ci/wp-tenant-$tenant.cnf" "$database" --batch --skip-column-names -e "SELECT user_login FROM ${prefix}users WHERE ID=1")"
  published_posts="$(mariadb --defaults-extra-file="/home/ci/wp-tenant-$tenant.cnf" "$database" --batch --skip-column-names -e "SELECT COUNT(*) FROM ${prefix}posts WHERE post_status='publish'")"
  [[ "$installed_title" == "$title" && "$installed_admin" == "$admin_user" && "$published_posts" -gt 0 ]]
  if [[ "$tenant" == a ]]; then other_database="$wp_db_b"; other_prefix=tenant_b_; other_title='Tong Tenant Beta Lab'; else other_database="$wp_db_a"; other_prefix=tenant_a_; other_title='Tong Tenant Alpha Lab'; fi
  homepage="$(curl --silent --show-error --fail --max-time 30 --resolve "$host:80:127.0.0.1" "http://$host/wordpress/")"
  [[ "$homepage" == *"$title"* && "$homepage" != *"$other_title"* ]]
done
for tenant in a b; do
  if [[ "$tenant" == a ]]; then database="$wp_db_a"; other_database="$wp_db_b"; prefix=tenant_b_; config=/home/ci/wp-tenant-a.cnf
  else database="$wp_db_b"; other_database="$wp_db_a"; prefix=tenant_a_; config=/home/ci/wp-tenant-b.cnf; fi
  if mariadb --defaults-extra-file="$config" "$database" --batch --skip-column-names -e "SELECT option_value FROM \`${other_database}\`.${prefix}options WHERE option_name='blogname'" >/dev/null 2>&1; then
    echo "tenant $tenant database user unexpectedly read the other installed WordPress database" >&2
    fail_guest 1 "$LINENO"
  fi
done
if [[ "$wp_db_a" == "$wp_db_b" || "$wp_admin_a" == "$wp_admin_b" ]]; then
  echo 'tenant WordPress fixtures unexpectedly share database or admin identity' >&2
  fail_guest 1 "$LINENO"
fi
printf '%s\n' 'full WordPress install passed for both tenants; distinct titles/admin rows persisted, published homepages served, lab cron execution/mail/external HTTP suppressed'
sudo nginx -s quit -p /etc/nginx/ -c /home/ci/nginx-e2e.conf
sudo install -d -m 0755 /etc/tong/certs/tenant-a/site-a /etc/tong/certs/tenant-b/site-b
sudo openssl req -x509 -nodes -days 1 -newkey rsa:2048 -subj "/CN=tenant-a.example.test" -addext "subjectAltName=DNS:tenant-a.example.test,DNS:www.tenant-a.example.test" -keyout /etc/tong/certs/tenant-a/site-a/privkey.pem -out /etc/tong/certs/tenant-a/site-a/fullchain.pem >/dev/null 2>&1
sudo openssl req -x509 -nodes -days 1 -newkey rsa:2048 -subj "/CN=tenant-b.example.test" -addext "subjectAltName=DNS:tenant-b.example.test" -keyout /etc/tong/certs/tenant-b/site-b/privkey.pem -out /etc/tong/certs/tenant-b/site-b/fullchain.pem >/dev/null 2>&1
sudo chmod 0600 /etc/tong/certs/tenant-a/site-a/privkey.pem /etc/tong/certs/tenant-b/site-b/privkey.pem
TONG_NGINX_HTTPS_PREVIEW_PATH=/home/ci/site-e2e/nginx-https-sites.conf ./tong-p1-dev/tests/sites.test -test.run '^TestRenderNginxHTTPSVhostRequiresVerifiedDomainsAndCanonicalRedirect$' -test.timeout=1m
cat > /home/ci/nginx-https-e2e.conf <<'NGINX'
user www-data;
worker_processes 1;
pid /run/tong/nginx-https-e2e.pid;
error_log /tmp/tong-nginx-https-e2e.log;
events { worker_connections 64; }
http {
    include /etc/nginx/mime.types;
    default_type application/octet-stream;
    include /home/ci/site-e2e/nginx-https-sites.conf;
}
NGINX
sudo nginx -t -p /etc/nginx/ -c /home/ci/nginx-https-e2e.conf
sudo nginx -p /etc/nginx/ -c /home/ci/nginx-https-e2e.conf
sudo install -d -o root -g root -m 0755 /srv/tong/tenants/tenant-a/sites/site-a/public/.well-known/acme-challenge
sudo install -d -o root -g root -m 0755 /srv/tong/tenants/tenant-b/sites/site-b/public/.well-known/acme-challenge
printf '%s\n' 'tenant-a-challenge' | sudo tee /srv/tong/tenants/tenant-a/sites/site-a/public/.well-known/acme-challenge/token >/dev/null
printf '%s\n' 'tenant-b-challenge' | sudo tee /srv/tong/tenants/tenant-b/sites/site-b/public/.well-known/acme-challenge/token >/dev/null
sudo chmod 0644 /srv/tong/tenants/tenant-a/sites/site-a/public/.well-known/acme-challenge/token /srv/tong/tenants/tenant-b/sites/site-b/public/.well-known/acme-challenge/token
for host in tenant-a.example.test tenant-b.example.test; do
  headers="$(curl --silent --show-error --resolve "$host:80:127.0.0.1" -D - -o /dev/null "http://$host/path?from=http")"
  grep -qE '^HTTP/[^ ]+ 308' <<<"$headers"
  grep -qi "^[Ll]ocation: https://$host/path?from=http" <<<"$headers"
done
# Require exact markers with bounded transport/status diagnostics. Never print
# response bodies or retry a wrong-tenant response until it happens to pass.
smoke_stage=https_isolation
if python3 /home/ci/probe_https_isolation.py; then
  :
else
  probe_status=$?
  # Inspect fixed fixture metadata before the EXIT trap stops Nginx. Do not
  # print logs, command lines, configuration, certificates or response bodies.
  timeout --kill-after=1s 3s python3 - <<'PY_HTTPS_DIAGNOSTICS' || true
from pathlib import Path
import itertools
import re
import stat

# Racy metadata snapshots only: neither socket existence nor process state proves readiness.
STATES = ("R", "S", "D", "Z", "T", "t", "X", "I")

def read_bounded(path, limit):
    with path.open("rb") as source:
        data = source.read(limit + 1)
    if len(data) > limit:
        raise ValueError
    return data.decode("ascii", "strict")

def status_fields(path):
    text = read_bounded(path, 65536)
    state = re.findall(r"(?m)^State:\s+([RSDZTtXI])(?:\s|$)", text)
    parent = re.findall(r"(?m)^PPid:\s+([0-9]{1,10})\s*$", text)
    if len(state) != 1 or len(parent) != 1:
        raise ValueError
    return state[0], parent[0]

def master_info(pidfile, names):
    try:
        pid = read_bounded(Path(pidfile), 32).strip()
        if not re.fullmatch(r"[1-9][0-9]{0,9}", pid):
            raise ValueError
        process = Path("/proc") / pid
        if read_bounded(process / "comm", 64).strip() not in names:
            raise ValueError
        state, _ = status_fields(process / "status")
        return pid, "state_" + state
    except (OSError, ValueError, UnicodeError):
        return None, "unavailable"

def child_counts(parent):
    if parent is None:
        return "unavailable"
    counts = {state: 0 for state in STATES}
    try:
        entries = list(itertools.islice(Path("/proc").iterdir(), 4097))
        if len(entries) > 4096:
            raise ValueError
        children = 0
        for process in entries:
            if not re.fullmatch(r"[1-9][0-9]{0,9}", process.name):
                continue
            state, ppid = status_fields(process / "status")
            if ppid == parent:
                children += 1
                if children > 32:
                    raise ValueError
                counts[state] += 1
        return ",".join(str(counts[state]) for state in STATES)
    except (OSError, ValueError, UnicodeError):
        return "unavailable"

nginx_pid, nginx_state = master_info("/run/tong/nginx-https-e2e.pid", {"nginx"})
fpm_pid, fpm_state = master_info("/run/tong/php-fpm-e2e.pid", {"php-fpm", "php-fpm8.2", "php-fpm8.3"})
print("https_fixture snapshot=racy_not_readiness")
print("https_fixture nginx_master=" + nginx_state + " nginx_children_R_S_D_Z_T_t_X_I=" + child_counts(nginx_pid))
print("https_fixture fpm_master=" + fpm_state + " fpm_children_R_S_D_Z_T_t_X_I=" + child_counts(fpm_pid))
try:
    info = Path("/run/tong/php/tenant-a/site-a.sock").lstat()
    socket_state = "socket" if stat.S_ISSOCK(info.st_mode) else "other"
except FileNotFoundError:
    socket_state = "missing"
except OSError:
    socket_state = "unavailable"
print("https_fixture fpm_socket_a=" + socket_state)
for family in ("tcp", "tcp6"):
    try:
        snapshot = read_bounded(Path("/proc/net", family), 1024 * 1024)
        counts = {"0050": 0, "01BB": 0}
        for line in snapshot.splitlines()[1:]:
            fields = line.split()
            if len(fields) < 4:
                raise ValueError
            port = fields[1].rsplit(":", 1)[-1]
            if fields[3] == "0A" and port in counts:
                counts[port] += 1
                if counts[port] > 4096:
                    raise ValueError
        print(f"https_fixture family={family} listen_80={counts['0050']} listen_443={counts['01BB']}")
    except (OSError, ValueError, UnicodeError):
        print(f"https_fixture family={family} listeners=unavailable")
PY_HTTPS_DIAGNOSTICS
  echo "HTTPS isolation probe failed; fixture diagnostics are metadata only" >&2
  fail_guest "$probe_status" "$LINENO"
fi
smoke_stage=acme_challenge_runtime
[[ "$(curl --silent --show-error --resolve tenant-a.example.test:80:127.0.0.1 http://tenant-a.example.test/.well-known/acme-challenge/token)" == tenant-a-challenge ]]
[[ "$(curl --silent --show-error --resolve tenant-b.example.test:80:127.0.0.1 http://tenant-b.example.test/.well-known/acme-challenge/token)" == tenant-b-challenge ]]
smoke_stage=hidden_path
hidden_status="$(curl --silent --show-error --insecure --resolve tenant-a.example.test:443:127.0.0.1 -o /dev/null -w '%{http_code}' https://tenant-a.example.test/.private.php)"
[[ "$hidden_status" == 403 ]]
printf '%s\n' 'two-tenant HTTPS smoke passed; HTTP redirects, ACME challenge path stays on HTTP, TLS sites remain isolated'
# The preflight is read-only: this intentionally reports the ports occupied by
# the disposable Nginx fixture as blockers and exits 3 rather than authorizing
# any installation step. The command has no mutation implementation.
smoke_stage=install_preflight
if /home/ci/tong-p1-dev/bin/tongctl preflight --min-disk-bytes 1 --required-tcp-ports 80,443 > install-preflight.json; then
  preflight_status=0
else
  preflight_status=$?
fi
[[ "$preflight_status" == 3 ]]
python3 - <<'PY_PREFLIGHT'
import json

with open("install-preflight.json", encoding="utf-8") as source:
    report = json.load(source)
gate = report["gate"]
blockers = gate["blockers"]
checks = {
    "gate blocked": gate["allowed"] is False,
    "port 80 blocker": "tcp_port_in_use:80" in blockers,
    "port 443 blocker": "tcp_port_in_use:443" in blockers,
    "authorization notice": "not installation authorization" in report["notice"],
}
# Fixed booleans only: avoid dumping host-derived report contents to CI logs.
print("preflight checks: " + ", ".join(f"{name}={passed}" for name, passed in checks.items()))
print("preflight ports_unknown=" + str("ports_unknown" in blockers))
failed = [name for name, passed in checks.items() if not passed]
if failed:
    raise SystemExit("preflight missing required conditions: " + ", ".join(failed))
print("clean-guest install preflight correctly blocked occupied web ports without host mutation")
PY_PREFLIGHT
smoke_stage=mariadb_isolation
bash ./tong-p1-dev/tests/mariadb-isolation.sh
smoke_stage=encrypted_backup_restore
bash ./tong-p1-dev/tests/encrypted-backup-restore.sh
bash ./tong-p1-dev/tests/encrypted-backup-restore.sh b
smoke_stage=wordpress_backup_restore
sudo env TONG_DISPOSABLE_WORDPRESS_RESTORE=1 bash ./smoke_wordpress_backup_source.sh "$wp_db_a" tenant_a_ "$wp_admin_a"
sudo env TONG_DISPOSABLE_WORDPRESS_RESTORE=1 bash ./smoke_wordpress_backup_source.sh "$wp_db_b" tenant_b_ "$wp_admin_b" b
smoke_stage=p1_smoke
python3 /home/ci/smoke_p1.py /home/ci/tong-p1-dev/bin/tongd
smoke_stage=doctor
python3 /home/ci/smoke_environment.py /home/ci/tong-p1-dev/bin/tongctl doctor > doctor.json
python3 - <<'PY_DOCTOR'
import json

with open("doctor.json", encoding="utf-8") as source:
    report = json.load(source)
if len(report["checks"]) != 4:
    raise SystemExit("unexpected clean-guest doctor check count")
print("clean-guest doctor JSON parsed; support remains uncertified")
PY_DOCTOR
smoke_stage=package_lifecycle
bash ./p2_package_install_vm.sh ./tong-panel-dev-v1.deb ./tong-panel-dev-v2.deb
GUEST
scp "${scp_opts[@]}" "$work/guest-check.sh" "$guest:/home/ci/guest-check.sh"
vm_stage=source_guest_tests
ssh "${ssh_opts[@]}" "$guest" bash /home/ci/guest-check.sh "$VM_EXPECTED_ID" "$VM_EXPECTED_VERSION"

# Copy only the ciphertext and its externally held, restrictive-permission
# test key to the runner, destroy the source VM disk, and restore on a new
# overlay from the pristine cloud image. The runner temp directory is transient
# test staging; this is not a real offsite provider or durable backup service.
vm_stage=ciphertext_staging
retry_guest_scp "$guest:/home/ci/tenant-a.backup.tpbk" "$guest:/home/ci/tenant-b.backup.tpbk" "$guest:/home/ci/wrapping.key" "$work/"
retry_guest_scp "$guest:/home/ci/tenant-a-wordpress.backup.tpbk" "$guest:/home/ci/tenant-b-wordpress.backup.tpbk" "$work/"
chmod 600 "$work/tenant-a.backup.tpbk" "$work/tenant-b.backup.tpbk" "$work/tenant-a-wordpress.backup.tpbk" "$work/tenant-b-wordpress.backup.tpbk" "$work/wrapping.key"
# Conditional commands suppress ERR, so distinguish absence from command failure
# explicitly. Native diagnostics may contain private staging paths.
require_no_plaintext() {
  local check_line=$((LINENO + 1)) check_status
  if grep -aFq -- "$1" "$2" 2>/dev/null; then
    host_fail 1 "$check_line"
  else
    check_status=$?
    [[ $check_status -eq 1 ]] || host_fail "$check_status" "$check_line"
  fi
}
require_ciphertext_size() {
  local size check_status check_line
  check_line=$((LINENO + 1))
  if size="$(stat -c '%s' "$1" 2>/dev/null)"; then
    check_line=$((LINENO + 1))
    [[ "$size" =~ ^[0-9]+$ ]] || host_fail 1 "$check_line"
    check_line=$((LINENO + 1))
    [[ "$size" -le $((32 * 1024 * 1024)) ]] || host_fail 1 "$check_line"
  else
    check_status=$?
    host_fail "$check_status" "$check_line"
  fi
}
require_ciphertext_size "$work/tenant-a.backup.tpbk"
require_ciphertext_size "$work/tenant-b.backup.tpbk"
require_no_plaintext 'private-tenant-restore-fixture-a-v1' "$work/tenant-a.backup.tpbk"
require_no_plaintext 'private-tenant-restore-fixture-b-v1' "$work/tenant-b.backup.tpbk"
require_ciphertext_size "$work/tenant-a-wordpress.backup.tpbk"
require_ciphertext_size "$work/tenant-b-wordpress.backup.tpbk"
require_no_plaintext 'private-wp-restore-db-tenant-a-v1' "$work/tenant-a-wordpress.backup.tpbk"
require_no_plaintext 'private-wp-restore-upload-tenant-a-v1' "$work/tenant-a-wordpress.backup.tpbk"
require_no_plaintext 'Tong Tenant Alpha Lab' "$work/tenant-a-wordpress.backup.tpbk"
require_no_plaintext 'private-wp-restore-db-tenant-b-v1' "$work/tenant-b-wordpress.backup.tpbk"
require_no_plaintext 'private-wp-restore-upload-tenant-b-v1' "$work/tenant-b-wordpress.backup.tpbk"
require_no_plaintext 'Tong Tenant Beta Lab' "$work/tenant-b-wordpress.backup.tpbk"
source_vm_pid="$(cat "$pidfile")"
vm_stage=source_guest_shutdown
ssh "${ssh_opts[@]}" "$guest" sudo poweroff >/dev/null 2>&1 || true
for _ in {1..30}; do
  kill -0 "$source_vm_pid" 2>/dev/null || break
  sleep 1
done
if kill -0 "$source_vm_pid" 2>/dev/null; then
  kill "$source_vm_pid" 2>/dev/null || true
fi
rm -f -- "$pidfile" "$disk"

vm_stage=restore_guest_boot
cat > "$work/restore-user-data" <<EOF
#cloud-config
users:
  - name: ci
    gecos: Tong clean restore guest
    sudo: ALL=(ALL) NOPASSWD:ALL
    lock_passwd: true
    shell: /bin/bash
    ssh_authorized_keys:
      - $pub
ssh_pwauth: false
disable_root: true
EOF
cat > "$work/restore-meta-data" <<EOF
instance-id: tong-restore-$VM_DISTRO-$(date +%s)
local-hostname: tong-restore-$VM_DISTRO
EOF
cloud-localds "$seed" "$work/restore-user-data" "$work/restore-meta-data"
qemu-img create -q -f qcow2 -F qcow2 -b "$base" "$disk" 8G
serial="$work/restore-serial.log"
qemu-system-x86_64 -machine accel=tcg -cpu max -m 2048 -smp 2 -daemonize -pidfile "$pidfile" -serial "file:$serial" -monitor none -display none -drive "file=$disk,if=virtio,format=qcow2" -drive "file=$seed,if=virtio,format=raw,readonly=on" -netdev "user,id=net0,hostfwd=tcp:127.0.0.1:$port-:22" -device virtio-net-pci,netdev=net0
ready=false
for _ in {1..60}; do
  if ssh "${ssh_opts[@]}" "$guest" true >/dev/null 2>&1; then ready=true; break; fi
  if ! kill -0 "$(cat "$pidfile")" 2>/dev/null; then echo "restore QEMU exited before SSH"; host_fail 1 "$LINENO"; fi
  sleep 5
done
[[ "$ready" == true ]] || { echo "Timed out waiting for fresh restore VM SSH"; host_fail 1 "$LINENO"; }
vm_stage=restore_guest_setup
retry_guest_ssh "cloud-init status --wait"
retry_guest_scp "$work/tenant-a.backup.tpbk" "$work/tenant-b.backup.tpbk" "$work/wrapping.key" "$guest:/home/ci/"
retry_guest_scp "$work/tenant-a-wordpress.backup.tpbk" "$work/tenant-b-wordpress.backup.tpbk" "$guest:/home/ci/"
retry_guest_scp "$VM_RUNNER_TEMP/tong-p1-dev/bin/tongbackup" "$guest:/home/ci/tongbackup"
retry_guest_scp "$VM_RUNNER_TEMP/tong-p1-dev/tests/sites.test" "$guest:/home/ci/sites.test"
retry_guest_scp scripts/smoke_wordpress_restore_target.sh "$guest:/home/ci/smoke_wordpress_restore_target.sh"
cat > "$work/restore-check.sh" <<'RESTORE'
#!/usr/bin/env bash
set -Eeuo pipefail
restore_stage=restore_database_setup
report_restore_failure() {
  local status="$1" line="$2" stage="${restore_stage:-unknown}"
  case "$stage" in
    restore_database_setup|restore_database_restore|restore_tenant_denial|wordpress_restore|restore_cleanup) ;;
    *) stage=unknown ;;
  esac
  printf '::error::clean_restore_guest failure_stage=%s line=%d status=%d\n' "$stage" "$line" "$status" >&2 || true
}
fail_restore() {
  local status="$1" line="$2"
  report_restore_failure "$status" "$line"
  exit "$status"
}
trap 'restore_status=$?; restore_line=$LINENO; trap - ERR; report_restore_failure "$restore_status" "$restore_line"; exit "$restore_status"' ERR
sudo apt-get update
sudo apt-get install -y --no-install-recommends mariadb-server
sudo systemctl start mariadb
restore_stage=restore_database_restore
sudo mariadb --protocol=socket -uroot <<'SQL'
CREATE DATABASE tp_backup_restore_a;
CREATE DATABASE tp_backup_restore_b;
CREATE TABLE tp_backup_restore_a.restore_guard (value VARCHAR(80) NOT NULL);
CREATE TABLE tp_backup_restore_b.restore_guard (value VARCHAR(80) NOT NULL);
INSERT INTO tp_backup_restore_a.restore_guard VALUES ('untouched-before-restore');
INSERT INTO tp_backup_restore_b.restore_guard VALUES ('untouched-before-restore');
SQL
restore_stage=restore_tenant_denial
if ./tongbackup decrypt --tenant tenant-b --key-file /home/ci/wrapping.key --output /home/ci/should-not-exist.sql < /home/ci/tenant-a.backup.tpbk >/dev/null 2>&1; then
  echo 'fresh-host restore accepted the wrong tenant' >&2
  fail_restore 1 "$LINENO"
fi
[[ ! -e /home/ci/should-not-exist.sql ]]
if ./tongbackup decrypt --tenant tenant-a --key-file /home/ci/wrapping.key --output /home/ci/should-not-exist-b.sql < /home/ci/tenant-b.backup.tpbk >/dev/null 2>&1; then
  echo 'fresh-host restore accepted tenant A for tenant B artifact' >&2
  fail_restore 1 "$LINENO"
fi
[[ ! -e /home/ci/should-not-exist-b.sql ]]
guard_a="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_a -e 'SELECT value FROM restore_guard')"
guard_b="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_b -e 'SELECT value FROM restore_guard')"
[[ "$guard_a" == untouched-before-restore && "$guard_b" == untouched-before-restore ]]
restore_stage=restore_database_restore
./tongbackup decrypt --tenant tenant-a --key-file /home/ci/wrapping.key --output /home/ci/restore-a.sql < /home/ci/tenant-a.backup.tpbk
sudo mariadb --protocol=socket -uroot tp_backup_restore_a < /home/ci/restore-a.sql
restored_a="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_a -e 'SELECT value FROM restore_marker')"
guard_a="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_a -e 'SELECT value FROM restore_guard')"
guard_b="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_b -e 'SELECT value FROM restore_guard')"
[[ "$restored_a" == private-tenant-restore-fixture-a-v1 ]]
[[ "$guard_a" == untouched-before-restore && "$guard_b" == untouched-before-restore ]]
./tongbackup decrypt --tenant tenant-b --key-file /home/ci/wrapping.key --output /home/ci/restore-b.sql < /home/ci/tenant-b.backup.tpbk
sudo mariadb --protocol=socket -uroot tp_backup_restore_b < /home/ci/restore-b.sql
restored_b="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_b -e 'SELECT value FROM restore_marker')"
restored_a_after_b="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_a -e 'SELECT value FROM restore_marker')"
guard_a="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_a -e 'SELECT value FROM restore_guard')"
guard_b="$(sudo mariadb --protocol=socket -uroot --batch --skip-column-names tp_backup_restore_b -e 'SELECT value FROM restore_guard')"
[[ "$restored_a_after_b" == private-tenant-restore-fixture-a-v1 ]]
[[ "$restored_b" == private-tenant-restore-fixture-b-v1 ]]
[[ "$guard_a" == untouched-before-restore && "$guard_b" == untouched-before-restore ]]
printf '%s\n' 'PASS: tenant A and B encrypted MariaDB backups restored to separate databases on a fresh VM; reciprocal tenant denials left both guard rows unchanged'
restore_stage=wordpress_restore
TONG_DISPOSABLE_WORDPRESS_RESTORE=1 bash /home/ci/smoke_wordpress_restore_target.sh
restore_stage=restore_cleanup
rm -f -- /home/ci/restore.sql /home/ci/restore-a.sql /home/ci/restore-b.sql /home/ci/tenant-a.backup.tpbk /home/ci/tenant-b.backup.tpbk /home/ci/tenant-a-wordpress.backup.tpbk /home/ci/tenant-b-wordpress.backup.tpbk
RESTORE
retry_guest_scp "$work/restore-check.sh" "$guest:/home/ci/restore-check.sh"
vm_stage=restore_guest_restore
ssh "${ssh_opts[@]}" "$guest" bash /home/ci/restore-check.sh
