#!/usr/bin/env bash
# One command for the public-only simulator server and its unpaid index worker.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
root="$PWD"
state="${GITTOK_INDEX_DATA:-$root/.local/lessons}"
python="${GITTOK_INDEX_PYTHON:-$state/venv/bin/python}"
port="${PORT:-18863}"
usage() {
    cat <<'USAGE'
Usage: scripts/source_index/run-local.sh
  python3.13 -m venv .local/lessons/venv
  .local/lessons/venv/bin/python -m pip install --only-binary=:all: --no-deps --require-hashes -r scripts/source_index/requirements.txt

Set GITTOK_BASE_URL=http://127.0.0.1:18863 in the Xcode simulator Run scheme.
Open Discover → Search → Open a GitHub repository and enter a public Python project.
Overrides: GITTOK_INDEX_DATA (state), GITTOK_INDEX_PYTHON (venv Python), PORT.
USAGE
}
if [[ "$#" -gt 0 ]]; then
    if [[ "$1" == "--help" || "$1" == "-h" ]]; then usage; exit 0; fi
    usage >&2
    exit 2
fi
if ! "$python" -I -c 'import jedi, parso, pocketflow; assert (jedi.__version__, parso.__version__) == ("0.19.2", "0.8.4")'; then
    usage >&2
    exit 1
fi
mkdir -p "$state/jobs" "$state/traces"
go build -o "$state/gittok" ./cmd/server
# A short per-run path avoids macOS Unix socket path limits.
runtime="$(mktemp -d /tmp/gittok-lessons.XXXXXXXX)"
socket="$runtime/index.sock"
worker=''
api=''
shutdown() {
    if [[ -n "$api" ]]; then kill "$api" 2>/dev/null || true; wait "$api" || true; fi
    if [[ -n "$worker" ]]; then kill "$worker" 2>/dev/null || true; wait "$worker" || true; fi
    if [[ -S "$socket" ]]; then unlink "$socket"; fi
    rmdir "$runtime"
}
trap shutdown EXIT
trap 'exit 130' INT TERM
env -i PATH="$PATH" HOME="$state" PYTHONNOUSERSITE=1 "$python" scripts/source_index/worker.py \
    --local-static --socket "$socket" --jobs "$state/jobs" --traces "$state/traces" &
worker=$!
for ((attempt=0; attempt<100; attempt++)); do
    if [[ -S "$socket" ]]; then break; fi
    kill -0 "$worker"
    sleep 0.1
done
[[ -S "$socket" ]] || { echo 'Index worker did not start.' >&2; exit 1; }
export SOURCE_INDEX_SOCKET="$socket" SOURCE_TRACE_DIR="$state/traces" PREVIEW_CACHE_DIR="$state/previews"
export PORT="$port" BIND_HOST=127.0.0.1 WALKTHROUGH_MODE=disabled
unset WALKTHROUGH_ENABLED
echo "GitTok simulator URL is http://127.0.0.1:$port"
"$state/gittok" &
api=$!
wait "$api"
api=''
