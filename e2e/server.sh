#!/bin/bash
set -euo pipefail
: "${DIR:?}"
# running PID: it runs and isn't a zombie. The server outlives the server.sh
# that started it, so where PID 1 doesn't reap (a container without an init) it
# stays a zombie once it ends, which kill -0 takes for running.
running() {
  local stat
  stat=$(ps -o stat= -p "$1" 2>/dev/null) && [[ $stat != Z* ]]
}
stop() {
  if [ -f "$DIR/pid" ]; then
    local pid
    pid=$(cat "$DIR/pid")
    kill "$pid" 2>/dev/null || true
    for _ in $(seq 1 150); do
      running "$pid" || break
      sleep 0.1
    done
    if running "$pid"; then
      kill -9 "$pid" 2>/dev/null || true
      for _ in $(seq 1 30); do
        running "$pid" || break
        sleep 0.1
      done
    fi
  fi
  rm -f "$DIR/pid"
}
case "${1:-start}" in
stop) stop; exit 0 ;;
restart) stop ;;
esac
: "${PORT:?}" "${BIN:?}"
# Checked before the server starts, so a bad value leaves nothing running.
wait_s=${E2E_SERVER_WAIT:-120}
[[ $wait_s =~ ^[1-9][0-9]*$ ]] || { echo "E2E_SERVER_WAIT=$wait_s?" >&2; exit 2; }
if [ "${1:-start}" = start ] && curl -sf "127.0.0.1:$PORT/healthz" >/dev/null; then
  echo "port $PORT is already served by something else; set PORT to a free one" >&2
  exit 1
fi
srv_pid=""
# shellcheck disable=SC2329 # invoked by trap TERM/INT
stop_and_exit() {
  local code=$1
  local pid=${srv_pid:-${!:-}}
  if [ -n "$pid" ] && [ ! -f "$DIR/pid" ]; then
    echo "$pid" >"$DIR/pid"
  fi
  stop
  exit "$code"
}
trap 'stop_and_exit 143' TERM
trap 'stop_and_exit 130' INT
WAYPOINT_DB="$DIR/wp.db" WAYPOINT_ADDR="127.0.0.1:$PORT" WAYPOINT_BASE_URL="http://127.0.0.1:$PORT" \
  WAYPOINT_BACKUP_DIR=off WAYPOINT_LOG_FORMAT=text WAYPOINT_TRUST_PROXY=127.0.0.1 \
  "$BIN" serve >>"$DIR/server.log" 2>&1 </dev/null &
srv_pid=$!
echo "$srv_pid" >"$DIR/pid"
# A fresh database runs every migration before the server listens: about 4s
# of CPU, which a loaded CI runner stretches past 20s. A server that exits
# still fails at once; one that is alive gets E2E_SERVER_WAIT seconds, and is
# stopped if it doesn't answer by then, so a retry finds the port free.
show_log() { echo "--- last lines of $DIR/server.log:" >&2; tail -n 20 "$DIR/server.log" >&2 || true; }
for _ in $(seq 1 $((wait_s * 5))); do
  kill -0 "$(cat "$DIR/pid")" 2>/dev/null || { echo "server exited at start; see $DIR/server.log" >&2; show_log; exit 1; }
  if curl -sf "127.0.0.1:$PORT/healthz" >/dev/null; then trap - TERM INT; exit 0; fi
  sleep 0.2
done
echo "server didn't start in ${wait_s}s; see $DIR/server.log" >&2
show_log
stop
exit 1
