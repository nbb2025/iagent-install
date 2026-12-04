#!/bin/sh
set -eu

fail() { printf '%s\n' "$*" >&2; exit 1; }
usage() {
  cat <<'EOF'
Usage:
  relay-uninstall.sh [<relay_id> [<port>] | --port <port> | --all]

With no arguments, uninstalls the only Relay instance on this machine, or
prompts/lists instances when multiple Relays are installed.
EOF
}

is_port() {
  case "${1:-}" in
    ''|*[!0-9]*|0*) return 1 ;;
  esac
  [ "$1" -ge 1024 ] && [ "$1" -le 65535 ]
}

target_id=
target_port=
mode=auto
while [ "$#" -gt 0 ]; do
  case "$1" in
    --all)
      mode=all
      shift
      ;;
    --port)
      [ "$#" -ge 2 ] || fail 'Missing port after --port.'
      is_port "$2" || fail "Invalid Relay port: $2"
      target_port=$2
      shift 2
      ;;
    --port=*)
      target_port=${1#--port=}
      is_port "$target_port" || fail "Invalid Relay port: $target_port"
      shift
      ;;
    --id)
      [ "$#" -ge 2 ] || fail 'Missing Relay ID after --id.'
      target_id=$2
      shift 2
      ;;
    --id=*)
      target_id=${1#--id=}
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    -*)
      fail "Unknown option: $1"
      ;;
    *)
      if [ -z "$target_id" ] && [ -z "$target_port" ]; then
        if is_port "$1"; then
          target_port=$1
        else
          target_id=$1
        fi
      elif [ -n "$target_id" ] && [ -z "$target_port" ]; then
        is_port "$1" || fail "Invalid Relay port: $1"
        target_port=$1
      else
        fail "Unexpected argument: $1"
      fi
      shift
      ;;
  esac
done

[ "$mode" = all ] && [ -n "$target_id$target_port" ] && fail 'Do not combine --all with a Relay ID or port.'
[ "$(id -u)" = 0 ] || fail 'Run the Relay uninstaller with sudo.'

state_root=/var/lib/iagent-relay
config=/etc/iagent-relay
instances=$config/instances
unit=/etc/systemd/system/iagent-relay@.service
legacy_unit=/etc/systemd/system/iagent-relay.service
bin=/usr/local/bin/iagent-relay
user=iagent-relay

exec 9>/run/lock/iagent-relay-install.lock
flock -n 9 || fail 'Another Relay install or uninstall is running.'

read_id_file() {
  for p in "$@"; do
    if [ -f "$p" ]; then
      cat "$p" 2>/dev/null || :
      return 0
    fi
  done
}

instance_id() {
  read_id_file "$instances/$1/relay.id" "$state_root/$1/relay.id"
}

legacy_id() {
  read_id_file "$config/relay.id" "$state_root/relay.id"
}

legacy_port() {
  spec=$(cat "$config/service" 2>/dev/null || :)
  printf '%s' "${spec#* }"
}

instance_count() {
  n=0
  [ -f "$config/service" ] && n=$((n + 1))
  for f in "$instances"/*/service; do
    [ -f "$f" ] && n=$((n + 1))
  done
  printf '%s' "$n"
}

list_installed() {
  out=$1
  if [ -f "$config/service" ]; then
    lp=$(legacy_port)
    lid=$(legacy_id)
    lspec=$(cat "$config/service" 2>/dev/null || :)
    printf '  port %s  id=%s  control=%s  unit=iagent-relay.service\n' \
      "${lp:-?}" "${lid:-unknown}" "${lspec%% *}" >&"$out"
  fi
  for f in "$instances"/*/service; do
    [ -f "$f" ] || continue
    d=${f%/service}
    p=${d##*/}
    pid=$(instance_id "$p")
    pspec=$(cat "$f" 2>/dev/null || :)
    printf '  port %s  id=%s  control=%s  unit=iagent-relay@%s.service\n' \
      "$p" "${pid:-unknown}" "${pspec%% *}" "$p" >&"$out"
  done
}

stop_relay_unit() {
  if ! systemctl disable --now "$1"; then
    # Enrollment may have completed before the unit file or daemon reload.
    load=$(systemctl show --property=LoadState --value "$1" 2>/dev/null || :)
    [ "$load" = not-found ] || fail "Could not stop $1."
  fi
}

uninstall_port() {
  p=$1
  stop_relay_unit "iagent-relay@$p.service"
  rm -rf -- "$state_root/$p" "$instances/$p"
}

uninstall_legacy() {
  stop_relay_unit iagent-relay.service
  if [ -e "$legacy_unit" ]; then
    rm -f -- "$legacy_unit"
    systemctl daemon-reload
  fi
  rm -f -- "$state_root/relay.pem" "$state_root/relay.id" "$state_root/relay.token" "$state_root/relay.lock"
  rm -f -- "$config/service" "$config/relay.id"
}

count=$(instance_count)
if [ "$count" -eq 0 ]; then
  if [ -e "$unit" ] || [ -e "$legacy_unit" ] || [ -e "$bin" ] || [ -e "$state_root" ]; then
    fail 'The Relay files belong to another installation.'
  fi
  printf '%s\n' 'Relay is already uninstalled.'
  exit 0
fi

removed=
if [ "$mode" = all ]; then
  [ -f "$config/service" ] && { lp=$(legacy_port); uninstall_legacy; removed=${removed:+$removed, }${lp:-legacy}; }
  for f in "$instances"/*/service; do
    [ -f "$f" ] || continue
    d=${f%/service}
    p=${d##*/}
    uninstall_port "$p"
    removed=${removed:+$removed, }$p
  done
elif [ -n "$target_id" ]; then
  matched_kind=
  matched_port=
  for f in "$instances"/*/service; do
    [ -f "$f" ] || continue
    d=${f%/service}
    p=${d##*/}
    if [ "$(instance_id "$p")" = "$target_id" ]; then
      matched_kind=instance
      matched_port=$p
      break
    fi
  done
  if [ -z "$matched_kind" ] && [ -f "$config/service" ] && [ "$(legacy_id)" = "$target_id" ]; then
    matched_kind=legacy
    matched_port=$(legacy_port)
  fi
  if [ -z "$matched_kind" ]; then
    printf '%s\n' 'The Relay ID on this machine differs from the command. Check the host in /nbb.' >&2
    printf '%s\n' 'Installed Relays on this machine:' >&2
    list_installed 2
    exit 1
  fi
  if [ -n "$target_port" ] && [ "$matched_port" != "$target_port" ]; then
    fail "Relay $target_id is installed on port $matched_port, not $target_port."
  fi
  if [ "$matched_kind" = instance ]; then
    uninstall_port "$matched_port"
  else
    uninstall_legacy
  fi
  removed=$matched_port
elif [ -n "$target_port" ]; then
  if [ -f "$instances/$target_port/service" ]; then
    uninstall_port "$target_port"
  elif [ -f "$config/service" ] && [ "$(legacy_port)" = "$target_port" ]; then
    uninstall_legacy
  else
    printf '%s\n' "No Relay is installed on port $target_port." >&2
    printf '%s\n' 'Installed Relays on this machine:' >&2
    list_installed 2
    exit 1
  fi
  removed=$target_port
else
  if [ "$count" -eq 1 ]; then
    if [ -f "$config/service" ]; then
      removed=$(legacy_port)
      uninstall_legacy
    else
      for f in "$instances"/*/service; do
        [ -f "$f" ] || continue
        d=${f%/service}
        p=${d##*/}
        uninstall_port "$p"
        removed=$p
        break
      done
    fi
  else
    printf '%s\n' 'Multiple Relays are installed on this machine:' >&2
    list_installed 2
    if [ -t 0 ] && [ -t 1 ]; then
      printf '%s' 'Enter port to uninstall (or all): ' >&2
      IFS= read -r choice || fail 'Cancelled.'
      choice=$(printf '%s' "$choice" | tr -d '[:space:]')
      case "$choice" in
        all)
          [ -f "$config/service" ] && { lp=$(legacy_port); uninstall_legacy; removed=${removed:+$removed, }${lp:-legacy}; }
          for f in "$instances"/*/service; do
            [ -f "$f" ] || continue
            d=${f%/service}
            p=${d##*/}
            uninstall_port "$p"
            removed=${removed:+$removed, }$p
          done
          ;;
        *)
          is_port "$choice" || fail "Invalid selection: $choice"
          if [ -f "$instances/$choice/service" ]; then
            uninstall_port "$choice"
          elif [ -f "$config/service" ] && [ "$(legacy_port)" = "$choice" ]; then
            uninstall_legacy
          else
            fail "No Relay is installed on port $choice."
          fi
          removed=$choice
          ;;
      esac
    else
      fail 'Specify which Relay to uninstall: pass <port>, <relay_id>, or --all.'
    fi
  fi
fi

remaining=$(instance_count)
if [ "$remaining" -gt 0 ]; then
  if [ -e "$unit" ]; then
    systemctl daemon-reload
  fi
  printf '%s\n' "Relay on port $removed uninstalled ($remaining Relay instance(s) still installed). Remove its node from /nbb."
  exit 0
fi

if [ -e "$unit" ]; then
  rm -f -- "$unit"
  systemctl daemon-reload
fi
rm -f -- "$bin" "$bin.new"
rm -rf -- "$state_root"
if [ -f "$config/created-uid" ] && getent passwd "$user" >/dev/null &&
  [ "$(id -u "$user")" = "$(cat "$config/created-uid")" ]; then
  userdel "$user"
fi
rm -rf -- "$config"
printf '%s\n' 'Relay uninstalled. Remove its node from /nbb.'
