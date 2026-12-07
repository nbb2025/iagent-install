#!/bin/sh
set -eu
umask 077

site=${1:?Usage: codex-install.sh <server-origin> [workspace] [device-data-dir]}
site=${site%/}
cnb_base=${IAGENT_CNB_BASE:-https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download}
workspace=${2:-$(pwd)}
home_dir=${HOME%/}
ws_dir=${workspace%/}
if [ -z "$ws_dir" ] || [ "$ws_dir" = "$home_dir" ]; then
  if [ -r /dev/tty ] && [ -w /dev/tty ] && ( : </dev/tty ) 2>/dev/null; then
    printf 'Enter project workspace directory for Codex: ' >/dev/tty
    IFS= read -r workspace </dev/tty || workspace=
    ws_dir=${workspace%/}
  fi
  if [ -z "$ws_dir" ] || [ "$ws_dir" = "$home_dir" ]; then
    echo 'Please cd into your project directory (not $HOME) and re-run this command, or pass the workspace path as the 2nd argument.' >&2
    exit 1
  fi
fi
case "$(uname -s)" in
  Darwin) os=darwin; default_data="$HOME/Library/Application Support/iAgent Codex" ;;
  Linux) os=linux; default_data=${XDG_CONFIG_HOME:-"$HOME/.config"}'/iAgent Codex' ;;
  *) echo 'The Codex installer supports macOS and Linux.' >&2; exit 1 ;;
esac
case "$(uname -m)" in
  arm64|aarch64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo 'The Codex installer requires ARM64 or x86-64.' >&2; exit 1 ;;
esac
data=${3:-"$default_data"}
cache=${XDG_CACHE_HOME:-"$HOME/.cache"}/iagent-browser/codex
mkdir -p "$cache"
chmod 700 "$cache"
stage=$(mktemp -d "$cache/.install-XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
trap 'exit 1' INT HUP TERM

asset="agent-$os-$arch"
curl -fsS "$site/site-api/coding/sha256.txt" -o "$stage/sha256.txt"
checksum=$(awk -v name="$asset" '$2 == name && length($1) == 64 && $1 ~ /^[0-9a-f]+$/ { print $1 }' "$stage/sha256.txt")
[ "${#checksum}" = 64 ] || { echo 'The workbench release manifest is missing a valid Codex device binary.' >&2; exit 1; }
hash_file() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}
binary="$cache/$checksum"
if [ ! -f "$binary" ] || [ "$(hash_file "$binary")" != "$checksum" ]; then
  release_dir=${XDG_DATA_HOME:-"$HOME/.local/share"}/iagent-browser
  if [ -f "$HOME/.iagent-browser/installation" ]; then
    IFS= read -r release_dir < "$HOME/.iagent-browser/installation" || :
  fi
  current=
  if [ -f "$release_dir/current" ]; then
    IFS= read -r current < "$release_dir/current" || :
  fi
  if [ -n "$current" ] && [ -f "$current/agent" ] && [ "$(hash_file "$current/agent")" = "$checksum" ]; then
    cp "$current/agent" "$stage/agent"
  elif [ "${IAGENT_CODING_CONTROL:-}" = 1 ]; then
    curl -fsSL "${cnb_base%/}/$asset" -o "$stage/agent"
  else
    if ! curl -fsS "$site/install/$asset" -o "$stage/agent" || [ "$(hash_file "$stage/agent")" != "$checksum" ]; then
      curl -fsSL "${cnb_base%/}/$asset" -o "$stage/agent"
    fi
  fi
  [ "$(hash_file "$stage/agent")" = "$checksum" ] || { echo 'Codex device binary checksum mismatch.' >&2; exit 1; }
  chmod 700 "$stage/agent"
  mv -f "$stage/agent" "$binary"
fi
chmod 700 "$binary"
if [ -n "${IAGENT_BIND_KEY:-}" ]; then
  printf '%s\n' "$IAGENT_BIND_KEY" | "$binary" codex enroll --data "$data" --server "$site" --workspace "$workspace" --key-stdin
  unset IAGENT_BIND_KEY
else
  "$binary" codex enroll --data "$data" --server "$site" --workspace "$workspace" --key-stdin
fi
mkdir -p "$data"
chmod 700 "$data"
nohup "$binary" codex run --data "$data" </dev/null >>"$data/codex-device.log" 2>&1 &
pid=$!
attempt=0
while [ "$attempt" -lt 20 ]; do
  if status=$("$binary" codex status --data "$data" 2>/dev/null) && printf '%s\n' "$status" | grep -q '"socket":'; then
    printf '%s\n' "$status"
    exit 0
  fi
  kill -0 "$pid" 2>/dev/null || break
  attempt=$((attempt + 1))
  sleep 1
done
echo "Codex device startup failed. See $data/codex-device.log." >&2
exit 1
