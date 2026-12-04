#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 V1_PACKAGE V2_PACKAGE" >&2
  exit 2
fi
v1=$1
v2=$2

preflight_work="$(mktemp -d)"
preflight_listener_pid=""
package_phase=preflight
finish() {
  status=$?
  if [[ -n "$preflight_listener_pid" ]]; then
    kill "$preflight_listener_pid" 2>/dev/null || true
    wait "$preflight_listener_pid" 2>/dev/null || true
  fi
  rm -rf -- "$preflight_work"
  if [[ $status -ne 0 ]]; then
    # Status/journal text can contain secrets. Discard all command output and
    # report only a bounded exit-code classification and a fixed lab phase.
    if timeout --kill-after=1s 3s sudo -n systemctl is-active --quiet tong-panel-dev.service >/dev/null 2>&1; then
      service_state=active
    else
      case "$?" in
        3) service_state=not_active ;;
        4) service_state=unknown ;;
        *) service_state=unavailable ;;
      esac
    fi
    case "${package_phase:-}" in
      preflight|install|service|upgrade|downgrade|remove) diagnostic_phase="$package_phase" ;;
      *) diagnostic_phase=unknown ;;
    esac
    printf 'package_vm failure_status=%s phase=%s service=%s\n' "$status" "$diagnostic_phase" "$service_state"
  fi
  exit "$status"
}
trap finish EXIT

[[ "$(id -u)" != 0 ]]
[[ "$(uname -m)" == x86_64 ]]
[[ -f "$v1" && -f "$v2" ]]
sha256sum -c PACKAGES.SHA256SUMS

dpkg-deb --extract "$v1" "$preflight_work/extracted"
preflightctl="$preflight_work/extracted/usr/bin/tongctl"
[[ -x "$preflightctl" ]]

assert_package_not_installed() {
  local package_state query_status
  if package_state="$(dpkg-query -W -f='${db:Status-Status}' tong-panel-dev 2>/dev/null)"; then
    case "$package_state" in
      not-installed|config-files) return 0 ;;
    esac
  else
    query_status=$?
    # Exit 1 means no matching package. Database/read errors (exit 2),
    # unexpected output, and all other failures must not prove absence.
    [[ "$query_status" == 1 && -z "$package_state" ]] && return 0
  fi
  echo "could not verify that tong-panel-dev is not installed" >&2
  return 1
}
assert_no_package_record() {
  local package_state query_status
  if package_state="$(dpkg-query -W -f='${db:Status-Status}' tong-panel-dev 2>/dev/null)"; then
    echo "fresh preflight unexpectedly has a tong-panel-dev package record" >&2
    return 1
  else
    query_status=$?
    [[ "$query_status" == 1 && -z "$package_state" ]] && return 0
  fi
  echo "could not verify absence of a tong-panel-dev package record" >&2
  return 1
}
assert_package_absent() {
  assert_no_package_record
  [[ ! -e /usr/lib/systemd/system/tong-panel-dev.service ]]
  [[ ! -e /usr/libexec/tong-panel-dev/tongd ]]
  [[ ! -e /var/lib/tong-panel-dev ]]
}
assert_package_installed() {
  local expected_version=$1 package_state
  if package_state="$(dpkg-query -W -f='${db:Status-Status}|${Version}' tong-panel-dev 2>/dev/null)" &&
    [[ "$package_state" == "installed|$expected_version" ]]; then
    return 0
  fi
  echo "could not verify tong-panel-dev is configured at the expected version" >&2
  return 1
}
assert_preflight_blocker() {
  python3 - "$1" "$2" <<'PY'
import json, sys
document = json.load(open(sys.argv[1], encoding="utf-8"))
if document["gate"]["allowed"] is not False:
    raise AssertionError(document)
if sys.argv[2] not in document["gate"]["blockers"]:
    raise AssertionError(document)
if "not installation authorization" not in document["notice"]:
    raise AssertionError(document)
PY
}
assert_package_absent

# An incomplete policy must be rejected before it can produce an allowed gate or mutate the guest.
if "$preflightctl" preflight --min-disk-bytes 1 > "$preflight_work/missing-policy.json" 2> "$preflight_work/missing-policy.stderr"; then
  missing_policy_status=0
else
  missing_policy_status=$?
fi
[[ "$missing_policy_status" == 2 ]]
grep -Fq -- 'preflight --min-disk-bytes BYTES --required-tcp-ports PORT[,PORT...]' "$preflight_work/missing-policy.stderr"
[[ ! -s "$preflight_work/missing-policy.json" ]]
assert_package_absent

# A policy threshold above any possible disk size must block before dpkg mutates the guest.
if "$preflightctl" preflight --min-disk-bytes 18446744073709551615 --required-tcp-ports 8090 > "$preflight_work/low-disk.json"; then
  low_disk_status=0
else
  low_disk_status=$?
fi
[[ "$low_disk_status" == 3 ]]
assert_preflight_blocker "$preflight_work/low-disk.json" "disk_below_minimum"
assert_package_absent

# Occupy the actual developer service port on loopback and require preflight to block before installation.
python3 - "$preflight_work/listener-ready" <<'PY' &
import socket, sys, time
listener = socket.socket()
listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
listener.bind(("127.0.0.1", 8090))
listener.listen()
open(sys.argv[1], "w", encoding="ascii").close()
while True:
    time.sleep(1)
PY
preflight_listener_pid=$!
for _ in {1..50}; do
  [[ -f "$preflight_work/listener-ready" ]] && break
  kill -0 "$preflight_listener_pid" 2>/dev/null || break
  sleep 0.1
done
if [[ ! -f "$preflight_work/listener-ready" ]]; then
  echo "could not start the isolated listener on 127.0.0.1:8090" >&2
  exit 1
fi
if "$preflightctl" preflight --min-disk-bytes 1 --required-tcp-ports 8090 > "$preflight_work/occupied-port.json"; then
  occupied_status=0
else
  occupied_status=$?
fi
[[ "$occupied_status" == 3 ]]
assert_preflight_blocker "$preflight_work/occupied-port.json" "tcp_port_in_use:8090"
assert_package_absent
kill "$preflight_listener_pid"
wait "$preflight_listener_pid" 2>/dev/null || true
preflight_listener_pid=""

# Installation proceeds only after the real guest facts meet the lab policy.
"$preflightctl" preflight --min-disk-bytes 1 --required-tcp-ports 8090 > "$preflight_work/allowed.json"
python3 - "$preflight_work/allowed.json" <<'PY'
import json, sys
document = json.load(open(sys.argv[1], encoding="utf-8"))
if document["gate"]["allowed"] is not True:
    raise AssertionError(document)
PY
assert_package_absent

wait_for_service() {
  for _ in {1..20}; do
    if curl --silent --show-error --fail http://127.0.0.1:8090/healthz >/dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "loopback service did not become healthy" >&2
  return 1
}
assert_default_deny() {
  python3 - <<'PY'
from urllib.error import HTTPError
from urllib.request import urlopen
import json
try:
    urlopen("http://127.0.0.1:8090/api/v1/me", timeout=5)
except HTTPError as error:
    body = json.loads(error.read())
    if error.code != 503:
        raise AssertionError((error.code, body))
    if body.get("error", {}).get("code") != "auth_unconfigured":
        raise AssertionError(body)
else:
    raise AssertionError("protected API did not fail closed without configured authentication")
PY
}
assert_loopback_only() {
  python3 - <<'PY'
entries = []
for line in open("/proc/net/tcp", encoding="ascii").read().splitlines()[1:]:
    fields = line.split()
    if fields[3] != "0A":  # only the listening socket; accepted connections repeat its local port
        continue
    local = fields[1]
    address, port = local.split(":")
    if int(port, 16) == 8090:
        entries.append(local)
if entries != ["0100007F:1F9A"]:
    raise AssertionError(entries)
if any(
    line.split()[3] == "0A" and int(line.split()[1].split(":")[1], 16) == 8090
    for line in open("/proc/net/tcp6", encoding="ascii").read().splitlines()[1:]
):
    raise AssertionError("IPv6 listener present")
print("Tong Panel service listens only on 127.0.0.1:8090")
PY
}
assert_non_root_service() {
  pid="$(sudo systemctl show --property=MainPID --value tong-panel-dev.service)"
  [[ "$pid" =~ ^[1-9][0-9]*$ ]]
  service_uid="$(ps -o uid= -p "$pid" | xargs)"
  [[ -n "$service_uid" && "$service_uid" != 0 ]]
  printf 'service runs as uid %s\n' "$service_uid"
}

service_process_identity() {
  local pid
  pid="$(sudo systemctl show --property=MainPID --value tong-panel-dev.service)"
  [[ "$pid" =~ ^[1-9][0-9]*$ ]]
  check_service_process capture "$pid"
}
assert_service_process_stopped() {
  check_service_process stopped "$1" "$package_phase"
}
check_service_process() {
  python3 - "$1" "${2:-}" "${3:-}" <<'PY'
import pathlib, re, subprocess, sys, time

def require(condition, message):
    if not condition:
        raise AssertionError(message)

def start_time(pid):
    try:
        stat = pathlib.Path(f"/proc/{pid}/stat").read_text(encoding="ascii")
    except FileNotFoundError:
        return None
    # The comm field may contain spaces or ')'; fields after its last ') '
    # begin at field 3. starttime is field 22 and survives PID reuse checks.
    fields = stat.rsplit(") ", 1)[1].split()
    value = fields[19]
    require(value.isdecimal(), "invalid process start time")
    return value

def has_listener():
    found = False
    for table, width in (("/proc/net/tcp", 8), ("/proc/net/tcp6", 32)):
        lines = pathlib.Path(table).read_text(encoding="ascii").splitlines()
        require(lines, "missing TCP table header")
        header = lines[0].split()
        require(len(header) >= 12 and header[:2] == ["sl", "local_address"], "invalid TCP table header")
        require(header[2] in ("rem_address", "remote_address"), "invalid TCP remote header")
        require(header[3:12] == ["st", "tx_queue", "rx_queue", "tr", "tm->when", "retrnsmt",
                                 "uid", "timeout", "inode"], "invalid TCP table columns")
        for line in lines[1:]:
            fields = line.split()
            require(len(fields) >= 10, "incomplete TCP row")
            require(re.fullmatch(r"[0-9]+:", fields[0]), "invalid TCP slot")
            for address in fields[1:3]:
                require(re.fullmatch(r"[0-9A-Fa-f]{%d}:[0-9A-Fa-f]{4}" % width, address), "invalid TCP address")
            require(re.fullmatch(r"[0-9A-Fa-f]{2}", fields[3]) and 1 <= int(fields[3], 16) <= 13, "invalid TCP state")
            require(re.fullmatch(r"[0-9A-Fa-f]{8}:[0-9A-Fa-f]{8}", fields[4]), "invalid TCP queues")
            require(re.fullmatch(r"[0-9A-Fa-f]{2}:[0-9A-Fa-f]{8}", fields[5]), "invalid TCP timer")
            require(re.fullmatch(r"[0-9A-Fa-f]{8}", fields[6]), "invalid TCP retransmits")
            require(all(re.fullmatch(r"[0-9]+", value) for value in fields[7:10]), "invalid TCP accounting")
            if int(fields[3], 16) == 10 and int(fields[1].split(":")[1], 16) == 8090:
                found = True
    return found

def service_is_stopped(*, allow_missing=False):
    result = subprocess.run(
        ["sudo", "-n", "systemctl", "show", "--property=LoadState,ActiveState,SubState,MainPID", "tong-panel-dev.service"],
        capture_output=True, text=True, timeout=3, check=False,
    )
    properties = {}
    for line in result.stdout.splitlines():
        key, value = line.split("=", 1)
        require(key not in properties, "duplicate service property")
        properties[key] = value
    require(set(properties) == {"LoadState", "ActiveState", "SubState", "MainPID"}, "incomplete service state")
    missing = allow_missing and properties["LoadState"] == "not-found"
    require(result.returncode == 0 or (missing and result.returncode == 1), "service state query failed")
    require(properties["LoadState"] == "loaded" or missing, "unexpected service load state")
    return properties["ActiveState"] == "inactive" and properties["SubState"] == "dead" and properties["MainPID"] == "0"

mode, identity, phase = sys.argv[1:]

if mode == "installed":
    require(service_is_stopped(), "newly installed service must be inactive and dead with MainPID=0")
elif mode == "capture":
    require(identity.isdecimal() and int(identity) > 0, "invalid service PID")
    started = start_time(identity)
    require(started is not None, "service process disappeared before package operation")
    print(f"{identity}:{started}")
else:
    require(mode == "stopped", "invalid process check")
    require(phase in ("upgrade", "downgrade", "remove"), "invalid package phase")
    pid, started = identity.split(":")
    require(pid.isdecimal() and int(pid) > 0 and started.isdecimal(), "invalid process identity")
    deadline = time.monotonic() + 10
    while True:
        # Read both tables even while the old process lives. Unreadable or
        # malformed kernel state fails immediately rather than proving exit.
        listening = has_listener()
        stopped = service_is_stopped(allow_missing=phase == "remove")
        if start_time(pid) != started and not listening and stopped:
            break
        if time.monotonic() >= deadline:
            raise AssertionError("package operation did not reach a stopped service, exited process, and quiet port")
        time.sleep(0.1)
PY
}

package_phase=install
sudo dpkg --install "$v1"
assert_package_installed 0.0.0~dev.1
check_service_process installed
[[ "$(sudo systemctl is-enabled tong-panel-dev.service 2>/dev/null || true)" == disabled ]]

package_phase=service
sudo systemctl start tong-panel-dev.service
wait_for_service
assert_default_deny
assert_loopback_only
assert_non_root_service
page="$(curl --silent --show-error --fail http://127.0.0.1:8090/)"
[[ "$page" == *'Development preview'* ]]
sudo sh -c 'printf "%s\n" "keep-through-package-rollback" > /var/lib/tong-panel-dev/package-lab-marker'

package_phase=upgrade
old_service_process="$(service_process_identity)"
sudo dpkg --install "$v2"
assert_package_installed 0.0.0~dev.2
assert_service_process_stopped "$old_service_process"
if sudo systemctl is-active --quiet tong-panel-dev.service; then
  echo "upgrade did not stop the old service before replacing its files" >&2
  exit 1
fi
sudo systemctl start tong-panel-dev.service
wait_for_service
assert_default_deny
assert_loopback_only
assert_non_root_service
[[ "$(sudo cat /var/lib/tong-panel-dev/package-lab-marker)" == keep-through-package-rollback ]]

package_phase=downgrade
old_service_process="$(service_process_identity)"
sudo dpkg --install "$v1"
assert_package_installed 0.0.0~dev.1
assert_service_process_stopped "$old_service_process"
sudo systemctl start tong-panel-dev.service
wait_for_service
assert_default_deny
assert_loopback_only
assert_non_root_service

package_phase=remove
old_service_process="$(service_process_identity)"
sudo dpkg --remove tong-panel-dev
assert_service_process_stopped "$old_service_process"
assert_package_not_installed
[[ ! -e /usr/lib/systemd/system/tong-panel-dev.service ]]
[[ ! -e /usr/libexec/tong-panel-dev/tongd ]]
[[ "$(sudo cat /var/lib/tong-panel-dev/package-lab-marker)" == keep-through-package-rollback ]]
printf '%s\n' 'Disposable Debian package install, loopback/default-deny, upgrade, downgrade, and non-destructive removal checks passed.'
