#!/bin/sh
set -eu
umask 077
key=${IAGENT_BIND_KEY:-}
update=${IAGENT_UPDATE:-0}
control=${IAGENT_CODING_CONTROL:-0}
if [ "$update" != 1 ] && [ -z "$key" ]; then echo '请从工作台复制完整安装命令' >&2; exit 1; fi
unset IAGENT_BIND_KEY IAGENT_UPDATE IAGENT_CODING_CONTROL
site=${1:?缺少工作台地址}
pin=${2:-}
cnb_base=${IAGENT_CNB_BASE:-https://cnb.cool/ai.iagent.dev/iagent-install/-/releases/latest/download}
site_authority=${site#https://}
site_authority=${site_authority%%/*}
site_host=$(printf '%s' "${site_authority%%:*}" | tr '[:upper:]' '[:lower:]')
case "$site" in
  https://*) case "$site_authority" in *@*) site_host= ;; esac ;;
  *) site_host= ;;
esac
use_cnb=0
if [ -z "$pin" ] && [ "${IAGENT_INSTALL_SOURCE:-}" != site ] &&
  { [ "$site_host" = ai.iagent.dev ] || [ "${IAGENT_INSTALL_SOURCE:-}" = cnb ] || [ -n "${IAGENT_CNB_BASE:-}" ]; }; then
  use_cnb=1
fi
case "$(uname -s)" in Darwin) os=darwin ;; Linux) os=linux ;; *) echo '此安装命令支持 macOS 和 Linux。' >&2; exit 1 ;; esac
case "$(uname -m)" in arm64|aarch64) arch=arm64; node_arch=arm64 ;; x86_64|amd64) arch=amd64; node_arch=x64 ;; *) echo '此安装命令需要 ARM64 或 x86-64。' >&2; exit 1 ;; esac
base=${XDG_DATA_HOME:-"$HOME/.local/share"}/iagent-browser
location="$HOME/.iagent-browser/installation"
if [ -f "$location" ]; then IFS= read -r base < "$location"; fi
case "$base" in /*) ;; *) echo 'Agent 安装目录必须是绝对路径' >&2; exit 1;; esac
mkdir -p "$base/releases"
tmp=$(mktemp -d "$base/.install.$$-XXXXXXXX")
node_probe_pids=
stop_node_probes() {
  if [ -n "$node_probe_pids" ]; then
    kill $node_probe_pids 2>/dev/null || :
    wait $node_probe_pids 2>/dev/null || :
    node_probe_pids=
  fi
}
trap 'stop_node_probes; rm -rf "$tmp" || :' EXIT
trap 'exit 1' HUP INT TERM
download() {
  if [ -t 2 ]; then
    curl -fS --progress-bar "$@"
  else
    curl -fsS "$@"
  fi
}
fetch() {
  printf '  正在下载 %s\n' "$1" >&2
  if [ -n "$pin" ]; then
    download --cacert "$tmp/workbench.pem" "$site/install/$1" -o "$2"
  else
    download "$site/install/$1" -o "$2"
  fi
}
fetch_asset() {
  name=$1
  dest=$2
  expected_sha=$3
  if [ "$use_cnb" = 1 ]; then
    printf '  正在下载 %s\n' "$name" >&2
    download -L "${cnb_base%/}/$name" -o "$dest"
    verify "$dest" "$expected_sha"
    return 0
  fi
  fetch "$name" "$dest"
}
printf '%s\n' '[1/6] 获取版本清单' >&2
if [ -n "$pin" ]; then
  printf '%s\n' '  正在下载工作台证书' >&2
  download -k --pinnedpubkey "$pin" "$site/install/workbench.pem" -o "$tmp/workbench.pem"
fi
hash_file() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}
verify() {
  [ "$(hash_file "$1")" = "$2" ] || { echo '安装包校验失败，请重新执行安装命令。' >&2; exit 1; }
}
binary="agent-$os-$arch"
if [ "$control" = 1 ]; then
  download "$site/site-api/coding/sha256.txt" -o "$tmp/manifest"
else
  fetch sha256.txt "$tmp/manifest"
fi
digest() {
  awk -v name="$1" '$2 == name && length($1) == 64 && $1 ~ /^[0-9a-f]+$/ {print $1}' "$tmp/manifest"
}
agent_sha=$(digest "$binary")
runtime_sha=$(digest pi-runtime.tar.gz)
code_sha=$(digest runtime-code.tar.gz)
deps_sha=$(digest runtime-deps.tar.gz)
split=0
if [ "${#code_sha}" = 64 ] && [ "${#deps_sha}" = 64 ]; then
  split=1
  if [ -z "$runtime_sha" ]; then
    printf '%s %s' "$code_sha" "$deps_sha" > "$tmp/runtime-digests"
    runtime_sha=$(hash_file "$tmp/runtime-digests")
  fi
fi
[ "${#agent_sha}" = 64 ] && [ "${#runtime_sha}" = 64 ] || { echo '工作台安装包清单无效' >&2; exit 1; }
computer_asset=
computer_sha=
if [ "$os" = darwin ]; then
  computer_asset="computer-darwin-$arch"
  computer_sha=$(digest "$computer_asset")
fi
release_runtime_sha=$runtime_sha
if [ -n "$computer_sha" ]; then
  printf '%s %s' "$runtime_sha" "$computer_sha" > "$tmp/release-digests"
  release_runtime_sha=$(hash_file "$tmp/release-digests")
fi
version="$agent_sha-$release_runtime_sha"
release="$base/releases/$version"
installer="$release/agent"
staging=
printf '%s\n' '[2/6] 准备 Agent 主程序' >&2
if [ ! -d "$release" ]; then
  installer="$tmp/agent"
  current=
  if [ -f "$base/current" ]; then
    IFS= read -r current < "$base/current" || current=
  fi
  if [ "$split" = 1 ] && [ -n "$current" ] && [ -f "$current/agent" ] && [ "$(hash_file "$current/agent")" = "$agent_sha" ]; then
    printf '%s\n' '  复用已校验的本地 Agent 主程序' >&2
    cp "$current/agent" "$installer"
  else
    fetch_asset "$binary" "$installer" "$agent_sha"
  fi
  verify "$installer" "$agent_sha"
  chmod 700 "$installer"
  # Allow for the compressed archive, its extracted files and portable Node.
  free_kb=$(LC_ALL=C df -Pk "$tmp" 2>/dev/null | awk 'NR == 2 && $4 ~ /^[0-9]+$/ {print $4}')
  if [ "${free_kb:-0}" -lt 1048576 ]; then
    "$installer" setup -install-root "$base" -prune >/dev/null 2>&1 || :
  fi
  staging="$tmp"
  build="$tmp/release"
  mkdir "$build"
  cp "$installer" "$build/agent"
  printf '%s\n' '[3/6] 准备运行时组件' >&2
  stage_runtime() {
    part=$1
    sha=$2
    archive="runtime-$part.tar.gz"
    "$installer" setup -install-root "$base" -staging-dir "$tmp" -stage-runtime "$part" -runtime-sha "$sha"
    if [ ! -f "$build/.$part.sha256" ]; then
      fetch_asset "$archive" "$tmp/$archive" "$sha"
      "$installer" setup -install-root "$base" -staging-dir "$tmp" -stage-runtime "$part" -runtime-sha "$sha"
      rm -f "$tmp/$archive" || :
    fi
  }
  if [ "$split" = 1 ]; then
    stage_runtime code "$code_sha"
    stage_runtime deps "$deps_sha"
  else
    fetch_asset pi-runtime.tar.gz "$tmp/runtime.tgz" "$runtime_sha"
    verify "$tmp/runtime.tgz" "$runtime_sha"
    printf '%s\n' '  正在解压 pi-runtime.tar.gz' >&2
    tar -xzf "$tmp/runtime.tgz" -C "$build"
    rm -f "$tmp/runtime.tgz" || :
  fi
  if [ -n "$computer_sha" ]; then
    if [ -n "$current" ] && [ -f "$current/iagent-computer" ] && [ "$(hash_file "$current/iagent-computer")" = "$computer_sha" ]; then
      cp "$current/iagent-computer" "$build/iagent-computer"
    else
      fetch_asset "$computer_asset" "$build/iagent-computer" "$computer_sha"
    fi
    verify "$build/iagent-computer" "$computer_sha"
    chmod 700 "$build/iagent-computer"
  fi
else
  printf '%s\n' '  复用已安装的 Agent 主程序' '[3/6] 复用已安装的运行时组件' >&2
fi

# Keep the portable runtime under this installation if needed.
printf '%s\n' '[4/6] 检查 Node.js' >&2
node_dist="node-v24.21.0-$os-$node_arch"
node_dir="$base/$node_dist"
node_usable() {
  [ -x "$1" ] && "$1" -e 'const [m,n]=process.versions.node.split(".").map(Number);process.exit(m>22 || (m===22 && n>=19) ? 0 : 1)' 2>/dev/null
}
probe_node_mirror() {
  probe_pid=
  probe_cancelled=0
  cancel_node_probe() {
    # TERM can arrive before the background curl PID has been assigned.
    if [ -z "$probe_pid" ]; then probe_cancelled=1; return; fi
    kill "$probe_pid" 2>/dev/null || :
    wait "$probe_pid" 2>/dev/null || :
    exit 1
  }
  trap cancel_node_probe TERM
  curl -fsI -L --connect-timeout 2 --max-time 3 "$1/$node_dist.tar.gz" >/dev/null 2>&1 &
  probe_pid=$!
  if [ "$probe_cancelled" = 1 ]; then cancel_node_probe; fi
  if wait "$probe_pid"; then
    # Noclobber lets only the first successful probe publish its URL.
    set -C
    printf '%s\n' "$1" 2>/dev/null > "$tmp/node-route" || :
  fi
}
node_path="$node_dir/bin/node"
if node_usable "$node_path"; then
  printf '%s\n' '  使用已安装的便携版 Node.js' >&2
elif node_path=$(command -v node) && node_usable "$node_path"; then
  printf '%s\n' '  使用本机可用的 Node.js' >&2
else
  case "$os-$node_arch" in
    darwin-arm64) node_sha=bed7eea5325e1108f32ce5228ddd6a5f0f08a499ee42aa7442aea583702f6057 ;;
    darwin-x64) node_sha=1462cb3b3046b815cf8ea436d3da450ec1a9f11dac7e5a46b0ada5305d7e8097 ;;
    linux-arm64) node_sha=724282c3b43aec998aa9527380465b45d229e021b58035f5f4f63095eabfe5d5 ;;
    linux-x64) node_sha=6e1db87ef58b8819e5d5402eff1536491b18edd8eb7bee5ef7897876e88dc5ff ;;
  esac
  printf '%s\n' '  正在下载便携版 Node.js' >&2
  node_mirrors="https://mirrors.cloud.tencent.com/nodejs-release/v24.21.0 https://cdn.npmmirror.com/binaries/node/v24.21.0 https://nodejs.org/dist/v24.21.0"
  probe_interrupted=0
  trap 'probe_interrupted=1' HUP INT TERM
  for node_mirror in $node_mirrors; do
    probe_node_mirror "$node_mirror" &
    node_probe_pids="$node_probe_pids $!"
  done
  trap 'exit 1' HUP INT TERM
  [ "$probe_interrupted" = 0 ] || exit 1
  polls=0
  while [ ! -s "$tmp/node-route" ] && [ "$polls" -lt 128 ]; do
    probe_running=0
    for probe_pid in $node_probe_pids; do
      if kill -0 "$probe_pid" 2>/dev/null; then probe_running=1; break; fi
    done
    [ "$probe_running" = 1 ] || break
    sleep 0.025
    polls=$((polls + 1))
  done
  stop_node_probes
  if [ -s "$tmp/node-route" ] && IFS= read -r node_winner < "$tmp/node-route"; then
    fallback_mirrors=$node_mirrors
    node_mirrors=$node_winner
    for node_mirror in $fallback_mirrors; do
      if [ "$node_mirror" != "$node_winner" ]; then node_mirrors="$node_mirrors $node_mirror"; fi
    done
  fi
  node_ok=0
  for node_mirror in $node_mirrors; do
    if download -L "$node_mirror/$node_dist.tar.gz" -o "$tmp/node.tgz" && [ "$(hash_file "$tmp/node.tgz")" = "$node_sha" ]; then
      node_ok=1
      break
    fi
    rm -f "$tmp/node.tgz" || :
  done
  [ "$node_ok" = 1 ] || { echo '安装包校验失败，请重新执行安装命令。' >&2; exit 1; }
  printf '%s\n' '  正在解压便携版 Node.js' >&2
  tar -xzf "$tmp/node.tgz" -C "$tmp" "$node_dist/bin/node"
  node_path="$node_dir/bin/node"
  if ! node_usable "$node_path"; then
    rm -rf "$node_dir"
    mv "$tmp/$node_dist" "$base/" || node_usable "$node_path"
  fi
  hash -r 2>/dev/null || :
fi
if ! node_path=$("$node_path" -p 'process.execPath' 2>/dev/null) || ! node_usable "$node_path"; then
  printf '%s\n' 'Agent 需要可执行的 Node.js 22.19.0 或更高版本。' >&2
  exit 1
fi
set -- setup -install-root "$base" -release "$release" -node "$node_path" -web "$site"
if [ -n "$staging" ]; then set -- "$@" -staging-dir "$staging"; fi
if [ -n "$pin" ]; then set -- "$@" -ca "$tmp/workbench.pem"; fi
if [ "$update" = 1 ]; then set -- "$@" -update; fi
if [ "$control" = 1 ]; then set -- "$@" -control-plane; fi
# Setup publishes the staging directory, starts the Agent and prunes after committing current.
printf '%s\n' '[5/6] 校验版本、绑定设备并启动 iAgent' >&2
run_setup() {
  setup_rc=0
  printf '%s\n' "$key" | "$installer" "$@" 2>"$tmp/setup.err" || setup_rc=$?
  cat "$tmp/setup.err" >&2
  return "$setup_rc"
}
find_running_agents() {
  lock_pids=
  if [ "$os" = linux ] && command -v ss >/dev/null 2>&1; then
    lock_pids=$(ss -H -lunp 'sport = :17891' 2>/dev/null | sed -n 's/.*pid=\([0-9][0-9]*\).*/\1/p' || :)
  elif command -v lsof >/dev/null 2>&1; then
    lock_pids=$(lsof -nP -t -iUDP:17891 2>/dev/null || :)
  fi
  LC_ALL=C ps -axww -o pid=,uid=,stat=,args= | awk -v lock_pids="$lock_pids" '
    BEGIN {
      count = split(lock_pids, pids, /[[:space:]]+/)
      for (i = 1; i <= count; i++) owns_lock[pids[i]] = 1
    }
    $1 > 1 && $2 ~ /^[0-9]+$/ && $3 !~ /^Z/ {
      pid = $1
      uid = $2
      sub(/^[[:blank:]]*[0-9]+[[:blank:]]+[0-9]+[[:blank:]]+[^[:blank:]]+[[:blank:]]+/, "")
      if ($0 ~ /^(([^[:blank:]]*\/)?(sh|dash|bash) )?\/.*\/\.iagent-browser\/service-(linux|macos)([[:blank:]]|$)/)
        print pid, uid, "supervisor", $0
      else if ($0 ~ /^(([^[:blank:]]*\/)?(sh|dash|bash) )?\/.*\/releases\/[^\/]+\/agent( agent -runtime |$)/ ||
          (owns_lock[pid] && $0 ~ /^(.*\/)?(iagent-browser|agent) agent([[:blank:]]|$)/))
        print pid, uid, "agent", $0
    }'
}
macos_login_home() {
  dscacheutil -q user -a uid "$1" 2>/dev/null | sed -n 's/^dir: //p'
}
stop_user_service() (
  uid=$1
  runtime_dir="/run/user/$uid"
  case "$os" in
    darwin)
      [ "$uid" != "$(id -u)" ] || [ "$(macos_login_home "$uid")" = "$HOME" ] || return 1
      launchctl bootout "gui/$uid/dev.iagent.agent" >/dev/null 2>&1
      ;;
    linux)
      if [ "$uid" = "$(id -u)" ]; then
        XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-"$runtime_dir"} systemctl --user disable --now iagent-agent.service >/dev/null 2>&1
      else
        username=$(id -nu "$uid" 2>/dev/null || getent passwd "$uid" 2>/dev/null | cut -d: -f1)
        [ -n "$username" ] || return 1
        if systemctl --user --machine="$username@.host" disable --now iagent-agent.service >/dev/null 2>&1; then
          return 0
        fi
        runuser -u "$username" -- env XDG_RUNTIME_DIR="$runtime_dir" DBUS_SESSION_BUS_ADDRESS="unix:path=$runtime_dir/bus" \
          systemctl --user disable --now iagent-agent.service >/dev/null 2>&1
      fi
      ;;
  esac
)
signal_if_current() {
  signal=$1
  pid=$2
  expected=$3
  current=$(find_running_agents | awk -v pid="$pid" '$1 == pid')
  if [ "$expected" = "$current" ]; then
    kill "-$signal" "$pid" 2>/dev/null || :
  fi
}
stop_agent_processes() (
  role=$1
  allowed_uids=$2
  for signal in TERM KILL; do
    snapshot=$(find_running_agents | awk -v role="$role" '$3 == role')
    [ -n "$snapshot" ] || return 0
    for uid in $(printf '%s\n' "$snapshot" | awk '{print $2}' | sort -u); do
      case " $allowed_uids " in *" $uid "*) ;; *) return 1 ;; esac
    done
    printf '%s\n' "$snapshot" | while IFS= read -r row; do
      signal_if_current "$signal" "${row%% *}" "$row"
    done
    tries=0
    while [ "$tries" -lt 5 ]; do
      remaining=$(find_running_agents | awk -v role="$role" '$3 == role')
      [ -n "$remaining" ] || return 0
      sleep 1
      tries=$((tries + 1))
    done
  done
  [ -z "$(find_running_agents | awk -v role="$role" '$3 == role')" ]
)
stop_running_agents() (
  [ -n "$1" ] || { printf '%s\n' '未能从进程表定位旧 Agent 进程，请手动检查并停止后重试。' >&2; return 1; }
  my_uid=$(id -u)
  owners=$(printf '%s\n' "$1" | awk '!seen[$2]++ { print $2 }' | paste -sd ' ' -)
  bus_unavailable=0
  for uid in $owners; do
    if [ "$uid" != "$my_uid" ] && [ "$my_uid" -ne 0 ]; then
      username=$(id -nu "$uid" 2>/dev/null || printf 'UID %s' "$uid")
      printf '旧 Agent 由系统用户 %s 运行，请切回该账号或使用 sudo 重跑。\n' "$username" >&2
      return 1
    fi
  done
  for uid in $owners; do
    if ! stop_user_service "$uid"; then
      bus_unavailable=1
      if [ "$os" = linux ] && [ "$uid" != "$my_uid" ]; then
        username=$(id -nu "$uid" 2>/dev/null || :)
        if [ -n "$username" ]; then
          # Resolve the login directory and remove its enablement as the old
          # account, so root never follows paths controlled by that user.
          runuser -u "$username" -- sh -c '
            rm -f -- "$HOME/.config/systemd/user/default.target.wants/iagent-agent.service"
          ' >/dev/null 2>&1 || :
        fi
      fi
    fi
  done
  # A surviving supervisor can restart the Agent as soon as it releases its lock.
  if ! stop_agent_processes supervisor "$owners" || ! stop_agent_processes agent "$owners"; then
    printf '%s\n' '旧 Agent 或其守护进程未完全退出，已停止覆盖安装。' >&2
    return 1
  fi
  if [ "$os" = linux ] && [ "$bus_unavailable" = 1 ]; then
    # The legacy unit retries after four seconds on a failed supervisor exit.
    sleep 5
  fi
  if [ -n "$(find_running_agents)" ] || ! "$installer" setup -install-root "$base" -check-idle; then
    printf '%s\n' '旧 Agent 仍占用本机实例锁或已被自动拉起，已停止覆盖安装。' >&2
    return 1
  fi
)

if ! run_setup "$@"; then
  if grep -qE '本机已有 iAgent Agent 在运行，无法从当前配置确认实例|本机已有旧版 Agent|旧 Agent 未完全退出' "$tmp/setup.err"; then
    running_agents=$(find_running_agents)
    choice=2
    if [ "${IAGENT_REPLACE:-0}" = 1 ]; then
      choice=1
    elif [ -t 2 ] && ( : </dev/tty ) 2>/dev/null; then
      printf '\n检测到本机已有运行中的 iAgent Agent：\n' >&2
      if [ -n "$running_agents" ]; then
        printf '%s\n' "$running_agents" | while IFS= read -r line; do
          printf '  %s\n' "$line" >&2
        done
      else
        printf '  （占用本机锁 127.0.0.1:17891，未能从进程表定位详情）\n' >&2
      fi
      printf '\n请选择：\n' >&2
      printf '  [1] 停止旧 Agent 并覆盖安装到当前账号 (%s)\n' "$(id -un)" >&2
      printf '  [2] 退出，保留当前运行中的 Agent\n' >&2
      printf '请输入选项 [1/2]（默认 2）: ' >&2
      IFS= read -r choice </dev/tty || choice=2
    else
      if [ -n "$running_agents" ]; then
        printf '\n当前运行中的 Agent 进程：\n%s\n' "$running_agents" >&2
      fi
      printf '提示：在交互终端重跑可选择覆盖安装，或设置 IAGENT_REPLACE=1 自动停止旧 Agent 并覆盖安装。\n' >&2
      exit 1
    fi
    case "$choice" in
      1|y|Y)
        if ! stop_running_agents "$running_agents"; then
          exit 1
        fi
        printf '%s\n' '  已停止旧 Agent，正在重新绑定并启动…' >&2
        run_setup "$@" || exit $?
        ;;
      *)
        printf '%s\n' '已取消安装，原有 Agent 未受影响。' >&2
        exit 1
        ;;
    esac
  else
    exit 1
  fi
fi
write_agent_supervisor() {
  script_dir="$HOME/.iagent-browser"
  mkdir -p "$script_dir"
  service_tmp=$(mktemp "$script_dir/.service.XXXXXXXX")
  cat > "$service_tmp" <<'SUPERVISOR'
#!/bin/sh
set -eu
location="$HOME/.iagent-browser/installation"
{ IFS= read -r base; IFS= read -r data; } < "$location"
current() { { IFS= read -r release; IFS= read -r node; } < "$base/current"; }
stop_agent() {
  current
  "$node" --input-type=module - "$data" <<'STOP' || :
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
const dir = process.argv[2]
const device = JSON.parse(readFileSync(join(dir, 'device.json'), 'utf8'))
const { port } = JSON.parse(device.connection)
if (!Number.isInteger(port) || port < 1 || port > 65535) process.exit(1)
const token = readFileSync(join(dir, 'agent-control'), 'utf8')
await fetch('http://127.0.0.1:' + port + '/_iagent/stop', {
  method: 'POST', headers: { Authorization: 'Bearer ' + token },
  redirect: 'error', signal: AbortSignal.timeout(3000)
}).catch(() => {})
STOP
}
trap 'stop_agent || :; exit 0' TERM INT
agent_alive() {
  case "$(uname -s)" in
    Linux) [ "$(readlink "/proc/$pid/exe" 2>/dev/null || :)" = "$release/agent" ] ;;
    Darwin)
      cmd=$(ps -ww -p "$pid" -o args= 2>/dev/null) || return 1
      case "$cmd" in "$release/agent agent -runtime "*) return 0 ;; *) return 1 ;; esac
      ;;
    *) return 1 ;;
  esac
}
while :; do
  "$base/start"
  IFS= read -r pid < "$base/agent.pid"
  case "$pid" in ''|*[!0-9]*) exit 1 ;; esac
  current
  while agent_alive; do sleep 3; done
  sleep 1
done
SUPERVISOR
  chmod 700 "$service_tmp"
  mv -f "$service_tmp" "$script_dir/service-$1"
}
configure_macos_login() {
  launch_dir="$HOME/Library/LaunchAgents"
  mkdir -p "$launch_dir"
  definition="$tmp/dev.iagent.agent.plist"
  /usr/bin/plutil -create xml1 "$definition"
  /usr/bin/plutil -insert Label -string dev.iagent.agent "$definition"
  /usr/bin/plutil -insert ProgramArguments -array "$definition"
  write_agent_supervisor macos
  /usr/bin/plutil -insert ProgramArguments.0 -string "$HOME/.iagent-browser/service-macos" "$definition"
  /usr/bin/plutil -insert RunAtLoad -bool YES "$definition"
  /usr/bin/plutil -insert KeepAlive -bool YES "$definition"
  /usr/bin/plutil -insert ThrottleInterval -integer 4 "$definition"
  /usr/bin/plutil -lint "$definition" >/dev/null
  # Stage on the destination volume, including when XDG_DATA_HOME is on an external disk.
  staged=$(mktemp "$launch_dir/.iagent.XXXXXXXX")
  plist="$launch_dir/dev.iagent.agent.plist"
  changed=0
  if ! cmp -s "$definition" "$plist"; then changed=1; fi
  if ! cp "$definition" "$staged" || ! mv -f "$staged" "$plist"; then
    rm -f "$staged"
    return 1
  fi
  login_uid=$(id -u)
  if [ "$(macos_login_home "$login_uid")" != "$HOME" ]; then
    printf '%s\n' '已登记 iAgent 登录自启。'
    return 0
  fi
  domain="gui/$login_uid"
  if [ "$changed" = 1 ]; then
    launchctl bootout "$domain/dev.iagent.agent" >/dev/null 2>&1 || :
  fi
  if launchctl print "$domain/dev.iagent.agent" >/dev/null 2>&1 ||
      launchctl bootstrap "$domain" "$plist" >/dev/null 2>&1; then
    printf '%s\n' '已在当前登录会话启用 iAgent 自启。'
  else
    printf '%s\n' '已登记 iAgent 自启，将在此用户下次登录时加载。' >&2
  fi
}
configure_linux_service() {
  # Every launch goes through installed-start. It holds the same machine-wide
  # installer lock as an update and checks the authenticated running instance.
  units=${XDG_CONFIG_HOME:-"$HOME/.config"}/systemd/user
  mkdir -p "$units/default.target.wants"
  write_agent_supervisor linux
  unit_tmp=$(mktemp "$units/.iagent-agent.XXXXXXXX")
  cat > "$unit_tmp" <<'UNIT'
[Unit]
Description=iAgent device agent

[Service]
Type=simple
ExecStart="%h/.iagent-browser/service-linux"
Restart=on-failure
RestartSec=4s
TimeoutStopSec=20s

[Install]
WantedBy=default.target
UNIT
  chmod 644 "$unit_tmp"
  mv -f "$unit_tmp" "$units/iagent-agent.service"
  ln -snf ../iagent-agent.service "$units/default.target.wants/iagent-agent.service"
  user_name=$(id -un)
  if command -v loginctl >/dev/null && [ ! -e "/var/lib/systemd/linger/$user_name" ] && ! loginctl --no-ask-password enable-linger "$user_name" >/dev/null 2>&1; then
    printf '要在服务器无人登录时运行，请由管理员执行 sudo loginctl enable-linger %s\n' "$user_name" >&2
  fi
  XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}
  export XDG_RUNTIME_DIR
  if systemctl --user daemon-reload >/dev/null 2>&1 && systemctl --user start iagent-agent.service; then
    printf '%s\n' '已启用 iAgent 用户服务。'
  else
    printf '%s\n' '已登记 iAgent 用户服务，用户服务管理器启动后会自动运行。' >&2
  fi
}
printf '%s\n' '[6/6] 配置 iAgent 自启' >&2
if [ "$os" = darwin ]; then
  configure_macos_login
elif [ "$os" = linux ] && [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
  configure_linux_service
fi
printf '%s\n' 'iAgent 安装或更新完成。' >&2
