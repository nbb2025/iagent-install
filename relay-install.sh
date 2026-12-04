#!/bin/sh
set -eu
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || fail 'Run the Relay installer with sudo.'
[ "$(uname -s)" = Linux ] || fail 'The Relay installer requires Linux and systemd.'
case "$(uname -m)" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) fail 'The Relay installer requires x86-64 or ARM64.' ;;
esac
for cmd in curl flock getent id install runuser sha256sum systemctl useradd; do
  command -v "$cmd" >/dev/null 2>&1 || fail "Required command missing: $cmd"
done
systemctl show --property=SystemState >/dev/null || fail 'systemd is unavailable.'
site=${1:-https://ai.iagent.dev}
port=${2:-17881}
# Validate values before writing them to a systemd ExecStart line.
case "$site" in https://*) ;; *) fail 'The control plane requires an HTTPS origin.' ;; esac
authority=${site#https://}
case "$authority" in ''|*[!a-zA-Z0-9.:[\]-]*) fail 'Invalid control-plane origin.' ;; esac
case "$port" in ''|*[!0-9]*|0*) fail 'Invalid Relay port.' ;; esac
[ "$port" -ge 1024 ] && [ "$port" -le 65535 ] || fail 'The Relay port must be between 1024 and 65535.'

key=${IAGENT_RELAY_KEY:-}
unset IAGENT_RELAY_KEY
if [ -z "$key" ] && [ ! -t 0 ]; then
  IFS= read -r key || [ -n "$key" ] || :
fi
case "$key" in iar_*) ;; *) fail 'Copy a current Relay install command from /nbb.' ;; esac
[ "${#key}" -eq 47 ] || fail 'Copy a current Relay install command from /nbb.'

state_root=/var/lib/iagent-relay
config=/etc/iagent-relay
instances=$config/instances
inst_cfg=$instances/$port
inst_state=$state_root/$port
unit=/etc/systemd/system/iagent-relay@.service
legacy_unit=/etc/systemd/system/iagent-relay.service
inst_unit="iagent-relay@$port.service"
bin=/usr/local/bin/iagent-relay
user=iagent-relay
asset=agent-linux-$arch
base=$site/install
site_host=$(printf '%s' "${authority%%:*}" | tr '[:upper:]' '[:lower:]')
if [ "${IAGENT_INSTALL_SOURCE:-}" != site ] &&
  { [ "$site_host" = ai.iagent.dev ] || [ "${IAGENT_INSTALL_SOURCE:-}" = cnb ] || [ -n "${IAGENT_CNB_BASE:-}" ]; }; then
  base=${IAGENT_CNB_BASE:-https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download}
fi

has_managed_install() {
  if [ -f "$config/service" ] || [ -f "$config/created-uid" ]; then
    return 0
  fi
  for f in "$instances"/*/service; do
    [ -f "$f" ] && return 0
  done
  return 1
}

exec 9>/run/lock/iagent-relay-install.lock
flock -n 9 || fail 'Another Relay install or uninstall is running.'
if [ -e "$legacy_unit" ] && [ ! -f "$config/service" ]; then
  fail 'A Relay service already exists outside this installer.'
fi
if [ -e "$unit" ] && ! has_managed_install; then
  fail 'A Relay service already exists outside this installer.'
fi
if [ -e "$bin" ] && ! has_managed_install; then
  fail 'A Relay binary already exists outside this installer.'
fi
if [ -f "$config/service" ]; then
  legacy_spec=$(cat "$config/service")
  legacy_port=${legacy_spec#* }
  if [ "$legacy_port" = "$port" ]; then
    if [ "$legacy_spec" != "$site $port" ]; then
      fail "Uninstall the existing Relay on port $port before changing the control plane."
    fi
    if systemctl is-active --quiet iagent-relay.service; then
      printf '%s\n' "Relay on port $port is already running. Use its current entry in /nbb."
      exit 0
    fi
    fail "Uninstall the existing Relay on port $port before reinstalling it on that port."
  fi
fi
if [ -f "$inst_cfg/service" ] && [ "$(cat "$inst_cfg/service")" != "$site $port" ]; then
  fail "Uninstall the existing Relay on port $port before changing the control plane."
fi
active=0
if systemctl is-active --quiet "$inst_unit"; then
  [ -f "$inst_cfg/service" ] && [ -s "$inst_state/relay.id" ] ||
    fail "Relay service on port $port is not a managed installation."
  active=1
fi
if [ "$active" = 0 ] && command -v ss >/dev/null 2>&1 && [ -n "$(ss -H -ltn "sport = :$port")" ]; then
  fail "TCP port $port is already in use."
fi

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
printf '%s  %s\n' "$expected" "$tmp/relay" | sha256sum -c -

install -d -m 0700 "$config" "$instances"
if ! getent passwd "$user" >/dev/null; then
  nologin=$(command -v nologin || printf '%s' /usr/sbin/nologin)
  useradd --system --user-group --home-dir "$state_root" --shell "$nologin" "$user"
  id -u "$user" > "$config/created-uid"
elif [ ! -f "$config/created-uid" ] || [ "$(cat "$config/created-uid")" != "$(id -u "$user")" ]; then
  fail 'The iagent-relay account already exists outside this installer.'
fi
install -d -m 0700 -o "$user" -g "$user" "$state_root" "$inst_state"
install -d -m 0700 "$inst_cfg"
printf '%s %s\n' "$site" "$port" > "$inst_cfg/service"
printf 'IAGENT_RELAY_CONTROL=%s\n' "$site" > "$inst_cfg/env"
publish_binary() {
  install -m 0755 "$1" "$bin.new"
  mv -f -- "$bin.new" "$bin"
}
if [ "$active" = 0 ]; then publish_binary "$tmp/relay"; fi

# Open the local firewall before enrollment so the control-plane probe can reach the node.
if command -v ufw >/dev/null 2>&1 && LC_ALL=C ufw status | grep -q '^Status: active'; then
  ufw allow "$port/tcp" comment 'iAgent Relay'
fi
if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
  firewall-cmd --add-port="$port/tcp"
  firewall-cmd --permanent --add-port="$port/tcp"
fi

if [ ! -s "$inst_state/relay.id" ]; then
  printf '%s\n' "Registering the Relay on port $port and checking inbound TLS from the control plane…"
  printf '%s' "$key" | runuser -u "$user" -- "$bin" relay -enroll -data "$inst_state" -control "$site" -listen ":$port"
fi
unset key
install -m 0600 "$inst_state/relay.id" "$inst_cfg/relay.id"
cat > "$tmp/relay@.service" <<UNIT
[Unit]
Description=iAgent Relay (%i)
Wants=network-online.target
After=network-online.target

[Service]
Type=exec
User=$user
Group=$user
EnvironmentFile=$instances/%i/env
ExecStart=$bin relay -data $state_root/%i -control \${IAGENT_RELAY_CONTROL} -listen :%i
Restart=on-failure
RestartSec=3
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
StateDirectory=iagent-relay/%i
StateDirectoryMode=0700
CapabilityBoundingSet=
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6

[Install]
WantedBy=multi-user.target
UNIT
install -m 0644 "$tmp/relay@.service" "$unit"
systemctl daemon-reload
if [ "$active" = 1 ]; then
  cp -p -- "$bin" "$tmp/previous-relay"
  publish_binary "$tmp/relay"
  if ! systemctl restart "$inst_unit" || ! sleep 1 || ! systemctl is-active --quiet "$inst_unit"; then
    publish_binary "$tmp/previous-relay"
    systemctl restart "$inst_unit" || :
    fail "Relay upgrade failed. Check journalctl -u $inst_unit."
  fi
else
  systemctl enable --now "$inst_unit"
  systemctl is-active --quiet "$inst_unit" || fail "Relay did not start. Check journalctl -u $inst_unit."
fi
printf '%s\n' "Relay is running on TCP $port."
