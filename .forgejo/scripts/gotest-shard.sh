#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")/../.."

declare -A seconds=(
  [cmd/ci-evidence]=5
  [cmd/coremap]=5
  [cmd/dep-age]=5
  [cmd/waypoint]=5
  [cmd/waypoint-sandboxd]=5
  [cmd/wplint]=5
  [internal/api]=205
  [internal/cilint]=65
  [internal/codeindex]=75
  [internal/core/email]=5
  [internal/core/email/emailtest]=5
  [internal/core/kernel]=5
  [internal/core/kernel/kerneltest]=5
  [internal/core/meaning]=5
  [internal/core/numbering]=5
  [internal/core/pipeline]=5
  [internal/core/quota]=5
  [internal/core/searchquery]=5
  [internal/core/stages]=5
  [internal/core/strength]=15
  [internal/core/transcriptreview]=15
  [internal/core/udiff]=55
  [internal/core/users]=5
  [internal/coremap]=55
  [internal/db]=155
  [internal/depage]=5
  [internal/harness]=5
  [internal/hermes]=5
  [internal/hermes/hermestest]=5
  [internal/hermes/hermestest/door]=5
  [internal/jsscan]=5
  [internal/lazyre]=5
  [internal/redact]=5
  [internal/repocheck]=12
  [internal/sandbox]=5
  [internal/sandbox/broker]=5
  [internal/sandbox/forward]=5
  [internal/sandbox/leftover]=5
  [internal/sandbox/probe]=5
  [internal/sandbox/pushgate]=50
  [internal/sandbox/sandboxd]=5
  [internal/semantic]=5
  [internal/testevidence]=5
  [internal/testnet]=5
  [internal/tracing]=5
  [internal/transcript]=60
  [internal/wplint]=178
  [internal/wql]=5
  [web]=5
)
splits=(internal/core cmd/wp)
weights=.forgejo/scripts/gotest-weights.txt
mod=$(go list -m)

tests() {
  grep -h -E '^func Test[A-Z_0-9][A-Za-z0-9_]*\(' "$1"/*_test.go |
    grep -v -E '^func TestMain\([^)]*\*[^)]*\.M\)' |
    sed -E 's/^func (Test[A-Z_0-9][A-Za-z0-9_]*).*/\1/' | LC_ALL=C sort
}

if [ "${1:-}" = -check ]; then
  tmpbin=$(mktemp -d)
  trap 'rm -rf "$tmpbin"' EXIT
  go build -o "$tmpbin/ci-evidence" ./cmd/ci-evidence
  for p in "${splits[@]}"; do
    want=$(tests "$p")
    got=$("$tmpbin/ci-evidence" -list-tests "./$p" | LC_ALL=C sort)
    if [ -z "$got" ]; then
      echo "AST test list found no tests in $p" >&2
      exit 1
    fi
    missing=$(LC_ALL=C comm -13 <(echo "$want") <(echo "$got"))
    if [ -n "$missing" ]; then
      echo "$missing"
      echo "AST test list has tests of $p the grep misses: no shard would run them" >&2
      exit 1
    fi
    echo "$(wc -l <<<"$got") tests in $p, all found by the grep"
  done
  exit 0
fi

shard=${1:?usage: gotest-shard.sh I N [go test flags...]}
shards=${2:?usage: gotest-shard.sh I N [go test flags...]}
shift 2
if ! [[ $shard =~ ^[0-9]+$ && $shards =~ ^[0-9]+$ ]] || [ "$shard" -lt 1 ] || [ "$shard" -gt "$shards" ]; then
  echo "shard $shard of $shards?" >&2
  exit 2
fi
shard=$((shard - 1))

# Shard N-1 runs govulncheck and suppression scanning after tests in ci.yml,
# so seed its rest-package load so it gets the lightest extra packages.
plan=$(
  {
    go list ./cmd/... ./internal/... ./web | sed "s|^$mod/||" | grep -v -x -F "${splits[@]/#/-e}" |
      while read -r p; do echo "- ${seconds[$p]:-20} $p"; done
    for p in "${splits[@]}"; do
      tests "$p" | awk -v p="$p" 'FILENAME != "-" { if ($2 == p) w[$3] = $1; next } { print p, (w[$1] ? w[$1] : 1), $1 }' \
        <(grep -v '^#' "$weights") -
    done
  } | LC_ALL=C sort -k1,1 -k2,2nr -k3,3 |
    awk -v n="$shards" '
      BEGIN { if (n > 1) load["-", n - 1] = 60 }
      { k = $1; best = 0; for (i = 1; i < n; i++) if (load[k, i] < load[k, best]) best = i
        load[k, best] += $2; print $1, $3, best, $2 }'
)

declare -a mine=()
declare -A run=()
declare -a core_weighted=()
declare -a wp_weighted=()
while read -r kind a b wt; do
  if [ "$b" -ne "$shard" ]; then continue; fi
  case $kind in
  -) mine+=("./$a") ;;
  internal/core)
    run[$kind]+="${run[$kind]:+|}$a"
    core_weighted+=("$wt $a")
    ;;
  cmd/wp)
    run[$kind]+="${run[$kind]:+|}$a"
    wp_weighted+=("$wt $a")
    ;;
  *) run[$kind]+="${run[$kind]:+|}$a" ;;
  esac
done <<<"$plan"

summary=
for p in "${splits[@]}"; do
  n=0
  if [ -n "${run[$p]:-}" ]; then n=$(tr '|' '\n' <<<"${run[$p]}" | wc -l); fi
  summary+="$p tests $n, "
done
echo "shard $((shard + 1)) of $shards: ${summary}packages: ${mine[*]:-none}"

[ -z "${DRY_RUN:-}" ] || exit 0
tmp=$(mktemp -d)
pool_pids=()
core_build_pid=
wp_build_pid=
# Prints pid and its descendants, children first. The pool's PIDs are
# subshells whose test binaries (and go test -c's compiler) are their children:
# signalling only the subshell would leave those running after the job.
# shellcheck disable=SC2329 # invoked by cleanup
tree_pids() {
  local child
  for child in $(pgrep -P "$1" 2>/dev/null || true); do
    tree_pids "$child"
  done
  echo "$1"
}
# shellcheck disable=SC2329 # invoked by trap EXIT
cleanup() {
  local p
  local all=("${pool_pids[@]}") tree=()
  if [ -n "${core_build_pid:-}" ]; then all+=("$core_build_pid"); fi
  if [ -n "${wp_build_pid:-}" ]; then all+=("$wp_build_pid"); fi
  # Collect the whole tree before signalling: a child whose parent dies on TERM
  # is reparented and could no longer be found from it for the KILL pass.
  for p in "${all[@]}"; do
    if kill -0 "$p" 2>/dev/null; then
      mapfile -t -O "${#tree[@]}" tree < <(tree_pids "$p")
    fi
  done
  if [ "${#tree[@]}" -gt 0 ]; then
    kill -TERM "${tree[@]}" 2>/dev/null || true
    sleep 0.2
    for p in "${tree[@]}"; do
      if kill -0 "$p" 2>/dev/null; then
        kill -KILL "$p" 2>/dev/null || true
      fi
    done
    wait "${all[@]}" 2>/dev/null || true
  fi
  rm -rf "$tmp"
}
trap 'exit 143' TERM
trap 'exit 130' INT
trap cleanup EXIT
# shellcheck disable=SC2329 # invoked by pool_run helpers below
flags() {
  if [ -n "${EVIDENCE:-}" ]; then
    if [ -n "${NO_COVER:-}" ]; then
      echo -json
    else
      echo -json "-coverprofile=$tmp/$1.cov"
    fi
  fi
}

# Split go test flags into build-time vs binary-run-time for compiled test binaries.
build_flags=()
plain_build_flags=()
run_flags=()
has_cover=0
has_timeout=0
has_race=0
argv=("$@")
skip_next=0
for idx in "${!argv[@]}"; do
  if [ "$skip_next" -eq 1 ]; then
    skip_next=0
    continue
  fi
  arg=${argv[$idx]}
  case "$arg" in
  -count)
    run_flags+=("-test.count=${argv[$((idx + 1))]}")
    skip_next=1
    ;;
  -count=*)
    run_flags+=("-test.count=${arg#-count=}")
    ;;
  -timeout)
    has_timeout=1
    run_flags+=("-test.timeout=${argv[$((idx + 1))]}")
    skip_next=1
    ;;
  -timeout=*)
    has_timeout=1
    run_flags+=("-test.timeout=${arg#-timeout=}")
    ;;
  -cpu)
    run_flags+=("-test.cpu=${argv[$((idx + 1))]}")
    skip_next=1
    ;;
  -cpu=*)
    run_flags+=("-test.cpu=${arg#-cpu=}")
    ;;
  -parallel)
    run_flags+=("-test.parallel=${argv[$((idx + 1))]}")
    skip_next=1
    ;;
  -parallel=*)
    run_flags+=("-test.parallel=${arg#-parallel=}")
    ;;
  -short)
    run_flags+=("-test.short")
    ;;
  -failfast)
    run_flags+=("-test.failfast")
    ;;
  -v)
    run_flags+=("-test.v")
    ;;
  -covermode)
    has_cover=1
    build_flags+=("$arg" "${argv[$((idx + 1))]}")
    skip_next=1
    ;;
  -cover | -cover=* | -covermode=*)
    has_cover=1
    build_flags+=("$arg")
    ;;
  -race | -race=1 | -race=t | -race=T | -race=true | -race=TRUE | -race=True)
    has_race=1
    build_flags+=("$arg")
    plain_build_flags+=("$arg")
    ;;
  -race=0 | -race=f | -race=F | -race=false | -race=FALSE | -race=False)
    has_race=0
    build_flags+=("$arg")
    plain_build_flags+=("$arg")
    ;;
  *)
    build_flags+=("$arg")
    plain_build_flags+=("$arg")
    ;;
  esac
done
if [ -n "${EVIDENCE:-}" ] && [ "$has_cover" -eq 0 ] && [ -z "${NO_COVER:-}" ]; then
  build_flags+=(-cover)
fi
if [ "$has_timeout" -eq 0 ]; then
  run_flags+=(-test.timeout=10m)
fi

status=0
core_build_status=0
core_build_waited=0
wp_build_status=0
core_lanes=${CORE_LANES:-9}
wp_lanes=${WP_LANES:-4}
# Cap concurrent test processes to the container's CPU quota (3 on heavy CI
# slots) so -race binaries don't oversubscribe cores and thrash cache/memory.
detect_cpus() {
  local quota period
  if [ -r /sys/fs/cgroup/cpu.max ]; then
    read -r quota period </sys/fs/cgroup/cpu.max || true
    if [[ "${quota:-}" =~ ^[0-9]+$ && "${period:-}" =~ ^[0-9]+$ && "$period" -gt 0 ]]; then
      echo $(((quota + period - 1) / period))
      return
    fi
  elif [ -r /sys/fs/cgroup/cpu/cpu.cfs_quota_us ] && [ -r /sys/fs/cgroup/cpu/cpu.cfs_period_us ]; then
    quota=$(cat /sys/fs/cgroup/cpu/cpu.cfs_quota_us 2>/dev/null || true)
    period=$(cat /sys/fs/cgroup/cpu/cpu.cfs_period_us 2>/dev/null || true)
    if [[ "${quota:-}" =~ ^[0-9]+$ && "${period:-}" =~ ^[0-9]+$ && "$quota" -gt 0 && "$period" -gt 0 ]]; then
      echo $(((quota + period - 1) / period))
      return
    fi
  fi
  nproc 2>/dev/null || echo 3
}
default_workers=$(detect_cpus)
if [ "$default_workers" -lt 2 ]; then default_workers=2; fi
if [ "$default_workers" -gt 4 ]; then default_workers=4; fi
max_workers=${GOTEST_WORKERS:-$default_workers}
if ! [[ "$max_workers" =~ ^[0-9]+$ ]] || [ "$max_workers" -lt 1 ]; then
  echo "GOTEST_WORKERS must be a positive integer, got: $max_workers" >&2
  exit 2
fi

pool_wait_one() {
  local pid="" rc=0
  if wait -n -p pid "${pool_pids[@]}"; then rc=0; else rc=$?; fi
  if [ "$rc" -ne 0 ]; then status=1; fi
  local next=() p
  if [ -n "$pid" ]; then
    for p in "${pool_pids[@]}"; do
      if [ "$p" != "$pid" ]; then next+=("$p"); fi
    done
  else
    for p in "${pool_pids[@]}"; do
      if kill -0 "$p" 2>/dev/null; then
        next+=("$p")
      else
        wait "$p" || status=1
      fi
    done
    if [ "${#next[@]}" -eq "${#pool_pids[@]}" ] && [ "${#pool_pids[@]}" -gt 0 ]; then
      wait "${pool_pids[0]}" || status=1
      next=("${pool_pids[@]:1}")
    fi
  fi
  pool_pids=("${next[@]}")
}
pool_run() {
  while [ "${#pool_pids[@]}" -ge "$max_workers" ]; do
    pool_wait_one
  done
  "$@" &
  pool_pids+=($!)
}
pool_drain() {
  while [ "${#pool_pids[@]}" -gt 0 ]; do
    pool_wait_one
  done
}

# shellcheck disable=SC2329 # invoked indirectly via pool_run
run_chunk() {
  local pkg_dir=$1 bin=$2 pat=$3 out=$4 cov=$5 ok_mark=$6 c_rc=0
  if [ -n "${EVIDENCE:-}" ]; then
    local -a cov_flag=()
    if [ -z "${NO_COVER:-}" ]; then
      cov_flag=("-test.coverprofile=$cov")
    fi
    (cd "$pkg_dir" && go tool test2json -p "$mod/$pkg_dir" -t "$bin" -test.paniconexit0 -test.v=test2json ${cov_flag[@]+"${cov_flag[@]}"} ${run_flags[@]+"${run_flags[@]}"} -test.run="$pat") >"$out" 2>&1 || c_rc=$?
  else
    (cd "$pkg_dir" && "$bin" -test.paniconexit0 ${run_flags[@]+"${run_flags[@]}"} -test.run="$pat") >"$out" 2>&1 || c_rc=$?
  fi
  if [ "$c_rc" -eq 0 ]; then
    date +%s%3N >"$ok_mark"
  fi
  return "$c_rc"
}

enqueue_binary_chunks() {
  local pkg_dir=$1 bin=$2 prefix=$3 chunks=$4
  shift 4
  local -a weighted=("$@")
  local -a sub_run=()
  while read -r lane tname; do
    sub_run[lane]+="${sub_run[lane]:+|}$tname"
  done < <(
    printf '%s\n' "${weighted[@]}" | awk -v n="$chunks" '
      { best = 0; for (i = 1; i < n; i++) if (load[i] < load[best]) best = i
        load[best] += $1; print best, $2 }'
  )
  : >"$tmp/$prefix.lanes"
  local lane
  for lane in "${!sub_run[@]}"; do
    echo "$lane" >>"$tmp/$prefix.lanes"
    pool_run run_chunk "$pkg_dir" "$bin" "^(${sub_run[$lane]})\$" "$tmp/$prefix-$lane.out" "$tmp/$prefix-$lane.cov" "$tmp/$prefix-$lane.ok"
  done
}

write_pkg_summary() {
  local pkg_dir=$1 prefix=$2 t0=$3
  local all_ok=1 max_end=0 lane end_ms ms sec pkg_line
  if [ ! -s "$tmp/$prefix.lanes" ]; then
    all_ok=0
  else
    while read -r lane; do
      if [ ! -s "$tmp/$prefix-$lane.ok" ]; then
        all_ok=0
      else
        end_ms=$(cat "$tmp/$prefix-$lane.ok")
        if [[ "$end_ms" =~ ^[0-9]+$ ]] && [ "$end_ms" -gt "$max_end" ]; then
          max_end=$end_ms
        fi
      fi
    done <"$tmp/$prefix.lanes"
  fi
  if [ "$all_ok" -eq 0 ] || [ "$max_end" -lt "$t0" ]; then
    max_end=$(date +%s%3N)
  fi
  ms=$((max_end - t0))
  if [ "$ms" -lt 0 ]; then ms=0; fi
  sec=$(awk -v ms="$ms" 'BEGIN { printf "%.3f", ms / 1000 }')
  if [ "$all_ok" -eq 1 ]; then
    pkg_line="ok  \t$mod/$pkg_dir\t${sec}s"
  else
    pkg_line="FAIL\t$mod/$pkg_dir\t${sec}s"
  fi
  if [ -n "${EVIDENCE:-}" ]; then
    printf '{"Action":"output","Package":"%s/%s","Output":"%s\\n"}\n' "$mod" "$pkg_dir" "$pkg_line" >"$tmp/$prefix-pkg.out"
  else
    printf '%b\n' "$pkg_line" >"$tmp/$prefix-pkg.out"
  fi
}

# Start compiling the test-augmented internal/core binary immediately and wait
# for it before compiling plain internal/core, cmd/wp, and rest: compiling
# internal/core (both under -race and under -cover on draft runs) uses several
# GB of RAM, and overlapping it with plain internal/core (on shard 2 for
# internal/api), cmd/wp, and rest OOM-kills the Go compiler on CI runners. When
# both cmd/wp and a rest package (e.g. internal/api or cmd/waypoint) import
# plain internal/core, pre-warm plain internal/core once into GOCACHE before
# launching both so they don't duplicate that compile concurrently.
if [ -n "${run[internal/core]:-}" ] && { { [ "$core_lanes" -gt 1 ] && [ "${#core_weighted[@]}" -gt 1 ]; } || [ "$has_race" -eq 1 ]; }; then
  go test -c ${build_flags[@]+"${build_flags[@]}"} -o "$tmp/core.test" ./internal/core >"$tmp/core-build.out" 2>&1 &
  core_build_pid=$!
  wait "$core_build_pid" || core_build_status=$?
  core_build_waited=1
fi

if [ -n "${run[cmd/wp]:-}" ] && [ ${#mine[@]} -gt 0 ] &&
  go list -f '{{range .Deps}}{{if eq . "'"$mod"'/internal/core"}}1{{end}}{{end}}' "${mine[@]}" 2>/dev/null | grep -q 1; then
  go build ${plain_build_flags[@]+"${plain_build_flags[@]}"} ./internal/core >/dev/null 2>&1 || true
fi

# Compile cmd/wp in the background once internal/core's test-binary compile
# has finished so it overlaps with run_rest and internal/core test execution.
if [ -n "${run[cmd/wp]:-}" ] && [ "$wp_lanes" -gt 1 ] && [ "${#wp_weighted[@]}" -gt 1 ]; then
  go test -c ${build_flags[@]+"${build_flags[@]}"} -o "$tmp/wp.test" ./cmd/wp >"$tmp/wp-build.out" 2>&1 &
  wp_build_pid=$!
fi

# shellcheck disable=SC2329 # invoked indirectly via pool_run
run_rest() {
  # -p 1 bounds rest to a single worker slot so it never oversubscribes the
  # pool alongside core.test and wp.test chunks.
  # shellcheck disable=SC2046
  go test -p 1 "$@" $(flags rest) "${mine[@]}" >"$tmp/rest.out" 2>&1
}

if [ ${#mine[@]} -gt 0 ]; then
  pool_run run_rest "$@"
fi

# shellcheck disable=SC2329 # invoked indirectly via pool_run
run_core_plain() {
  # shellcheck disable=SC2046
  go test "$@" $(flags internal-core) -run "^(${run[internal/core]})\$" ./internal/core >"$tmp/internal-core.out" 2>&1
}

core_ran=0
core_t0=0
if [ -n "${run[internal/core]:-}" ]; then
  if [ -n "$core_build_pid" ]; then
    if [ "$core_build_waited" -eq 0 ]; then
      wait "$core_build_pid" || core_build_status=$?
    fi
    if [ "$core_build_status" -eq 0 ]; then
      chunks=$core_lanes
      if [ "${#core_weighted[@]}" -lt "$chunks" ]; then chunks=${#core_weighted[@]}; fi
      if [ "$chunks" -lt 1 ]; then chunks=1; fi
      core_t0=$(date +%s%3N)
      core_ran=1
      enqueue_binary_chunks "internal/core" "$tmp/core.test" "internal-core" "$chunks" "${core_weighted[@]}"
    else
      cat "$tmp/core-build.out" >&2
      printf 'FAIL\t%s/internal/core [build failed]\n' "$mod" >"$tmp/internal-core-pkg.out"
      status=1
    fi
  else
    pool_run run_core_plain "$@"
  fi
fi

# shellcheck disable=SC2329 # invoked indirectly via pool_run
run_wp_plain() {
  # shellcheck disable=SC2046
  go test "$@" $(flags cmd-wp) -run "^(${run[cmd/wp]})\$" ./cmd/wp >"$tmp/cmd-wp.out" 2>&1
}

wp_ran=0
wp_t0=0
if [ -n "${run[cmd/wp]:-}" ]; then
  if [ -n "$wp_build_pid" ]; then
    wait "$wp_build_pid" || wp_build_status=$?
    if [ "$wp_build_status" -eq 0 ]; then
      chunks=$wp_lanes
      if [ "${#wp_weighted[@]}" -lt "$chunks" ]; then chunks=${#wp_weighted[@]}; fi
      if [ "$chunks" -lt 1 ]; then chunks=1; fi
      wp_t0=$(date +%s%3N)
      wp_ran=1
      enqueue_binary_chunks "cmd/wp" "$tmp/wp.test" "cmd-wp" "$chunks" "${wp_weighted[@]}"
    else
      cat "$tmp/wp-build.out" >&2
      printf 'FAIL\t%s/cmd/wp [build failed]\n' "$mod" >"$tmp/cmd-wp-pkg.out"
      status=1
    fi
  else
    pool_run run_wp_plain "$@"
  fi
fi

pool_drain
if [ "$core_ran" -eq 1 ]; then
  write_pkg_summary "internal/core" "internal-core" "$core_t0"
fi
if [ "$wp_ran" -eq 1 ]; then
  write_pkg_summary "cmd/wp" "cmd-wp" "$wp_t0"
fi
if [ -n "${EVIDENCE:-}" ]; then
  args=(-shard "$((shard + 1))/$shards")
  for f in "$tmp"/*.cov; do
    if [ -s "$f" ]; then args+=(-cover "$f"); fi
  done
  if [ -n "${SUPPRESSIONS:-}" ]; then args+=(-suppressions); fi
  outs=()
  for f in "$tmp"/*.out; do
    if [ "$f" != "$tmp/core-build.out" ] && [ "$f" != "$tmp/wp-build.out" ] && [ -s "$f" ]; then outs+=("$f"); fi
  done
  if [ ${#outs[@]} -gt 0 ] && go run ./cmd/ci-evidence "${args[@]}" "${outs[@]}" >"$tmp/evidence" 2>"$tmp/evidence.err"; then
    cat "$tmp/evidence"
    exit $status
  fi
  cat "$tmp/evidence.err" >&2 2>/dev/null || true
fi
for f in "$tmp"/*.out; do
  if [ "$f" != "$tmp/core-build.out" ] && [ "$f" != "$tmp/wp-build.out" ]; then cat "$f"; fi
done
exit $status
