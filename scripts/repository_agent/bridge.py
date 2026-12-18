"""Operator-side Azure bridge. Uses a local Azure sign-in and never starts a VM."""

import argparse
import base64
import fcntl
import json
import os
import re
import subprocess
import tempfile
import time
import urllib.request
import zlib
from pathlib import Path

from reader import MODEL, allowed, audit, references, validate_job

VM = "gittok-reader-01"
GROUP = "rg-gittok-reader"


def decode(output):
    packets = re.findall(r"(?m)^GITTOK1 ([A-Za-z0-9+/=]{1,3700})\r?$", output)
    if len(packets) != 1:
        raise ValueError("no unique worker response")
    decoder = zlib.decompressobj()
    data = decoder.decompress(base64.b64decode(packets[0], validate=True), 16385)
    if len(data) > 16384 or not decoder.eof or decoder.unused_data:
        raise ValueError("bad worker envelope")
    return json.loads(data)


def run_command(job):
    validate_job(job)
    # The command runs under ARM. Drop privileges before Python sees any input.
    token = base64.b64encode(json.dumps(job, separators=(",", ":")).encode()).decode()
    script = (
        "#!/bin/sh\nset -eu\nexec timeout 530 runuser -u gittok-reader -- "
        "/opt/gittok-reader/env/bin/python -I -B /opt/gittok-reader/reader.py " + token
    )
    output = subprocess.check_output(
        [
            "az",
            "vm",
            "run-command",
            "invoke",
            "--name",
            VM,
            "--resource-group",
            GROUP,
            "--command-id",
            "RunShellScript",
            "--scripts",
            script,
            "--query",
            "value[].message",
            "--output",
            "tsv",
            "--only-show-errors",
        ],
        text=True,
        timeout=690,
        stderr=subprocess.DEVNULL,
    )
    return decode(output)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def download(job, name):
    validate_job(job)
    if not allowed(name):
        raise ValueError("ineligible file")
    url = f"https://raw.githubusercontent.com/{job['slug']}/{job['commit']}/{name}"
    with urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect).open(
        url, timeout=15
    ) as response:
        raw = response.read(131073)
        if (
            response.status != 200
            or response.geturl() != url
            or not 0 < len(raw) <= 131072
            or b"\0" in raw
        ):
            raise ValueError("unusable public source")
        return raw.decode("utf-8")


def check_report(job, result, fetch):
    validate_job(job)
    if (
        not isinstance(result, dict)
        or set(result) != set(job) | {"model", "files", "notes"}
        or result["model"] != MODEL
    ):
        raise ValueError("unexpected response")
    identity = {k: result[k] for k in job}
    validate_job(identity)
    if job != identity:
        raise ValueError("mismatched identity")
    files, notes = result["files"], result["notes"]
    if (
        not isinstance(files, list)
        or not 1 <= len(files) <= 10
        or not all(allowed(p) for p in files)
        or len(set(files)) != len(files)
        or not isinstance(notes, list)
        or not 1 <= len(notes) <= 3
    ):
        raise ValueError("invalid evidence")
    seen = set()
    docs = {}
    for note in notes:
        if not isinstance(note, dict) or set(note) != {
            "kind",
            "summary",
            "path",
            "line",
            "quote",
        }:
            raise ValueError("malformed citation")
        path, first, quote = note["path"], note["line"], note["quote"]
        kind = note["kind"]
        if (
            not isinstance(kind, str)
            or kind in seen
            or path not in files
            or type(first) is not int
            or first < 1
            or not isinstance(quote, str)
            or not 6 <= len(quote) <= 256
            or quote.count("\n") > 2
        ):
            raise ValueError("invalid citation")
        if path not in docs:
            docs[path] = fetch(job, path)
        source = docs[path].split("\n")[first - 1 : first + quote.count("\n")]
        row = {
            "path": path,
            "line": first,
            "quote": "\n".join(line.strip() for line in source),
        }
        if (
            "1" not in references(kind, [row])
            or audit(kind, note["summary"], 1, [row]) != note
        ):
            raise ValueError("citation does not match upstream")
        seen.add(kind)
    # Only pass declarations and cited files to Go. Never ship the working tree.
    for name in files:
        if name not in docs and re.search(
            r"(?i)(?:readme|contribut|hacking|install|develop|\.toml$|package\.json$|workflows/)",
            name,
        ):
            doc = fetch(job, name)
            if (
                sum(len(x.encode()) for x in docs.values()) + len(doc.encode())
                <= 384 * 1024
            ):
                docs[name] = doc
    return dict(job, model=MODEL, documents=docs, notes=notes)


def key(job):
    validate_job(job)
    return f"{job['id']}-{job['commit']}.json"


def publish(root, job, result):
    report = check_report(job, result, download)
    dest = root / "reports"
    dest.mkdir(mode=0o700, parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(mode="w", dir=dest, delete=False) as f:
        json.dump(report, f, ensure_ascii=False, separators=(",", ":"))
    os.replace(f.name, dest / key(job))
    print(
        job["slug"],
        job["commit"][:10],
        "published",
        ", ".join(n["kind"] for n in report["notes"]),
        flush=True,
    )


def serve(root, limit, minutes):
    requests = root / "requests"
    requests.mkdir(mode=0o700, exist_ok=True)
    until = time.monotonic() + 60 * minutes
    attempted = set()
    while time.monotonic() < until and len(attempted) < limit:
        (root / "active").touch(mode=0o600)
        todo = sorted(p for p in requests.glob("*.json") if p.name not in attempted)
        if not todo:
            time.sleep(2)
            continue
        path = todo[0]
        attempted.add(path.name)
        try:
            if path.is_symlink() or not path.is_file() or path.stat().st_size > 512:
                continue
            job = json.loads(path.read_text())
            if path.name != key(job):
                continue
            if not (root / "reports" / path.name).exists():
                print(job["slug"], "reviewing", flush=True)
                publish(root, job, run_command(job))
            path.unlink(missing_ok=True)
        except (subprocess.SubprocessError, FileNotFoundError):
            # Avoid repeatedly calling a deallocated or inaccessible machine.
            print("Worker unavailable. Requests retained.", flush=True)
            return
        except (ValueError, TypeError, OSError, zlib.error) as err:
            print("Unpublished", type(err).__name__, flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, required=True)
    parser.add_argument(
        "--import-run", nargs=2, type=Path, metavar=("JOB", "AZURE_OUTPUT")
    )
    parser.add_argument("--minutes", type=int, choices=range(1, 121), default=60)
    parser.add_argument("--limit", type=int, choices=range(1, 17), default=8)
    options = parser.parse_args()
    os.umask(0o077)
    options.root.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (options.root / "bridge.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if options.import_run:
            job, log = options.import_run
            publish(options.root, json.loads(job.read_text()), decode(log.read_text()))
        else:
            try:
                serve(options.root, options.limit, options.minutes)
            finally:
                (options.root / "active").unlink(missing_ok=True)


if __name__ == "__main__":
    main()
