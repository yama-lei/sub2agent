#!/usr/bin/env bash
# Opens one recorded Codex conversation in Codex itself and in our client,
# side by side, for the dogfood skill.
#
#   compare.sh list [FOLDER]        # conversations of a folder: counts, no text
#   compare.sh open ID [COLSxROWS]  # default 100x200; tall shows more at once
#   compare.sh shot LABEL           # both screens into shots/LABEL-{native,ours}.txt
#   compare.sh keys KEY...          # the same tmux keys to both
#   compare.sh type TEXT            # the same literal text to both
#   compare.sh menu                 # every entry of the two / menus
#   compare.sh stop                 # ends both and deletes the copied conversations
#
# Works on copies, without a login: every model provider of the copy leads to a
# closed local port, so nothing can be sent to a model or spend quota.
#
# SUB_BIN      our client (default client/target/debug/sub-next)
# DOGFOOD_DIR  default /tmp/sub-dogfood
set -euo pipefail
umask 077

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SUB_BIN="$(realpath -m "${SUB_BIN:-$REPO/client/target/debug/sub-next}")"
SOURCE="${CODEX_HOME:-$HOME/.codex}/sessions"
run="${DOGFOOD_DIR:-/tmp/sub-dogfood}/compare"

die() { printf 'compare.sh: %s\n' "$*" >&2; exit 1; }
tm() { env -u TMUX tmux -S "$run/tmux.sock" -f /dev/null "$@"; }
ours=(env -u DISPLAY -u WAYLAND_DISPLAY -u TMUX -u NO_COLOR -u SUB2AGENT_SERVER -u SUB2AGENT_TOKEN
  "CODEX_HOME=$run/ours" "SUB2AGENT_CONFIG=$run/config/config.toml" "XDG_STATE_HOME=$run/state"
  "XDG_RUNTIME_DIR=$run/run" "$SUB_BIN")
native=(env -u DISPLAY -u WAYLAND_DISPLAY -u TMUX -u NO_COLOR -u OPENAI_API_KEY "CODEX_HOME=$run/native" codex)

stop() {
  # The client first: while it is connected, its Local Host does not stay down.
  tm kill-server 2>/dev/null || true
  sleep 1
  if compgen -G "$run/run/sub2agent/*.sock" >/dev/null; then
    "${ours[@]}" host stop >/dev/null || die "our Local Host is still running"
  fi
  # Codex leaves a daemon and downloads behind, which name these folders. The
  # user's own Codex has other ones.
  pkill -f "$run/(native|ours)/" || true
  rm -rf "$run"/{native,ours,config,state,run}
}
both() { local s; for s in native ours; do tm "$1" -t "=$s:" "${@:2}"; done; }

action=${1:-help}
shift || true
case "$action" in
list)
  folder=$(realpath "${1:-$PWD}")
  find "$SOURCE" -name 'rollout-*.jsonl' | while read -r file; do
    head -1 "$file" | jq -e --arg cwd "$folder" '.payload.cwd == $cwd' >/dev/null 2>&1 || continue
    jq -rs '.[0].payload as $m | [.[] | .payload.type] as $t | def n(f): [$t[] | select(f)] | length;
      [$m.id, ($m.timestamp // "")[:16], "\(n(. == "task_started")) turns",
       "\(n(. != null and test("call$"))) calls", "\(n(. == "turn_aborted")) stopped",
       (if $m.source | type == "object" then "subagent" else "" end)] | @tsv' "$file" 2>/dev/null || true
  done | sort -k2 ;;
open)
  [[ "${1:-}" =~ ^[0-9a-f-]{36}$ ]] || die "open ID [COLSxROWS]"
  id=$1
  [[ "${2:-100x200}" =~ ^([0-9]+)x([0-9]+)$ ]] || die "size must be COLSxROWS"
  size=(-x "${BASH_REMATCH[1]}" -y "${BASH_REMATCH[2]}")
  [ -x "$SUB_BIN" ] || die "$SUB_BIN is missing: build it first"
  file=$(find "$SOURCE" -name "rollout-*$id.jsonl" | head -1)
  [ -n "$file" ] || die "no such conversation"
  meta=$(head -1 "$file")
  cwd=$(jq -r .payload.cwd <<<"$meta")
  provider=$(jq -r '.payload.model_provider // "offline"' <<<"$meta")
  # A built-in provider cannot be redirected, and would need the login.
  [[ "$provider" =~ ^[A-Za-z0-9_-]+$ && "$provider" != openai ]] || die "provider $provider cannot be taken offline"
  [ -d "$cwd" ] || die "its folder $cwd is gone"
  stop
  mkdir -p "$run"/{config/host,state,run,shots}
  # One copy each: Codex allows a conversation only one writer.
  for home in native ours; do
    to="$run/$home/sessions${file#"$SOURCE"}"
    mkdir -p "$(dirname "$to")"
    cp "$file" "$to"
    cat > "$run/$home/config.toml" <<EOF
model_provider = "$provider"
check_for_update_on_startup = false
approval_policy = "never"
sandbox_mode = "read-only"
[features]
plugins = false
[model_providers.$provider]
name = "offline"
base_url = "http://127.0.0.1:9/v1"
wire_api = "responses"
requires_openai_auth = false
[projects.$(jq -n --arg cwd "$cwd" '$cwd')]
trust_level = "trusted"
EOF
  done
  # Our list has only conversations that were started in it.
  jq -n --arg id "$id" --arg cwd "$cwd" '{version: 1, sessions: [{id: $id, nativeId: $id,
    workspace: $cwd, source: "local", agent: "local:codex", harness: "codex", title: "compared",
    created: "2026-01-01T00:00:00Z", updated: "2026-01-01T00:00:00Z", outcome: "end_turn"}]}' \
    > "$run/config/host/sessions.json"
  tm new-session -d -s native "${size[@]}" -c "$cwd" "$(printf '%q ' "${native[@]}" resume "$id"); exec sleep infinity"
  tm set -g status off \; set -g set-clipboard off \; set -s escape-time 0
  tm new-session -d -s ours "${size[@]}" -c "$cwd" \
    "$(printf '%q ' "${ours[@]}" --agent local:codex -r "$id"); exec sleep infinity"
  sleep 12
  echo "opened; take a shot and check that both show the conversation" ;;
shot)
  [[ "${1:-}" =~ ^[A-Za-z0-9._-]+$ ]] || die "shot LABEL"
  for s in native ours; do
    echo "################ $s"
    tm capture-pane -p -t "=$s:" | sed 's/ *$//' | cat -s | tee "$run/shots/$1-$s.txt"
  done ;;
keys) both send-keys "$@" ;;
type) both send-keys -l -- "$1" ;;
menu)
  both send-keys -l /
  sleep 2
  for s in native ours; do
    # The menus show a few entries at a time.
    for _ in $(seq 90); do
      tm capture-pane -p -t "=$s:" | grep -E '^ *[›❯]? */[a-z-]+ ' | sed -E 's/^ *[›❯]? *//; s/ +$//' || true
      tm send-keys -t "=$s:" Down
      sleep 0.06
    done | awk '!seen[$1]++' > "$run/shots/menu-$s.txt"
    echo "################ $s: $(wc -l < "$run/shots/menu-$s.txt") commands"
    cat "$run/shots/menu-$s.txt"
  done
  both send-keys Escape
  sleep 0.5
  both send-keys C-u ;;
stop) stop ;;
*) sed -n '2,20p' "$0"; exit 2 ;;
esac
