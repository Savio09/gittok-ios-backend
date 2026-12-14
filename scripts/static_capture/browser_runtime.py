"""Stage the digest-pinned trusted browser after the guest passes isolation and HTTP checks."""

import hashlib
import json
import sys
from pathlib import Path

from candidate import BROWSER_SHA, execute, load, upload, verified_live, write_once


def install(state, archive):
    check = json.loads((state / "http.json").read_text())
    ns = check["namespace_checks"]
    if (
        check["guest_arch"] != "x86_64"
        or check["missing_browser_libraries"]
        or not (ns["private_network"] and ns["nonroot_user_namespace"])
    ):
        raise RuntimeError("required offline browser environment is unavailable")
    if (
        archive.stat().st_size != 81189992
        or hashlib.sha256(archive.read_bytes()).hexdigest() != BROWSER_SHA
    ):
        raise ValueError("browser archive digest mismatch")
    c = load(state)
    sid = check["id"]
    verified_live(c, sid)
    write_once(
        state / "browser-upload.json",
        {"bytes": archive.stat().st_size, "sha256": BROWSER_SHA},
    )
    with archive.open("rb") as f:
        for index in range(20):
            chunk = f.read(4 << 20)
            if not chunk:
                break
            upload(c, sid, f"chrome.part-{index:03}", chunk)
        if f.read(1):
            raise RuntimeError("too many browser chunks")
    cmd = (
        "set -eu; cd /tmp/gittok-static; mkdir browser; "
        "test \"$(cat chrome.part-* | sha256sum | cut -d' ' -f1)\" = "
        + BROWSER_SHA
        + "; "
        "cat chrome.part-* | tar -xJ -C browser; chmod 755 browser; "
        "setpriv --reuid=65534 --regid=65534 --clear-groups ./browser/chrome-headless-shell --version"
    )
    version = execute(c, sid, cmd)
    if "158.0.8127.91" not in version:
        raise ValueError("unexpected browser version")
    write_once(state / "browser.json", {"version": version, "sha256": BROWSER_SHA})
    print(version, flush=True)


if __name__ == "__main__":
    install(Path(sys.argv[1]), Path(sys.argv[2]))
