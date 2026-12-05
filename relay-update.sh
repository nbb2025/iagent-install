#!/bin/sh
set -eu
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }
[ "$#" -le 1 ] || fail 'Usage: relay-update.sh [https://control-plane]'
[ "$(id -u)" = 0 ] || fail 'Run the Relay updater with sudo.'
[ "$(uname -s)" = Linux ] || fail 'The Relay updater requires Linux and systemd.'
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) fail 'The Relay updater requires x86-64 or ARM64.' ;;
esac
for cmd in awk cp curl flock install mktemp mv readlink sha256sum systemctl tr; do
  command -v "$cmd" >/dev/null 2>&1 || fail "Required command missing: $cmd"
done
systemctl show --property=SystemState >/dev/null || fail 'systemd is unavailable.'

site=${1:-https://ai.iagent.dev}
case "$site" in https://*) ;; *) fail 'The control plane requires an HTTPS origin.' ;; esac
authority=${site#https://}
case "$authority" in ''|*[!a-zA-Z0-9.:[\]-]*) fail 'Invalid control-plane origin.' ;; esac
asset=agent-linux-$arch
base=$site/install
site_host=$(printf '%s' "${authority%%:*}" | tr '[:upper:]' '[:lower:]')
if [ "${IAGENT_INSTALL_SOURCE:-}" != site ] &&
  { [ "$site_host" = ai.iagent.dev ] || [ "${IAGENT_INSTALL_SOURCE:-}" = cnb ] || [ -n "${IAGENT_CNB_BASE:-}" ]; }; then
  base=${IAGENT_CNB_BASE:-https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download}
fi

exec 9>/run/lock/iagent-relay-install.lock
flock -n 9 || fail 'Another Relay install, update, or uninstall is running.'
bin=/usr/local/bin/iagent-relay
[ -f "$bin" ] || fail "No Relay binary is installed at $bin."

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
fetch() {
  curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 10 --max-time 180 --retry 2 "$1" -o "$2"
}
fetch "$site/site-api/coding/sha256.txt" "$tmp/sha256.txt"
expected=$(awk -v asset="$asset" '$2 == asset && length($1) == 64 && $1 ~ /^[a-f0-9]+$/ {print $1}' "$tmp/sha256.txt")
[ "${#expected}" -eq 64 ] || fail "No valid checksum for $asset."
fetch "${base%/}/$asset" "$tmp/relay"
printf '%s  %s\n' "$expected" "$tmp/relay" | sha256sum -c - || fail "Checksum verification failed for $asset."

units=$(systemctl list-units --type=service --state=active --no-legend --no-pager --plain 'iagent-relay.service' 'iagent-relay@*.service') ||
  fail 'Could not list active Relay services.'
units=$(printf '%s\n' "$units" | awk '$1 == "iagent-relay.service" || $1 ~ /^iagent-relay@[^[:space:]]+\.service$/ {print $1}')
# Split the list into service names without expanding them as shell globs.
set -f

same_binary=0
if printf '%s  %s\n' "$expected" "$bin" | sha256sum -c --status -; then
  same_binary=1
  stale=0
  for unit in $units; do
    pid=$(systemctl show --property=MainPID --value "$unit") || fail "Could not inspect $unit."
    case "$pid" in ''|0|*[!0-9]*) continue ;; esac
    case "$(readlink "/proc/$pid/exe" 2>/dev/null || :)" in
      *' (deleted)') stale=1; break ;;
    esac
  done
  if [ "$stale" = 0 ]; then
    printf '%s\n' 'The Relay is already up to date.'
    exit 0
  fi
fi

publish_binary() {
  install -m 0755 "$1" "$bin.new" && mv -f -- "$bin.new" "$bin" || {
    rm -f -- "$bin.new"
    return 1
  }
}

restart_relays() {
  restart_failed=0
  for unit in $units; do
    if ! systemctl restart "$unit"; then
      printf '%s\n' "Could not restart $unit. Check journalctl -u $unit." >&2
      restart_failed=1
    fi
  done
  [ -z "$units" ] || sleep 1 || return 1
  for unit in $units; do
    if ! systemctl is-active --quiet "$unit"; then
      printf '%s\n' "$unit is inactive after restart. Check journalctl -u $unit." >&2
      restart_failed=1
    fi
  done
  return "$restart_failed"
}

[ "$same_binary" = 1 ] || cp -p -- "$bin" "$tmp/previous-relay"
publish_binary "$tmp/relay"
if ! restart_relays; then
  [ "$same_binary" = 0 ] || fail 'The Relay update failed. Check the services reported above.'
  publish_binary "$tmp/previous-relay" || fail 'The Relay update failed and the previous binary could not be restored.'
  restart_relays || fail 'The previous Relay binary was restored, but some services could not restart.'
  fail 'The Relay update failed. The previous binary and active services were restored.'
fi
printf '%s\n' 'The Relay update is complete.'
