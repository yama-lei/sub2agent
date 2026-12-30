#!/usr/bin/env bash
# Drives the freshly built client in a private tmux server, for the dogfood skill.
#
#   drive.sh start NAME COLSxROWS mock [FIXTURE|SCENARIO.json] [sub run options...]
#   drive.sh start NAME COLSxROWS real AGENT        # e.g. local:claude; spends quota
#   drive.sh type NAME TEXT        # literal text, no Enter
#   drive.sh keys NAME KEY...      # tmux key names: Enter Escape C-c M-s Up
#   drive.sh wait NAME TEXT [SECONDS]
#   drive.sh shot NAME LABEL       # prints the screen, saves LABEL.txt and .ansi
#   drive.sh resize NAME COLSxROWS
#   drive.sh stop NAME
#
# DOGFOOD_DIR  where everything goes (default /tmp/sub-dogfood; keep it short,
#              sockets live in it)
# SUB_BIN, MOCK_BIN  other binaries, such as those of a baseline worktree
# SPEED        playback speed of the mock (default 1)
set -euo pipefail
umask 077

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
DOGFOOD_DIR="${DOGFOOD_DIR:-/tmp/sub-dogfood}"
SUB_BIN="${SUB_BIN:-$REPO/client/target/debug/sub-next}"
MOCK_BIN="${MOCK_BIN:-$REPO/client/target/debug/sub-mock-agent}"

die() { printf 'drive.sh: %s\n' "$*" >&2; exit 1; }
tm() { env -u TMUX tmux -S "$DOGFOOD_DIR/tmux.sock" -f /dev/null "$@"; }
size() { [[ "$1" =~ ^([0-9]+)x([0-9]+)$ ]] || die "size must be COLSxROWS, not $1"; }

[ $# -ge 2 ] || { sed -n '2,18p' "$0"; exit 2; }
action=$1 name=$2
shift 2
[[ "$name" =~ ^[a-z0-9-]+$ ]] || die "NAME takes a-z, 0-9 and -"
run="$DOGFOOD_DIR/$name"

case "$action" in
start)
  [ $# -ge 2 ] || die "start NAME COLSxROWS mock|real ..."
  size "$1"; cols=${BASH_REMATCH[1]} rows=${BASH_REMATCH[2]} mode=$2
  shift 2
  [ -x "$SUB_BIN" ] || die "$SUB_BIN is missing: build it first"
  ! tm has-session -t "=$name" 2>/dev/null || die "$name is running: stop it first"
  mkdir -p "$run"/{work,config,state,run,shots}
  # A project to look at. Kept between starts, so that sessions can be resumed.
  if [ ! -d "$run/work/.git" ]; then
    printf 'def add(a, b):\n    return a - b\n' > "$run/work/calc.py"
    printf '# Sample project\n' > "$run/work/README.md"
    git -C "$run/work" init -q
    git -C "$run/work" add .
    git -C "$run/work" -c user.name=dogfood -c user.email=dogfood@localhost \
      -c commit.gpgsign=false commit -qm sample
  fi
  # Never the settings, sessions, server, Local Host or clipboard of the user.
  cmd=(env -u DISPLAY -u WAYLAND_DISPLAY -u TMUX -u SSH_CONNECTION -u NO_COLOR
    -u SUB2AGENT_SERVER -u SUB2AGENT_TOKEN
    "SUB2AGENT_CONFIG=$run/config/config.toml" "XDG_STATE_HOME=$run/state"
    "XDG_RUNTIME_DIR=$run/run" COLORTERM=truecolor)
  case "$mode" in
  mock)
    [ -x "$MOCK_BIN" ] || die "$MOCK_BIN is missing: build it first"
    agent=("$MOCK_BIN" --speed "${SPEED:-1}")
    if [ $# -gt 0 ] && [[ "$1" != -* ]]; then
      scenario=$1; shift
      [ -f "$scenario" ] || scenario="$REPO/client/crates/mock-agent/fixtures/$scenario.json"
      [ -f "$scenario" ] || die "no such fixture or scenario"
      agent+=(--scenario "$(realpath "$scenario")")
    fi
    cmd+=("SUB_MOCK_STATE=$run/state/mock" "$SUB_BIN" run "$@" -- "${agent[@]}") ;;
  real)
    [ $# -eq 1 ] || die "start NAME COLSxROWS real AGENT"
    cmd+=("$SUB_BIN" --agent "$1") ;;
  *) die "mock or real, not $mode" ;;
  esac
  tm new-session -d -s "$name" -x "$cols" -y "$rows" -c "$run/work" \
    "$(printf '%q ' "${cmd[@]}"); printf '\n[exit %s]\n' \$?; exec sleep infinity" \; \
    set -g status off \; set -g set-clipboard off \; set -s escape-time 0
  echo "started $name; project: $run/work" ;;
type) tm send-keys -t "=$name:" -l -- "$1" ;;
keys) tm send-keys -t "=$name:" "$@" ;;
wait)
  for ((i = 0; i < ${2:-20} * 5; i++)); do
    tm capture-pane -p -t "=$name:" | grep -qF -- "$1" && exit 0
    sleep 0.2
  done
  tm capture-pane -p -t "=$name:"
  die "never saw: $1" ;;
shot)
  [[ "$1" =~ ^[A-Za-z0-9._-]+$ ]] || die "LABEL takes letters, digits, . _ -"
  tm capture-pane -p -t "=$name:" | tee "$run/shots/$1.txt"
  tm capture-pane -ep -t "=$name:" > "$run/shots/$1.ansi" ;;
resize) size "$1"; tm resize-window -t "=$name:" -x "${BASH_REMATCH[1]}" -y "${BASH_REMATCH[2]}" ;;
stop)
  # The client first: while it is connected, its Local Host does not stay down.
  tm kill-session -t "=$name"
  sleep 1
  host=(env -u SUB2AGENT_SERVER -u SUB2AGENT_TOKEN "SUB2AGENT_CONFIG=$run/config/config.toml"
    "XDG_STATE_HOME=$run/state" "XDG_RUNTIME_DIR=$run/run" "$SUB_BIN" host stop)
  if compgen -G "$run/run/sub2agent/*.sock" >/dev/null; then
    "${host[@]}" || die "the Local Host of $name is still running"
  fi ;;
*) die "unknown action $action" ;;
esac
