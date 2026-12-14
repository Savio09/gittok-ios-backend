#!/usr/bin/env bash
# Run on a fresh disposable Linux runner. No Azure session or signing key is used.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
checkout=$1
artifacts=$2
stage=/tmp/gittok-static
review="$here/reviews/taniarascia-mvc.json"
commit=$(git -C "$checkout" rev-parse HEAD)
mkdir "$stage" "$stage/browser"
mkdir -p "$artifacts"
cp "$review" "$stage/review.json"
cp "$here/observe.py" "$stage/observe.py"
python3 - "$stage" "$checkout" "$commit" <<'PYTHON'
import json, sys, zipfile
from pathlib import Path
stage, checkout = map(Path, sys.argv[1:3])
review = json.loads((stage / "review.json").read_bytes())
if sys.argv[3] != review["commit"]:
    raise ValueError("checked-out revision differs from review")
with zipfile.ZipFile(stage / "source.zip", "x") as archive:
    for name in review["assets"]:
        path = checkout / name
        if path.is_symlink() or not path.is_file() or path.stat().st_size > 1 << 20:
            raise ValueError("unexpected source file")
        archive.write(path, name)
PYTHON
python3 "$here/preflight.py" > "$artifacts/http.json"
ln -s /opt/google/chrome/chrome "$stage/browser/chrome-headless-shell"
attempt=$(python3 -c 'import uuid; print(uuid.uuid4().hex)')
sudo env OUTER_NETNS="$(readlink /proc/self/ns/net)" timeout 55 \
    unshare --net --pid --fork --kill-child --mount-proc \
    /usr/bin/python3 -I "$stage/observe.py" "$attempt" "$commit" 1 todo-persistence-v1
sudo cat "$stage/out-1/observation.json" > "$artifacts/observation.json"
sudo cat "$stage/out-1/move.mp4" > "$artifacts/todo.mp4"
ffmpeg -nostdin -v error -xerror -i "$artifacts/todo.mp4" -f null -
python3 - "$artifacts" "$commit" <<'PYTHON'
import hashlib, json, sys
from pathlib import Path
root = Path(sys.argv[1])
obs = json.loads((root / "observation.json").read_bytes())
clip = (root / "todo.mp4").read_bytes()
if obs["commit"] != sys.argv[2] or len(clip) != obs["media_bytes"] or hashlib.sha256(clip).hexdigest() != obs["media_sha256"]:
    raise ValueError("rehearsal artifact differs from observation")
print("Verified recorded task completion after reload", obs["media_sha256"])
PYTHON
