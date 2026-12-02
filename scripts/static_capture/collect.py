"""Collect one bounded experiment clip and its browser observations for independent verification."""

import argparse
import hashlib
import json
import urllib.parse
import urllib.request
from pathlib import Path

from azure import NoRedirect, write_once
from candidate import COMMIT, execute, load, upload, verified_live


def capture(state, trial):
    c = load(state)
    sid = json.loads((state / "instance.json").read_text())["id"]
    verified_live(c, sid)
    if not (state / "browser.json").is_file():
        raise ValueError("browser is not qualified")
    src = Path(__file__).with_name("observe.py")
    upload(c, sid, "observe.py", src.read_bytes())
    command = (
        f"cd /tmp/gittok-static && chmod 644 observe.py && "
        f"OUTER_NETNS=$(readlink /proc/self/ns/net) timeout 55 unshare --net --pid --fork --kill-child --mount-proc /usr/bin/python3 -I "
        f"/tmp/gittok-static/observe.py {c.attempt} {COMMIT} {trial}"
    )
    report = json.loads(execute(c, sid, command, timeout=65))
    if (
        report["attempt"] != c.attempt
        or report["commit"] != COMMIT
        or not 0 < report["media_bytes"] <= 5 << 20
    ):
        raise ValueError("wrong attempt or oversized media")
    q = urllib.parse.urlencode(
        {
            "path": f"/tmp/gittok-static/out-{trial}/move.mp4",
            "api-version": "2026-09-01-preview",
        }
    )
    req = urllib.request.Request(
        c.base + f"sandboxes/{sid}/files?" + q,
        headers={"Authorization": "Bearer " + c.data_token},
    )
    with urllib.request.build_opener(NoRedirect).open(req, timeout=18) as r:
        data = r.read((5 << 20) + 1)
    if (
        len(data) != report["media_bytes"]
        or hashlib.sha256(data).hexdigest() != report["media_sha256"]
    ):
        raise ValueError("media transfer mismatch")
    with (state / "2048.mp4").open("xb") as f:
        f.write(data)
    write_once(state / "observation.json", report)
    print(json.dumps(report), flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("state", type=Path)
    parser.add_argument("--trial", type=int, choices=range(1, 5), default=1)
    args = parser.parse_args()
    capture(args.state, args.trial)
