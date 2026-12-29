#!/bin/sh
set -eu
out=${1:?usage: build-all.sh OUTDIR [VERSION]}
version=${2:-dev}
# Default to 1 concurrent target: cmd/wp imports internal/core (307k non-test
# lines); a single compile was measured at 4.33 GiB RSS (4,537,428 KB on
# 2026-12-27) and already saturates CI's 3-core containers via Go's internal
# parallelism. Running 3 GOOS/GOARCH compiles at once OOM-killed Forgejo
# release runs #8648, #8675 (even on a fast runner), and #8696 (WP-2937).
# Warm-cache cost on the e2e host-only cli build (WP_TARGETS=linux/amd64) is
# +3.4s (9.2s vs 5.9s) on a 45m job; set BUILD_JOBS=N to override.
jobs=${BUILD_JOBS:-1}
case "$jobs" in
  ''|*[!0-9]*)
    echo "build-all.sh: BUILD_JOBS must be a positive integer, got '$jobs'" >&2
    exit 2
    ;;
esac
if [ "$jobs" -lt 1 ]; then
  echo "build-all.sh: BUILD_JOBS must be a positive integer, got '$jobs'" >&2
  exit 2
fi
rm -rf "$out"
mkdir -p "$out"

pids=""
running=0
rc=0

wait_all() {
  for p in $pids; do
    wait "$p" || rc=1
  done
  pids=""
  running=0
}

run_bg() {
  "$@" &
  pids="$pids $!"
  running=$((running + 1))
  if [ "$running" -ge "$jobs" ]; then
    wait_all
  fi
}

for target in ${WP_TARGETS:-linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64}; do
  os=${target%/*}
  arch=${target#*/}
  ext=
  [ "$os" = windows ] && ext=.exe
  run_bg env CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w -X main.version=$version" -o "$out/wp-$os-$arch$ext" ./cmd/wp
done
for arch in amd64 arm64; do
  run_bg env CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w -X main.version=$version" -o "$out/waypoint-sandboxd-linux-$arch" ./cmd/waypoint-sandboxd
done
wait_all
[ "$rc" -eq 0 ] || exit "$rc"

cd "$out"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum wp-* waypoint-sandboxd-* > SHA256SUMS
else
  shasum -a 256 wp-* waypoint-sandboxd-* > SHA256SUMS
fi
