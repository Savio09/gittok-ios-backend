"""One-shot independent cleanup. Starts before the capture service and takes no IDs from it."""

import datetime as dt
import json
import os
import sys
import time
import uuid
from pathlib import Path

from azure import now, write_once
from infra import load


def timestamp(value):
    return dt.datetime.fromisoformat(value.replace("Z", "+00:00"))


def labels(attempt, purpose="independent-expiry"):
    return {
        "attempt": attempt,
        "purpose": purpose,
        "project": "gittok",
        "experiment": "sav53",
    }


def owned(instance, attempt, purpose="independent-expiry"):
    source = instance.get("labels") or {}
    return all(source.get(k) == v for k, v in labels(attempt, purpose).items())


def absent(status, body):
    return (
        status in (404, 410) and body.get("error", {}).get("code") == "SandboxNotFound"
    )


def find_target(client, oldest, purpose="independent-expiry"):
    until = time.monotonic() + 150
    while time.monotonic() < until:
        status, body = client.data("GET", "sandboxes")
        if status == 200:
            if not isinstance(body.get("value"), list) or body.get("nextLink"):
                raise ValueError("incomplete sandbox inventory")
            found = [x for x in body["value"] if owned(x, client.attempt, purpose)]
            if len(found) > 1:
                raise ValueError("duplicate attempt labels")
            if found:
                target = found[0]
                if timestamp(target["createdAt"]) < oldest - dt.timedelta(seconds=2):
                    raise ValueError("instance predates its reservation")
                return str(uuid.UUID(target["id"])), timestamp(target["createdAt"])
        time.sleep(0.5)
    raise TimeoutError("no observable owned target within the discovery window")


def lifetime(purpose):
    return {"independent-expiry": 120, "source-index-short": 120,
            "static-web-capture": 600, "source-index": 600}[purpose]


def watch(state):
    c = load(state)
    c.empty()
    record = json.loads((state / "reservation.json").read_text())
    purpose = record.get("purpose", "independent-expiry")
    seconds = lifetime(purpose)
    armed = now()
    write_once(
        state / "armed.json",
        {"attempt": c.attempt, "utc": armed.isoformat(), "pid": os.getpid()},
    )
    print("Independent cleanup is armed.", flush=True)
    sid, created = find_target(c, armed, purpose)
    path = "sandboxes/" + sid
    # Schedule from Azure creation time. The five-second lead includes
    # ownership readback, delete latency and the observable NotFound response.
    target_time = created + dt.timedelta(seconds=seconds - 5)
    while now() < target_time:
        release = state / "release.json"
        if purpose != "independent-expiry" and release.exists():
            stop = json.loads(release.read_text())
            if stop == {"attempt": c.attempt, "id": sid}:
                break
        time.sleep(min(0.25, max(0, (target_time - now()).total_seconds())))
    delete_at = None
    first_absence = None
    until = time.monotonic() + 35
    while time.monotonic() < until:
        try:
            status, live = c.data("GET", path)
            if absent(status, live) and delete_at is not None:
                first_absence = now()
                break
            if status == 200:
                if (
                    not owned(live, c.attempt, purpose)
                    or live["id"] != sid
                    or timestamp(live["createdAt"]) != created
                ):
                    raise ValueError("ownership changed")
                if delete_at is None:
                    status, _ = c.data("DELETE", path)
                    if status in (200, 202, 204):
                        delete_at = now()
            elif status in (401, 403):
                raise PermissionError("Azure denied exact-instance read")
        except OSError as err:
            print("Transient Azure observation error:", type(err).__name__, flush=True)
        time.sleep(0.35)
    if first_absence is None:
        raise RuntimeError("independent deletion unconfirmed")
    c.empty()
    result = {
        "attempt": c.attempt,
        "id": sid,
        "created": created.isoformat(),
        "deleted": delete_at.isoformat(),
        "absent": first_absence.isoformat(),
        "age_absent_seconds": (first_absence - created).total_seconds(),
        "remaining": {"sandboxes": 0, "snapshots": 0, "volumes": 0},
        "pid": os.getpid(),
    }
    write_once(state / "cleanup.json", result)
    print(json.dumps(result), flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    watch(Path(sys.argv[1]))
