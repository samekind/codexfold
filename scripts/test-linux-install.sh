#!/usr/bin/env bash
set -euo pipefail

# Follow the README on a real Linux machine with a disposable Codex home:
# install, activate, fold, write, survive a crash, uninstall. Every step
# compares complete files. Needs fuse3 and a systemd user session.

codexfold=$(realpath "${1:?usage: test-linux-install.sh /path/to/codexfold}")
unit="$HOME/.config/systemd/user/com.codexfold.fs.service"
[[ ! -e "$unit" ]] || { echo "a CodexFold service is already installed: $unit" >&2; exit 1; }

work=$(mktemp -d)
export CODEX_HOME="$work/codex"
expected="$work/expected"
finish() {
  status=$?
  if [[ $status -ne 0 ]]; then
    systemctl --user status com.codexfold.fs.service --no-pager 2>&1 | tail -n 20 || true
    tail -n 60 "$CODEX_HOME/fold-store/service/logs/"*.log 2>/dev/null || true
  fi
  systemctl --user disable --now com.codexfold.fs.service >/dev/null 2>&1 || true
  fusermount3 -uz "$CODEX_HOME/fold-fs" 2>/dev/null || true
  rm -f "$unit"
  systemctl --user daemon-reload >/dev/null 2>&1 || true
  chmod -R u+w "$work" 2>/dev/null || true
  rm -rf "$work"
  exit "$status"
}
trap finish EXIT

step() { printf '\n== %s\n' "$*"; }
same() {
  diff -r "$expected/sessions" "$CODEX_HOME/sessions/"
  diff -r "$expected/archived_sessions" "$CODEX_HOME/archived_sessions/"
}
folded() { find "$CODEX_HOME/fold-store/fs/sessions" -name state.json 2>/dev/null | wc -l; }
wait_for() {
  local what=$1; shift
  for _ in $(seq 1 120); do
    if "$@"; then return 0; fi
    sleep 0.5
  done
  echo "timed out waiting for: $what" >&2
  return 1
}

step "create sessions Codex would write, plus one in a format nobody has seen"
day="sessions/2026/01/02"
mkdir -p "$CODEX_HOME/$day" "$CODEX_HOME/archived_sessions"
for name in one two; do
  for i in $(seq 1 4000); do
    printf '{"type":"response_item","ordinal":%d,"text":"the same long output appears in every session, line %d"}\n' "$i" "$i"
  done > "$CODEX_HOME/$day/rollout-$name.jsonl"
  printf '{"only":"%s"}\n' "$name" >> "$CODEX_HOME/$day/rollout-$name.jsonl"
done
head -c 700000 /dev/urandom > "$CODEX_HOME/archived_sessions/future-format.v9"
mkdir "$expected"
cp -a "$CODEX_HOME/sessions" "$CODEX_HOME/archived_sessions" "$expected/"
touch -d '2 hours ago' "$CODEX_HOME/$day/"* "$CODEX_HOME/archived_sessions/"*

step "install and activate"
"$codexfold" fs service install --apply --canonical-namespace \
  --enrollment-interval 2s --enrollment-stable-for 1s --enrollment-batch-size 4
"$codexfold" fs namespace activate --apply
[[ -L "$CODEX_HOME/sessions" ]]
same

step "wait for all three files to fold"
all_folded() { [[ $(folded) -eq 3 ]]; }
wait_for "three folded files" all_folded
same

step "append, overwrite and truncate folded files"
one="$day/rollout-one.jsonl"
two="$day/rollout-two.jsonl"
for root in "$expected" "$CODEX_HOME"; do
  printf '{"appended":true}\n' >> "$root/$one"
  printf 'XYZ' | dd of="$root/$two" bs=1 seek=16384 conv=notrunc status=none
  truncate -s 300000 "$root/archived_sessions/future-format.v9"
done
sync
same

step "kill the service and let systemd bring it back"
old=$(systemctl --user show -P MainPID com.codexfold.fs.service)
kill -KILL "$old"
restarted() {
  local now
  now=$(systemctl --user show -P MainPID com.codexfold.fs.service)
  [[ "$now" != 0 && "$now" != "$old" ]] && mountpoint -q "$CODEX_HOME/fold-fs" && [[ -r "$CODEX_HOME/$one" ]]
}
wait_for "the service to restart" restarted
same

step "uninstall"
"$codexfold" fs restore-all --apply
"$codexfold" fs service stop --apply
"$codexfold" fs namespace deactivate --apply
[[ -d "$CODEX_HOME/sessions" && ! -L "$CODEX_HOME/sessions" ]]
same
# Codex may have saved paths inside the mount; they have to stay readable.
cmp "$expected/$one" "$CODEX_HOME/fold-fs/$one"

printf '\nlinux install: PASS\n'
