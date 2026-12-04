#!/bin/sh
# Parse the complete script before doing anything, including when piped to sh.
(
set -eu
fail() { printf '%s\n' "$*" >&2; exit 1; }
purge=0
[ "${IAGENT_PURGE:-}" != 1 ] || purge=1
for arg do
  case "$arg" in
    --purge) purge=1 ;;
    -h|--help) printf '%s\n' '用法：sh uninstall.sh [--purge]'; exit 0 ;;
    *) fail "未知卸载参数：$arg" ;;
  esac
done
case "$(uname -s)" in
  Darwin) os=darwin; default_data="$HOME/Library/Application Support/iAgent Browser" ;;
  Linux) os=linux; default_data="${XDG_CONFIG_HOME:-"$HOME/.config"}/iAgent Browser" ;;
  *) fail '此卸载命令支持 macOS 和 Linux。' ;;
esac
case "$HOME" in /*) ;; *) fail '用户主目录必须是绝对路径。' ;; esac
profile="$HOME/.iagent-browser"
location="$profile/installation"
raw_base="${XDG_DATA_HOME:-"$HOME/.local/share"}/iagent-browser"
raw_data=$default_data
recorded=0
[ ! -L "$profile" ] && [ ! -L "$location" ] || fail '本机 Agent 的安装位置记录无效。'
if [ -e "$location" ]; then
  [ -f "$location" ] || fail '本机 Agent 的安装位置记录无效。'
  {
    IFS= read -r raw_base && { IFS= read -r raw_data || [ -n "$raw_data" ]; } &&
      ! { IFS= read -r extra || [ -n "$extra" ]; }
  } < "$location" || fail '本机 Agent 的安装位置记录无效。'
  recorded=1
fi

physical_dir() (
  path=$1
  while [ "$path" != / ] && [ "${path%/}" != "$path" ]; do path=${path%/}; done
  case "$path" in
    /*) ;;
    *) fail "卸载路径必须是绝对路径：$path" ;;
  esac
  case "$path" in
    */../*|*/..|*/./*|*/.|*'
'*) fail "卸载路径无效：$path" ;;
  esac
  [ ! -L "$path" ] || fail "卸载路径必须是实际目录：$path"
  suffix=
  while [ ! -d "$path" ]; do
    [ ! -e "$path" ] && [ ! -L "$path" ] || fail "卸载路径必须是实际目录：$path"
    suffix="/${path##*/}$suffix"
    path=${path%/*}
    path=${path:-/}
  done
  dir=$(CDPATH= cd -P -- "$path" && pwd -P) || exit 1
  if [ "$dir" = / ]; then printf '%s\n' "${suffix:-/}"; else printf '%s\n' "$dir$suffix"; fi
)
within() {
  case "$2/" in "$1/"*) return 0 ;; *) return 1 ;; esac
}
base=$(physical_dir "$raw_base")
data=$(physical_dir "$raw_data")
home=$(CDPATH= cd -P -- "$HOME" && pwd -P)
state="$home/.iagent-browser"
if [ "$base" = / ] || [ "$data" = / ] || within "$base" "$state" || within "$data" "$state" ||
    within "$base" "$data" || within "$data" "$base"; then
  fail 'Agent 安装目录和数据目录必须各自独立，且不能包含用户主目录或安装记录。'
fi
for dir in "$base" "$data"; do
  [ ! -e "$dir/.git" ] && [ ! -L "$dir/.git" ] || fail "卸载路径包含 Git 项目：$dir"
done
if [ "$purge" = 1 ] && [ -d "$data" ] && [ "$data" != "$(physical_dir "$default_data")" ]; then
  [ "$recorded" = 1 ] && [ -f "$data/device.key" ] && [ ! -L "$data/device.key" ] &&
    [ "$(wc -c < "$data/device.key" | tr -d '[:space:]')" = 32 ] || fail "无法确认是 Agent 数据目录：$data"
  for entry in "$data"/* "$data"/.[!.]* "$data"/..?*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    case "${entry##*/}" in
      device.key|device.json|device.lock|agent-control|sessions|paseo|workspaces|pairing|history) continue ;;
      .iagent-*) if [ -f "$entry" ] && [ ! -L "$entry" ]; then continue; fi ;;
    esac
    fail "Agent 数据目录包含其他文件：$entry"
  done
fi

# Prefer the native uninstaller. Unknown subcommands and damaged binaries use
# the standalone path below; a supported uninstaller's failure is reported.
if [ -f "$base/current" ] && [ ! -L "$base/current" ] && [ ! -L "$base/releases" ]; then
  IFS= read -r release < "$base/current" || release=
  case "$release" in
    "$raw_base/releases/"*|"$base/releases/"*)
      name=${release##*/}
      if [ -n "$name" ] && [ "$name" != . ] && [ "$name" != .. ] &&
          { [ "$release" = "$raw_base/releases/$name" ] || [ "$release" = "$base/releases/$name" ]; } &&
          [ -d "$release" ] && [ ! -L "$release" ] &&
          [ -f "$release/agent" ] && [ -x "$release/agent" ] && [ ! -L "$release/agent" ] &&
          help=$("$release/agent" uninstall -h 2>&1); then
        case "$help" in
          *-install-root*-purge*)
            set -- uninstall -install-root "$raw_base"
            [ "$purge" = 0 ] || set -- "$@" -purge
            exec "$release/agent" "$@" ;;
        esac
      fi ;;
  esac
fi

live_stage() {
  case "${1##*/}" in
    .install.*-*) pid=${1##*/}; pid=${pid#.install.} ;;
    .stage-*-*) pid=${1##*/}; pid=${pid#.stage-} ;;
    *) return 1 ;;
  esac
  pid=${pid%%-*}
  case "$pid" in ''|0|*[!0-9]*) return 1 ;; esac
  [ -d "$1" ] && [ ! -L "$1" ] && kill -0 "$pid" 2>/dev/null
}
for dir in "$base"/.install.* "$base"/.stage-*; do
  if live_stage "$dir"; then fail '另一项 Agent 安装仍在进行，请稍后重试。'; fi
done

installed_pids() {
  snapshot=$(ps -axww -o pid=,command=) || fail '无法确认本机 Agent 进程。'
  printf '%s\n' "$snapshot" | IAGENT_BASE="$base" IAGENT_RAW_BASE="$raw_base" \
      IAGENT_DATA="$data" IAGENT_RAW_DATA="$raw_data" awk '
    function installed(cmd, dir,  prefix, tail, slash, release, start) {
      prefix = dir "/releases/"
      if (index(cmd, prefix) != 1) return 0
      tail = substr(cmd, length(prefix) + 1)
      slash = index(tail, "/")
      if (slash < 2) return 0
      release = prefix substr(tail, 1, slash - 1)
      start = release "/agent agent -runtime " release "/runtime/"
      if (index(cmd, start) != 1) return 0
      tail = substr(cmd, length(start) + 1)
      if (tail == "pi.mjs" || tail == "paseo.mjs") return 1
      if (index(tail, "pi.mjs -data ") == 1) tail = substr(tail, 14)
      else if (index(tail, "paseo.mjs -data ") == 1) tail = substr(tail, 17)
      else return 0
      return tail == ENVIRON["IAGENT_DATA"] || tail == ENVIRON["IAGENT_RAW_DATA"]
    }
    $1 ~ /^[0-9]+$/ && $1 > 1 {
      pid = $1
      sub(/^[[:blank:]]*[0-9]+[[:blank:]]+/, "")
      if (installed($0, ENVIRON["IAGENT_BASE"]) || installed($0, ENVIRON["IAGENT_RAW_BASE"])) print pid
    }'
}
port=
token=
if [ -f "$data/device.json" ] && [ ! -L "$data/device.json" ] &&
    [ -f "$data/agent-control" ] && [ ! -L "$data/agent-control" ] && command -v curl >/dev/null 2>&1; then
  # device.json stores connection settings as a JSON string.
  port=$(awk '
    match($0, /"connection"[[:space:]]*:[[:space:]]*"/) {
      rest = substr($0, RSTART + RLENGTH)
      if (!match(rest, /^([^"\\]|\\.)*"/)) next
      settings = substr(rest, 1, RLENGTH - 1)
      if (match(settings, /\\"port\\"[[:space:]]*:[[:space:]]*[0-9]+/)) {
        port = substr(settings, RSTART, RLENGTH)
        sub(/.*:/, "", port)
        if (port + 0 > 0 && port + 0 <= 65535) print port + 0
        exit
      }
    }' "$data/device.json")
  token=$(cat "$data/agent-control")
  case "$token" in *[!a-zA-Z0-9_-]*) token= ;; esac
  [ "${#token}" = 43 ] || token=
fi
control() {
  [ -n "$port" ] && [ -n "$token" ] || return 1
  status=$(printf 'header = "Authorization: Bearer %s"\n' "$token" |
    curl -q -K - --noproxy '*' --max-time 2 -s -X "$1" -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/_iagent/$2") || return 1
  [ "$status" = "$3" ]
}

pids=$(installed_pids)
if [ -z "$pids" ] && control GET instance 200; then
  fail '当前 Agent 由另一启动方式管理，请先退出该实例。'
fi
graceful=0

if [ "$os" = darwin ]; then
  plist="$HOME/Library/LaunchAgents/dev.iagent.agent.plist"
  domain="gui/$(id -u)"
  if ! launchctl bootout "$domain" "$plist" >/dev/null 2>&1 &&
      launchctl list dev.iagent.agent >/dev/null 2>&1; then
    launchctl unload -w "$plist" >/dev/null 2>&1 || :
  fi
  rm -f -- "$plist" "$profile/service-macos"
else
  config=${XDG_CONFIG_HOME:-}
  case "$config" in /*) ;; *) config="$HOME/.config" ;; esac
  units="$config/systemd/user"
  XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
  export XDG_RUNTIME_DIR
  systemctl --user disable --now iagent-agent.service >/dev/null 2>&1 || :
  rm -f -- "$units/default.target.wants/iagent-agent.service" "$units/iagent-agent.service" "$profile/service-linux"
  systemctl --user daemon-reload >/dev/null 2>&1 || :
fi

if [ -n "$pids" ] && control POST stop 204; then graceful=1; fi
if [ "$graceful" = 0 ]; then
  # Never signal an unverified PID from agent.pid.
  for pid in $(installed_pids); do kill -TERM "$pid" 2>/dev/null || :; done
fi
attempt=0
while [ -n "$(installed_pids)" ]; do
  [ "$attempt" -lt 15 ] || fail 'Agent 未完全退出，请稍后重试。'
  attempt=$((attempt + 1))
  sleep 1
done
if control GET instance 200; then fail 'Agent 仍在运行，请稍后重试。'; fi

remove_tree() {
  if [ -d "$1" ] && [ ! -L "$1" ]; then
    repositories=$(find "$1" -name .git -print -prune)
    [ -z "$repositories" ] || fail "卸载路径包含 Git 项目：$1"
  fi
  rm -rf -- "$1"
}
for dir in "$base/releases" "$base"/node-* "$base"/.install.* "$base"/.stage-* "$base/.install-lock"; do
  if ! live_stage "$dir"; then remove_tree "$dir"; fi
done
rm -f -- "$base/start" "$base/start.cmd" "$base/start.ps1" "$base/current" "$base/current.json" "$base/agent.pid" "$base/agent.log"
rmdir -- "$base" 2>/dev/null || :
if [ "$purge" = 1 ]; then
  remove_tree "$data"
else
  rm -f -- "$data/agent-control" "$data/device.lock"
fi
rm -f -- "$location"
printf '%s\n' 'Agent 已卸载。'
if [ "$purge" = 1 ]; then
  printf '已删除本机绑定和会话数据：%s\n' "$data"
else
  printf '已保留本机绑定和会话数据：%s\n' "$data"
fi
)
