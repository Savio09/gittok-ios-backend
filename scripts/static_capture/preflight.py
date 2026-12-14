"""Trusted guest preflight. Serve the reviewed bytes on loopback and verify each HTTP response."""

import argparse
import ctypes.util
import hashlib
import http.server
import json
import os
import platform
import shutil
import subprocess
import tempfile
import threading
import zipfile
from functools import partial
from pathlib import Path
from urllib.request import ProxyHandler, build_opener

ROOT = Path("/tmp/gittok-static")


class StaticHandler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *args):
        pass


def verify_bundle(root, site):
    review = json.loads((root / "review.json").read_bytes())
    if review["recipe"] != "static-web-v1" or review["runtime"] != "offline-browser":
        raise ValueError("unsupported review")
    if review["entry"] not in review["assets"]:
        raise ValueError("missing reviewed entry page")
    site.mkdir()
    with zipfile.ZipFile(root / "source.zip") as z:
        if len(z.infolist()) > 32 or sorted(z.namelist()) != sorted(review["assets"]):
            raise ValueError("unexpected file list")
        for entry in z.infolist():
            target = (site / entry.filename).resolve()
            if not target.is_relative_to(site) or entry.file_size > 1 << 20:
                raise ValueError("unsafe source entry")
            data = z.read(entry)
            if hashlib.sha256(data).hexdigest() != review["assets"][entry.filename]:
                raise ValueError("source digest mismatch")
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(data)
    handler = partial(StaticHandler, directory=str(site))
    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler) as httpd:
        threading.Thread(target=httpd.serve_forever, daemon=True).start()
        size = 0
        try:
            for asset, digest in review["assets"].items():
                with build_opener(ProxyHandler({})).open(
                    f"http://127.0.0.1:{httpd.server_port}/{asset}", timeout=2
                ) as r:
                    data = r.read((1 << 20) + 1)
                    if r.status != 200 or hashlib.sha256(data).hexdigest() != digest:
                        raise ValueError("HTTP content mismatch")
                    size += len(data)
        finally:
            httpd.shutdown()
    return {
        "repo_id": review["repo_id"],
        "commit": review["commit"],
        "verified_http_files": len(review["assets"]),
        "verified_http_bytes": size,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check-bundle", type=Path, metavar="DIR",
                        help="check review.json and source.zip over loopback without starting a browser or cloud job")
    args = parser.parse_args()
    if args.check_bundle is not None:
        with tempfile.TemporaryDirectory() as tmp:
            result = verify_bundle(args.check_bundle, Path(tmp).resolve() / "site")
        print(json.dumps(result))
        return
    result = verify_bundle(ROOT, ROOT / "site")
    tools = {
        c: shutil.which(c)
        for c in (
            "unshare",
            "setpriv",
            "chromium",
            "chromium-browser",
            "google-chrome",
            "ffmpeg",
            "python3",
        )
    }
    # Only ask the kernel to create fresh, empty namespaces for this process.
    # Neither test changes the parent network or the platform security settings.
    ns = {"private_network": False, "nonroot_user_namespace": False}
    if tools["unshare"]:
        a = subprocess.run(
            ["unshare", "--net", "true"], check=False, capture_output=True, timeout=4
        )
        ns["private_network"] = a.returncode == 0
        ns["network_detail"] = a.stderr.decode(errors="replace")[:180]
        if tools["setpriv"]:
            cmd = ["unshare", "--user", "--map-root-user", "true"]
            if os.geteuid() == 0:
                cmd = [
                    "setpriv",
                    "--reuid=65534",
                    "--regid=65534",
                    "--clear-groups",
                ] + cmd
            b = subprocess.run(cmd, check=False, capture_output=True, timeout=4)
            ns["nonroot_user_namespace"] = b.returncode == 0
            ns["user_detail"] = b.stderr.decode(errors="replace")[:180]
    libraries = [
        "nss3",
        "nspr4",
        "atk-1.0",
        "atk-bridge-2.0",
        "gbm",
        "X11",
        "Xcomposite",
        "Xdamage",
        "Xfixes",
        "Xrandr",
        "asound",
        "xkbcommon",
    ]
    print(
        json.dumps(
            {
                **result,
                "guest_arch": platform.machine(),
                "guest_uid": os.geteuid(),
                "tools": tools,
                "namespace_checks": ns,
                "missing_browser_libraries": [
                    n for n in libraries if not ctypes.util.find_library(n)
                ],
            }
        )
    )


if __name__ == "__main__":
    main()
