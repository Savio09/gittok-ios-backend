"""Operator-side admission, staging and read-only HTTP checks for reviewed static candidates."""

import argparse
import hashlib
import json
import os
import re
import subprocess
import sys
import urllib.request
import uuid
import zipfile
from pathlib import Path
from urllib.parse import urlencode

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "azure_cleanup"))
from azure import NoRedirect, now, write_once
from infra import load
from watch import lifetime, owned, timestamp

# Only these operator-provided reviews and browser scenarios are admissible.
SCENARIOS = {
    17446152: ("gabrielecirulli-2048", "2048-arrow-v1", "2048.mp4"),
    199115298: ("taniarascia-mvc", "todo-persistence-v1", "todo.mp4"),
}
BROWSER_SHA = "7d535ef2947b164e5cc9a3803da693defbc59a25f968e74e2c180c8263c1a644"
GOOGLE_ZIP_BYTES = 132090545


def checked_input(review, bundle):
    meta = json.loads(review.read_bytes())
    candidate = SCENARIOS.get(meta["repo_id"])
    if not candidate or meta != json.loads((HERE / "reviews" / (candidate[0] + ".json")).read_bytes()):
        raise ValueError("unexpected source review")
    with zipfile.ZipFile(bundle) as z:
        if sorted(z.namelist()) != sorted(meta["assets"]):
            raise ValueError("unexpected source bundle")
        for info in z.infolist():
            if (
                info.file_size > 1 << 20
                or hashlib.sha256(z.read(info)).hexdigest()
                != meta["assets"][info.filename]
            ):
                raise ValueError("source no longer matches its review")
    return meta


def reserve(args):
    checked_input(args.review, args.bundle)
    if not json.loads((args.qualification / "qualification.json").read_text())["pass"]:
        raise ValueError("cleanup qualification required")
    if hashlib.sha256(args.browser.read_bytes()).hexdigest() != BROWSER_SHA:
        raise ValueError("wrong browser payload")
    # Include the Google archive download and allowance for control traffic,
    # media and uploads. Unsent runtime bytes still count in this upper bound.
    if (
        GOOGLE_ZIP_BYTES
        + args.browser.stat().st_size
        + args.bundle.stat().st_size
        + 32 * (1 << 20)
        > 250 * (1 << 20)
    ):
        raise ValueError("candidate exceeds the experiment transfer ceiling")
    hashes = {
        p.name: hashlib.sha256(p.read_bytes()).hexdigest()
        for p in (
            HERE / "manifest.json",
            HERE / "preflight.py",
            HERE / "observe.py",
            HERE.parent / "azure_cleanup/watch.py",
            args.review,
            args.bundle,
        )
    }
    hashes["browser"] = BROWSER_SHA
    digest = hashlib.sha256(json.dumps(hashes, sort_keys=True).encode()).hexdigest()
    args.state.mkdir(mode=0o700)
    attempt = subprocess.check_output(
        [
            args.probe,
            "-mode",
            "reserve-candidate",
            "-ledger",
            str(args.ledger),
            "-policy-digest",
            digest,
        ],
        text=True,
    ).strip()
    if not re.fullmatch("[0-9a-f]{32}", attempt):
        raise ValueError("invalid receipt")
    write_once(
        args.state / "reservation.json",
        {
            "attempt": attempt,
            "purpose": "static-web-capture",
            "max_usd": 1.0,
            "max_transfer_bytes": 250 << 20,
            "policy_digest": digest,
            "hashes": hashes,
        },
    )
    print("Reserved $1 for one reviewed static capture.", flush=True)


def upload(c, sid, name, data):
    if not re.fullmatch("[a-zA-Z0-9_.-]+", name) or len(data) > 5 << 20:
        raise ValueError("upload outside per-request limits")
    query = urlencode(
        {
            "path": "/tmp/gittok-static/" + name,
            "createDirs": "true",
            "api-version": "2026-09-01-preview",
        }
    )
    req = urllib.request.Request(
        c.base + f"sandboxes/{sid}/files?" + query,
        method="POST",
        data=data,
        headers={
            "Content-Type": "application/octet-stream",
            "Authorization": "Bearer " + c.data_token,
        },
    )
    with urllib.request.build_opener(NoRedirect).open(req, timeout=25) as r:
        if r.status not in (200, 201, 204):
            raise ValueError("file transfer failed")


def execute(c, sid, command, timeout=12):
    status, body = c.data(
        "POST",
        "sandboxes/" + sid + "/executeShellCommand",
        {"command": command},
        timeout=timeout,
    )
    if status != 200 or body.get("exitCode") != 0:
        raise RuntimeError(
            f"trusted command failed, HTTP {status}, exit {body.get('exitCode')}: {str(body.get('stderr', body.get('error', {})))[:450]}"
        )
    return body["stdout"].strip()


def verified_live(c, sid, purpose="static-web-capture"):
    status, live = c.data("GET", "sandboxes/" + sid)
    if (
        status != 200
        or live.get("id") != sid
        or not owned(live, c.attempt, purpose)
    ):
        raise ValueError("unverified candidate instance")
    egress = live.get("egressPolicy") or {}
    http = egress.get("http") or {}
    transport = egress.get("transportRules") or {}
    if (
        http.get("defaultAction"),
        http.get("enforcementMode"),
        http.get("trafficInspection"),
        transport.get("defaultAction"),
    ) != ("Deny", "Enforced", "Full", "Deny"):
        raise ValueError("requested network policy was not returned")
    if any(
        live.get(x)
        for x in (
            "ports",
            "volumes",
            "agentIdentity",
            "credentialRefs",
            "connections",
            "identitySettings",
        )
    ):
        raise ValueError("unexpected target capability")
    policy = live["lifecycle"]["autoDeletePolicy"]
    if policy.get("deleteIntervalInSeconds") != lifetime(purpose):
        raise ValueError("incorrect fallback duration")
    if purpose == "source-index-short" and (policy.get("enabled") is not True or policy.get("trigger") != "AfterCreation"):
        raise ValueError("missing creation-based expiry")
    return live


def create_owned(c, state, manifest):
    c.empty()
    armed = json.loads((state / "armed.json").read_text())
    if (
        armed["attempt"] != c.attempt
        or not 0 <= (now() - timestamp(armed["utc"])).total_seconds() < 90
    ):
        raise ValueError("independent cleanup is not armed")
    os.kill(armed["pid"], 0)
    manifest["labels"]["attempt"] = c.attempt
    write_once(
        state / "create-claimed.json",
        {"attempt": c.attempt, "utc": now().isoformat()},
    )
    status, body = c.data("POST", "sandboxes", manifest)
    if status not in (200, 201, 202):
        error = body.get("error", {})
        write_once(
            state / "provider-error.json",
            {
                "http_status": status,
                "error_code": error.get("code"),
                "message": str(error.get("message", ""))[:512],
                "attempt": c.attempt,
            },
        )
        raise RuntimeError(
            f"create rejected: HTTP {status} {error.get('code')} {error.get('message')}"
        )
    sid = str(uuid.UUID(body["id"]))
    write_once(state / "instance.json", {"id": sid, "attempt": c.attempt})
    return sid


def stage(args):
    meta = checked_input(args.review, args.bundle)
    booking = json.loads((args.state / "reservation.json").read_bytes())
    for path in (args.review, args.bundle, HERE / "observe.py", HERE / "manifest.json", HERE / "preflight.py"):
        if booking["hashes"].get(path.name) != hashlib.sha256(path.read_bytes()).hexdigest():
            raise ValueError("staging input differs from reservation")
    with zipfile.ZipFile(args.bundle) as bundle:
        expected_bytes = sum(info.file_size for info in bundle.infolist())
    c = load(args.state)
    manifest = json.loads((HERE / "manifest.json").read_text())
    sid = create_owned(c, args.state, manifest)
    try:
        live = verified_live(c, sid)
        print("Azure candidate is owned and restricted.", flush=True)
        for name, path in (
            ("source.zip", args.bundle),
            ("review.json", args.review),
            ("preflight.py", HERE / "preflight.py"),
        ):
            upload(c, sid, name, path.read_bytes())
        report = json.loads(
            execute(c, sid, "python3 -I /tmp/gittok-static/preflight.py")
        )
        if (
            report["repo_id"] != meta["repo_id"]
            or report["commit"] != meta["commit"]
            or report["verified_http_bytes"] != expected_bytes
            or report["verified_http_files"] != len(meta["assets"])
        ):
            raise ValueError("HTTP asset receipt mismatch")
        write_once(
            args.state / "http.json",
            dict(report, created=live["createdAt"], attempt=c.attempt, id=sid),
        )
        print(json.dumps(report), flush=True)
    except BaseException:
        write_once(args.state / "release.json", {"id": sid, "attempt": c.attempt})
        raise


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=["reserve", "stage"])
    for name in ("state", "review", "bundle"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--probe")
    for name in ("qualification", "ledger", "browser"):
        parser.add_argument("--" + name, type=Path)
    args = parser.parse_args()
    (reserve if args.mode == "reserve" else stage)(args)
