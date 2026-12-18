#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
free_port() { node -e 'const s=require("net").createServer().listen(0,"127.0.0.1",()=>{console.log(s.address().port);s.close()})'; }
export BIN=${BIN:-$(realpath ../bin/waypoint)}
export DIR=${DIR:-$PWD/out}
if [ "${E2E_SEEDED:-}" = 1 ]; then
  mkdir -p "$DIR"
else
  rm -rf "$DIR" && mkdir -p "$DIR"
fi
[ -d node_modules/playwright ] || npm ci --no-audit --no-fund
[ -n "${E2E_LANE:-}" ] || npx playwright install chromium >/dev/null
# How run.sh stops what it started when it is told to stop (TERM, INT) or
# ends (WP-2413). Everything below this shell is listed from one ps snapshot
# before any of it is signalled: walking the tree a parent at a time loses the
# children of a parent that dies first, as they move to init. It all gets TERM
# together, E2E_STOP_GRACE seconds to go, then KILL. A server started by
# server.sh is not below run.sh (server.sh exits once it answers); it is
# stopped through its pid file. All of it stays in run.sh's process group, so
# whoever started run.sh can still end the lot with one group signal.
command -v ps >/dev/null || { echo "run.sh needs ps to stop what it starts" >&2; exit 2; }
stop_grace=${E2E_STOP_GRACE:-10}
[[ $stop_grace =~ ^[1-9][0-9]*$ ]] || { echo "E2E_STOP_GRACE=$stop_grace?" >&2; exit 2; }
# shellcheck disable=SC2329 # below, alive and stop_tree serve the traps
# below PID: the live processes under PID, from one ps snapshot. The
# snapshot's own subshell, ps and awk are left out.
below() {
  ps -A -o pid= -o ppid= -o stat= | awk -v root="$1" -v self="$BASHPID" '
    $3 !~ /^Z/ && $1 != self { kids[$2] = kids[$2] " " $1 }
    END {
      q[1] = root; n = 1
      for (i = 1; i <= n; i++) {
        m = split(kids[q[i]], c, " ")
        for (j = 1; j <= m; j++) { q[++n] = c[j]; print c[j] }
      }
    }'
}
# shellcheck disable=SC2329
# alive PID...: those of PID... still running. Not by kill -0, which a zombie
# answers: one that moved to a PID 1 that doesn't reap (a container without an
# init) stays a zombie. ps fails when none of them is left.
alive() {
  { ps -o pid= -o stat= -p "$*" || true; } | awk '$2 !~ /^Z/ { print $1 }'
}
# shellcheck disable=SC2329
# stop_tree GRACE: TERM everything below this shell, wait up to GRACE seconds
# (by the clock: on a loaded machine each round of the loop is slow) for it
# to end, then KILL what is left of it. Called from the traps, with SIGPIPE
# ignored: whatever reads this shell's output may be among what it stopped,
# and a write must not end the cleanup half-way.
stop_tree() {
  local grace=$1 pids left end
  pids=$(below $$)
  [ -n "$pids" ] || return 0
  # shellcheck disable=SC2086 # one pid per word
  kill -TERM $pids 2>/dev/null || true
  end=$((SECONDS + grace))
  while :; do
    # shellcheck disable=SC2086
    left=$(alive $pids)
    [ -n "$left" ] || return 0
    [ "$SECONDS" -lt "$end" ] || break
    sleep 0.1
  done
  # shellcheck disable=SC2086
  kill -KILL $left 2>/dev/null || true
  echo "run.sh: still running after ${grace}s, killed: ${left//$'\n'/ }" >&2 || true
  end=$((SECONDS + 2))
  # shellcheck disable=SC2086
  while [ -n "$(alive $left)" ] && [ "$SECONDS" -lt "$end" ]; do sleep 0.1; done
}
if [ "${1:-}" = --shard ]; then
  lanes=${E2E_LANES:-3}
  [[ $lanes =~ ^[1-9][0-9]*$ ]] || { echo "E2E_LANES=$lanes?" >&2; exit 2; }
  [[ ${2:-} =~ ^([0-9]+)/([0-9]+)$ ]] || { echo "--shard I/N, not '${2:-}'" >&2; exit 2; }
  i=${BASH_REMATCH[1]} n=${BASH_REMATCH[2]}
  pids=() ports=" " browser_pid=""
  # shellcheck disable=SC2329 # invoked by trap EXIT/TERM/INT
  cleanup_shard() {
    local code=${1:-$?}
    trap '' TERM INT EXIT PIPE
    # The shard's snapshot is the one that counts: by the time a lane lists
    # what is below it, a suite's children may already have moved to init.
    # Lane servers are not below the shard; they are stopped next.
    stop_tree "$stop_grace"
    for d in "$DIR/seed" "$DIR"/lane*; do
      if [ -f "$d/pid" ]; then
        DIR="$d" ./server.sh stop || true
      fi
    done
    exit "$code"
  }
  trap 'cleanup_shard' EXIT
  trap 'cleanup_shard 143' TERM
  trap 'cleanup_shard 130' INT

  # Start one shared Chromium browser server for the shard so suites connect
  # instead of cold-launching Chromium 25-55 times per shard.
  node -e '
    import("playwright").then(async ({ chromium }) => {
      const srv = await chromium.launchServer();
      process.stdout.write(srv.wsEndpoint() + "\n");
      const stop = async () => { await srv.close().catch(() => {}); process.exit(0); };
      process.on("SIGTERM", stop);
      process.on("SIGINT", stop);
    }).catch((err) => {
      console.error(err);
      process.exit(1);
    });
  ' >"$DIR/browser.ws" 2>"$DIR/browser.err" &
  browser_pid=$!
  ws=""
  for _ in $(seq 1 150); do
    if [ -s "$DIR/browser.ws" ]; then
      ws=$(head -n 1 "$DIR/browser.ws")
      break
    fi
    kill -0 "$browser_pid" 2>/dev/null || break
    sleep 0.1
  done
  if [ -n "$ws" ]; then
    export E2E_CHROMIUM_WS="$ws"
  else
    echo "warning: shared chromium server did not start; falling back to per-suite launch" >&2
    cat "$DIR/browser.err" >&2 || true
  fi

  # Run 01-signup-flow once per shard and copy its cleanly closed SQLite DB to
  # each parallel lane instead of running signup once per lane.
  seed_port=$(free_port)
  ports+="$seed_port "
  # Started in the background and waited for, as the lanes are: bash holds a
  # trap until a foreground command ends, so TERM would wait for the seed.
  (E2E_LANE=seed DIR="$DIR/seed" PORT=$seed_port ./run.sh 01-signup-flow.mjs 2>&1 | sed -u "s/^/[seed] /") &
  wait $!

  # Deal suites across the N shards directly (heaviest-first, balanced between
  # shards) and let the shard's lanes pull dynamically from a shared work queue
  # via atomic mkdir claims. This prevents one shard from getting all of the
  # heaviest suites and eliminates idle straggler lanes at the tail of a shard.
  list=$(node shard.mjs "$i/$n") || exit 2
  mapfile -t picked <<<"$list"
  [ -n "$list" ] || picked=()
  [ ${#picked[@]} -gt 0 ] || { echo "shard.mjs picked no suites" >&2; exit 2; }
  queue_dir="$DIR/queue"
  mkdir -p "$queue_dir"
  export E2E_SEED_DIR="$DIR/seed"
  active_lanes=$lanes
  if [ "${#picked[@]}" -lt "$active_lanes" ]; then active_lanes=${#picked[@]}; fi
  for j in $(seq 1 "$active_lanes"); do
    port=$(free_port)
    while [[ $ports == *" $port "* ]]; do port=$(free_port); done
    ports+="$port "
    mkdir -p "$DIR/lane$j"
    cp "$DIR/seed/wp.db" "$DIR/lane$j/wp.db"
    for ext in -wal -shm; do
      [ -f "$DIR/seed/wp.db$ext" ] && cp "$DIR/seed/wp.db$ext" "$DIR/lane$j/wp.db$ext" || true
    done
    (E2E_LANE=$j E2E_SEEDED=1 E2E_QUEUE_DIR="$queue_dir" DIR="$DIR/lane$j" PORT=$port ./run.sh "${picked[@]}" 2>&1 | sed -u "s/^/[lane $j] /") &
    pids+=($!)
  done
  fail=0
  for pid in "${pids[@]}"; do wait "$pid" || fail=1; done
  cat "$DIR"/seed/timings.txt "$DIR"/lane*/timings.txt >"$DIR/timings.txt" 2>/dev/null || true
  for item in "${picked[@]}"; do
    read -r -a group <<<"$item"
    for f in "${group[@]}"; do
      if ! grep -qx "[0-9][0-9]* ${f%.mjs}" "$DIR/timings.txt"; then
        echo "MISSING: $f never ran in shard $i/$n" >&2
        fail=1
      fi
    done
  done
  [ ! -s "$DIR/timings.txt" ] || echo "total $(awk '{s+=$1} END {print s}' "$DIR/timings.txt")s over $(wc -l <"$DIR/timings.txt") suites in ${#pids[@]} lanes"
  exit $fail
fi
export PORT=${PORT:-$(free_port)}
# shellcheck disable=SC2329 # invoked by trap EXIT/TERM/INT
cleanup_lane() {
  local code=${1:-$?}
  trap '' EXIT TERM INT PIPE
  stop_tree "$stop_grace"
  ./server.sh stop || true
  exit "$code"
}
trap 'cleanup_lane' EXIT
trap 'cleanup_lane 143' TERM
trap 'cleanup_lane 130' INT
./server.sh start
base=http://127.0.0.1:$PORT
invite=$(grep -o "$base/invite/[A-Za-z0-9_-]*" "$DIR/server.log" | head -1 || true)
fail=0
run_suite() {
  local f=$1 args=() start
  echo "== $f"
  case $f in
  01-*) args=("$base" "$invite" "$DIR/${f%.mjs}") ;;
  04-*) args=("$base" "$DIR/${f%.mjs}" "$PWD/server.sh restart") ;;
  *) args=("$base" "$DIR/${f%.mjs}") ;;
  esac
  mkdir -p "$DIR/${f%.mjs}"
  start=$SECONDS
  # In the background and waited for, so TERM or INT stops the suite at once
  # rather than after it (bash holds a trap until a foreground command ends).
  (node --import ./guard.mjs "$f" "${args[@]}" 2>&1 | tee "$DIR/${f%.mjs}.log") &
  if ! wait $!; then
    echo "FAILED: $f"
    fail=1
  fi
  echo "$((SECONDS - start)) ${f%.mjs}" >>"$DIR/timings.txt"
  echo "-- $f took $((SECONDS - start))s"
}
if [ -n "${E2E_QUEUE_DIR:-}" ]; then
  # Each positional arg is one queue item: a single suite or a space-separated
  # `together` group that must execute sequentially on one database.
  used=
  for item in "$@"; do
    claim_key=${item// /+}
    if ! mkdir "$E2E_QUEUE_DIR/$claim_key" 2>/dev/null; then
      if [ -d "$E2E_QUEUE_DIR/$claim_key" ]; then
        continue
      fi
      echo "FATAL: cannot claim queue item $claim_key in $E2E_QUEUE_DIR" >&2
      exit 2
    fi
    # Which lane takes an item, and after which others, changes from run to run,
    # so each item starts from the seed's database: a suite that sees what
    # another left behind fails only in some runs.
    if [ -n "$used" ]; then
      ./server.sh stop
      rm -f "$DIR"/wp.db*
      cp "${E2E_SEED_DIR:?}"/wp.db* "$DIR/"
      ./server.sh start
    fi
    used=1
    read -r -a group <<<"$item"
    for f in "${group[@]}"; do
      if [ "${E2E_SEEDED:-}" = 1 ] && [ "$f" = 01-signup-flow.mjs ]; then
        continue
      fi
      run_suite "$f"
    done
  done
else
  for f in [0-9]*.mjs; do
    if [ "${E2E_SEEDED:-}" = 1 ] && [ "$f" = 01-signup-flow.mjs ]; then
      continue
    fi
    if [ $# -gt 0 ] && [ "$f" != 01-signup-flow.mjs ]; then
      match=0; for p in "$@"; do [[ $f == "$p"* ]] && match=1; done
      [ $match = 1 ] || continue
    fi
    run_suite "$f"
  done
fi
[ ! -f "$DIR/timings.txt" ] || echo "total $(awk '{s+=$1} END {print s}' "$DIR/timings.txt")s over $(wc -l <"$DIR/timings.txt") suites"
exit $fail
