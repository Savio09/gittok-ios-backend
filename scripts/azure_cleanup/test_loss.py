"""Live operator test. Kill the one-shot provisioning process; separately witness the deadline."""

import json
import multiprocessing
import os
import signal
import sys
import time
import uuid
from pathlib import Path

from azure import now, write_once
from infra import load
from watch import absent, labels, owned, timestamp

MANIFEST = Path(__file__).resolve().parents[2] / "cmd/sandboxprobe/probe.json"


def capture(state, channel):
    c = load(state)
    c.empty()
    armed = json.loads((state / "armed.json").read_text())
    if (
        armed["attempt"] != c.attempt
        or not 0 <= (now() - timestamp(armed["utc"])).total_seconds() <= 90
    ):
        raise RuntimeError("cleanup reservation missing or stale")
    os.kill(armed["pid"], 0)
    # Persist the one-use create before the request. Restarts cannot issue a second POST.
    write_once(
        state / "create-claimed.json", {"attempt": c.attempt, "utc": now().isoformat()}
    )
    manifest = json.loads(MANIFEST.read_text())
    manifest["labels"] = labels(c.attempt)
    status, result = c.data("POST", "sandboxes", manifest)
    if status not in (200, 201, 202):
        raise RuntimeError(
            f"create returned HTTP {status}: {result.get('error', {}).get('code')}"
        )
    channel.send(str(uuid.UUID(result["id"])))
    channel.close()
    signal.pause()


def qualify(state):
    client = load(state)
    ctx = multiprocessing.get_context("spawn")
    read, send = ctx.Pipe(duplex=False)
    worker = ctx.Process(target=capture, args=(state, send))
    worker.start()
    send.close()
    try:
        if not read.poll(24):
            raise TimeoutError(
                "create outcome uncertain; independent cleanup remains active"
            )
        sid = read.recv()
        path = "sandboxes/" + sid
        status, first = client.data("GET", path)
        if (
            status != 200
            or first["id"] != sid
            or not owned(first, client.attempt)
            or first["state"] != "Running"
        ):
            raise ValueError("live owned sandbox could not be established")
        created = timestamp(first["createdAt"])
        policy = first["lifecycle"]["autoDeletePolicy"]
        if (
            policy.get("trigger") != "AfterCreation"
            or policy.get("deleteIntervalInSeconds") != 120
        ):
            raise RuntimeError("Azure did not return the native fallback policy")
    finally:
        if worker.is_alive():
            worker.kill()
        worker.join(timeout=5)
        read.close()
    killed = now()
    if worker.exitcode != -signal.SIGKILL or (killed - created).total_seconds() >= 30:
        raise RuntimeError("capture process failure was not demonstrated")
    write_once(
        state / "capture-stopped.json",
        {
            "attempt": client.attempt,
            "id": sid,
            "pid": worker.pid,
            "exitcode": worker.exitcode,
            "utc": killed.isoformat(),
            "created": created.isoformat(),
        },
    )
    print("Capture process terminated. Observing the instance read-only.", flush=True)
    last_running = None
    missing = None
    seen_late = False
    while (now() - created).total_seconds() < 155:
        started = now()
        status, live = client.data("GET", path)
        when = now()
        if absent(status, live):
            missing = when
            break
        if status == 200:
            if (
                live.get("id") != sid
                or not owned(live, client.attempt)
                or timestamp(live["createdAt"]) != created
            ):
                raise ValueError("unexpected sandbox identity")
            if live.get("state") == "Running":
                last_running = when
                if (started - created).total_seconds() >= 120:
                    seen_late = True
        time.sleep(0.5 if (when - created).total_seconds() >= 108 else 2)
    watch_result = state / "cleanup.json"
    for _ in range(40):
        if watch_result.exists():
            break
        time.sleep(0.25)
    cleanup = json.loads(watch_result.read_text()) if watch_result.exists() else {}
    client.empty()
    age = (missing - created).total_seconds() if missing else None
    active_age = (last_running - created).total_seconds() if last_running else None
    passed = (
        cleanup.get("attempt") == client.attempt
        and cleanup.get("id") == sid
        and cleanup.get("pid") != worker.pid
        and 0 < cleanup["age_absent_seconds"] <= 120
        and not seen_late
        and age is not None
        and age <= 120
        and active_age is not None
        and 110 <= active_age < 120
    )
    result = {
        "pass": passed,
        "attempt": client.attempt,
        "id": sid,
        "capture_exitcode": worker.exitcode,
        "capture_exit_age_seconds": (killed - created).total_seconds(),
        "last_running_seconds": active_age,
        "first_not_found_seconds": age,
        "observed_running_after_deadline": seen_late,
        "empty_inventory": True,
    }
    write_once(state / "qualification.json", result)
    print(json.dumps(result), flush=True)
    return passed


if __name__ == "__main__":
    os.umask(0o077)
    sys.exit(0 if qualify(Path(sys.argv[1])) else 1)
