# Shared helpers for bench/real-gpu scripts. Source it, don't run it.
set -euo pipefail

BENCH_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$BENCH_DIR/../.." && pwd)"
RESULTS="${RESULTS:-$REPO_ROOT/bench-results/$(hostname)-$(date -u +%Y%m%d)}"
mkdir -p "$RESULTS"

log()  { printf '\033[36m[%s]\033[0m %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$RESULTS/run.log" >&2; }
die()  { log "ERROR: $*"; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "missing '$1' ($2)"; }

# Go toolchain: go.mod pins a version; GOTOOLCHAIN=auto fetches it from go.dev
# if the installed go is older.
ensure_go() {
  if ! command -v go >/dev/null 2>&1; then
    log "installing Go from go.dev"
    local v; v="$(curl -fsSL 'https://go.dev/VERSION?m=text' | head -1)"
    curl -fsSL "https://go.dev/dl/${v}.linux-amd64.tar.gz" | sudo tar -C /usr/local -xz
    export PATH="/usr/local/go/bin:$PATH"
  fi
  export GOTOOLCHAIN=auto CGO_ENABLED=1
  command -v gcc >/dev/null 2>&1 || { log "installing gcc"; sudo apt-get update -qq && sudo apt-get install -y -qq build-essential; }
  log "go: $(go version)"
}

# Wall-clock seconds with millisecond precision.
now() { date +%s.%3N; }
