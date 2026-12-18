"""Operator entry point for one watched Azure indexing lease and its verified export."""

import argparse
import gzip
import hashlib
import json
import os
import re
import subprocess
import sys
import time
import urllib.parse
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "static_capture"))
from candidate import (
    NoRedirect,
    create_owned,
    execute,
    load,
    upload,
    verified_live,
    write_once,
)
from watch import lifetime


def lease(short, bundle_size):
    """Pair a fixed provider policy with its reservation and independent deadline."""
    manifest = json.loads((HERE.parent / "static_capture/manifest.json").read_text())
    purpose, mode, maximum = "source-index", "reserve-index", 0.50
    if short:
        if bundle_size > 256 << 10 or manifest["resources"] != {
                "cpu": "2000m", "memory": "4096Mi", "disk": "10Gi"}:
            raise ValueError("outside the short index profile")
        purpose, mode, maximum = "source-index-short", "reserve-short-index", 0.25
        manifest["lifecycle"]["autoDeletePolicy"] = {
            "enabled": True, "trigger": "AfterCreation", "deleteIntervalInSeconds": lifetime(purpose)
        }
    manifest["labels"]["purpose"] = purpose
    return manifest, mode, maximum


def pinned_wheels():
    for line in (HERE / "requirements.txt").read_text().splitlines():
        spec, digest = line.split(" --hash=sha256:")
        tag = "py3" if spec.startswith("pocketflow==") else "py2.py3"
        yield spec.replace("==", "-") + f"-{tag}-none-any.whl", digest


def main(args):
    files = {
        p.name: p
        for p in (
            HERE / "requirements.txt",
            HERE / "index_python.py",
            HERE / "lesson_facts.py",
            HERE / "setup_agent.py",
            HERE / "guest.sh",
            args.inputs / "source.bundle",
            args.inputs / "git.gz",
        )
    }
    # Debian bookworm-security git_2.39.5-0+deb12u2_amd64.deb, /usr/bin/git.
    with gzip.open(files["git.gz"]) as f:
        if (
            hashlib.sha256(f.read((6 << 20) + 1)).hexdigest()
            != "00c84136d8294294580daa32f25b3e83ddb8341e9b5b70722e4c9a973ba5f749"
        ):
            raise ValueError("Git binary digest mismatch")
    for name, digest in pinned_wheels():
        wheel = args.inputs / name
        if hashlib.sha256(wheel.read_bytes()).hexdigest() != digest:
            raise ValueError("wheel digest mismatch")
        files[name] = wheel
    if not re.fullmatch("[0-9a-f]{40}", args.commit):
        raise ValueError("expected a full Git revision")
    if sum(p.stat().st_size for p in files.values()) > 5 << 20:
        raise ValueError("inputs exceed transfer allowance")
    manifest, mode, maximum = lease(args.short_index, files["source.bundle"].stat().st_size)
    purpose = manifest["labels"]["purpose"]
    hashes = {
        name: hashlib.sha256(p.read_bytes()).hexdigest() for name, p in files.items()
    }
    fingerprint = hashlib.sha256(
        json.dumps([args.commit, hashes, manifest], sort_keys=True).encode()
    ).hexdigest()
    if args.mode == "reserve":
        args.state.mkdir(mode=0o700)
        attempt = subprocess.check_output(
            [
                args.probe,
                "-mode",
                mode,
                "-ledger",
                str(args.ledger),
                "-index-ceiling-micros", str(args.ceiling),
                "-policy-digest",
                fingerprint,
            ],
            text=True,
        ).strip()
        if not re.fullmatch("[0-9a-f]{32}", attempt):
            raise ValueError("invalid reservation")
        write_once(
            args.state / "reservation.json",
            {
                "attempt": attempt,
                "purpose": purpose,
                "policy_digest": fingerprint,
                "max_usd": maximum,
                "max_transfer_bytes": 16 << 20,
            },
        )
        return
    record = json.loads((args.state / "reservation.json").read_text())
    if record["policy_digest"] != fingerprint or record["purpose"] != purpose or record["max_usd"] != maximum:
        raise ValueError("index inputs changed after reservation")
    c = load(args.state)
    sid = create_owned(c, args.state, manifest)
    try:
        live = verified_live(c, sid, purpose)
        for name, path in files.items():
            upload(c, sid, name, path.read_bytes())
        command = "timeout -k 2 60 sh guest.sh " if args.short_index else "sh guest.sh "
        execute(
            c,
            sid,
            "cd /tmp/gittok-static && (" + command
            + args.commit
            + " > result.json 2> index.log; echo $? > exit-code) </dev/null >/dev/null 2>&1 &",
        )
        until = time.monotonic() + (66 if args.short_index else 260)
        status = "running"
        while time.monotonic() < until:
            status = execute(
                c,
                sid,
                "cd /tmp/gittok-static && if test -f exit-code; then cat exit-code; else echo running; fi",
            )
            if status != "running":
                break
            time.sleep(2)
        if status != "0":
            detail = execute(c, sid, "tail -c 1600 /tmp/gittok-static/index.log")
            raise RuntimeError("indexer failed: " + detail)
        report = json.loads(execute(c, sid, "cat /tmp/gittok-static/result.json"))
        if (
            report["commit"] != args.commit
            or report["version"] != "0.19.2"
            or not 0 < report["bytes"] <= 2 << 20
        ):
            raise ValueError("unexpected index receipt")
        q = urllib.parse.urlencode(
            {
                "path": "/tmp/gittok-index-work/index.json",
                "api-version": "2026-09-01-preview",
            }
        )
        req = urllib.request.Request(
            c.base + f"sandboxes/{sid}/files?" + q,
            headers={"Authorization": "Bearer " + c.data_token},
        )
        with urllib.request.build_opener(NoRedirect).open(req, timeout=20) as response:
            data = response.read((2 << 20) + 1)
        if (
            len(data) != report["bytes"]
            or hashlib.sha256(data).hexdigest() != report["sha256"]
        ):
            raise ValueError("index transfer mismatch")
        with (args.state / "index.json").open("xb") as out:
            out.write(data)
        write_once(
            args.state / "index-receipt.json",
            dict(
                report,
                attempt=c.attempt,
                sandbox=sid,
                created=live["createdAt"],
                hashes=hashes,
            ),
        )
        print(json.dumps(report), flush=True)
    finally:
        write_once(args.state / "release.json", {"id": sid, "attempt": c.attempt})


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=("reserve", "run"))
    parser.add_argument("inputs", type=Path)
    parser.add_argument("state", type=Path)
    parser.add_argument("commit")
    parser.add_argument("--probe")
    parser.add_argument("--ceiling", type=int, default=0)
    parser.add_argument("--ledger", type=Path)
    parser.add_argument("--short-index", action="store_true")
    main(parser.parse_args())
