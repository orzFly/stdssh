#!/usr/bin/env bash
# Disconnect cleanup semantics:
#   - Default matches OpenSSH: disconnecting a non-PTY session closes its pipes
#     without signaling the remote process group, so detached background
#     processes (e.g. VSCode Server, nohup jobs) survive.
#   - With --kill-on-disconnect: disconnecting SIGHUPs (and after a grace
#     window SIGKILLs) the whole session process group, including grandchildren.
set -euo pipefail
. /smoke/lib/common.sh

marker_parent=/tmp/cleanup-parent.$$
marker_child=/tmp/cleanup-child.$$
surviving_pids=()
cleanup() {
  local p
  for p in "${surviving_pids[@]}"; do
    kill -KILL "$p" 2>/dev/null || true
  done
  rm -f "$marker_parent" "$marker_child"
}
trap cleanup EXIT

wait_for_markers() {
  local deadline=$(( $(date +%s) + 5 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    if [ -s "$marker_parent" ] && [ -s "$marker_child" ]; then
      return 0
    fi
    sleep 0.1
  done
  return 1
}

# ── Scenario 1: default (OpenSSH behavior) ───────────────────────────────
# Background grandchild with detached stdio survives when the client dies.
( exec ssh "${_SSH_BASE_OPTS[@]}" fake@fake "
  echo \$\$ > $marker_parent
  sleep 60 </dev/null >/dev/null 2>&1 &
  echo \$! > $marker_child
  wait
" >/dev/null 2>&1 ) &
ssh_pid=$!

wait_for_markers || { echo 'default: remote pid markers never appeared' >&2; kill "$ssh_pid" 2>/dev/null || true; exit 1; }
parent_pid=$(cat "$marker_parent")
child_pid=$(cat "$marker_child")
surviving_pids+=("$parent_pid" "$child_pid")
echo "default remote tree: parent=$parent_pid grandchild=$child_pid"

kill -0 "$child_pid" 2>/dev/null || { echo "default: grandchild $child_pid not alive pre-disconnect" >&2; exit 1; }

kill "$ssh_pid" 2>/dev/null || true
wait "$ssh_pid" 2>/dev/null || true

sleep 0.5
if ! kill -0 "$child_pid" 2>/dev/null; then
  echo "default: detached grandchild $child_pid died on disconnect (expected OpenSSH survival)" >&2
  exit 1
fi
kill -KILL "$child_pid" "$parent_pid" 2>/dev/null || true
rm -f "$marker_parent" "$marker_child"

# ── Scenario 2: --kill-on-disconnect ─────────────────────────────────────
# Entire remote process tree (parent + backgrounded grandchild) is torn down
# when the ssh client dies.
#
# NOTE: invoke ssh directly via `exec` in a subshell, not through the
# ssh_cli helper. With `helper &`, $! is the bash subshell PID, not ssh's,
# so kill $! would leave the actual ssh client (and the remote tree) alive.
KILL_OPTS=(
  -o BatchMode=yes
  -o StrictHostKeyChecking=no
  -o UserKnownHostsFile=/dev/null
  -o LogLevel=ERROR
  -o "ProxyCommand=$PROXY_CMD --kill-on-disconnect"
)
( exec ssh "${KILL_OPTS[@]}" fake@fake "
  echo \$\$ > $marker_parent
  sleep 60 </dev/null >/dev/null 2>&1 &
  echo \$! > $marker_child
  wait
" >/dev/null 2>&1 ) &
ssh_pid=$!

wait_for_markers || { echo '--kill-on-disconnect: remote pid markers never appeared' >&2; kill "$ssh_pid" 2>/dev/null || true; exit 1; }
parent_pid=$(cat "$marker_parent")
child_pid=$(cat "$marker_child")
surviving_pids+=("$parent_pid" "$child_pid")
echo "--kill-on-disconnect remote tree: parent=$parent_pid grandchild=$child_pid"

kill -0 "$parent_pid" 2>/dev/null || { echo "--kill-on-disconnect: parent $parent_pid not alive pre-disconnect" >&2; exit 1; }
kill -0 "$child_pid"  2>/dev/null || { echo "--kill-on-disconnect: grandchild $child_pid not alive pre-disconnect" >&2; exit 1; }

kill "$ssh_pid" 2>/dev/null || true
wait "$ssh_pid" 2>/dev/null || true

# Allow the SIGHUP→SIGKILL escalation to complete (grace + reap).
deadline=$(( $(date +%s) + 6 ))
parent_alive=1
child_alive=1
while [ "$(date +%s)" -lt "$deadline" ]; do
  kill -0 "$parent_pid" 2>/dev/null && parent_alive=1 || parent_alive=0
  kill -0 "$child_pid"  2>/dev/null && child_alive=1  || child_alive=0
  if [ "$parent_alive" = 0 ] && [ "$child_alive" = 0 ]; then
    break
  fi
  sleep 0.2
done

if [ "$parent_alive" != 0 ]; then
  echo "--kill-on-disconnect: remote parent $parent_pid still alive after disconnect" >&2
  exit 1
fi
if [ "$child_alive" != 0 ]; then
  echo "--kill-on-disconnect: remote grandchild $child_pid still alive after disconnect" >&2
  exit 1
fi

echo "cleanup-on-disconnect OK (default=preserve, --kill-on-disconnect=reap)"
