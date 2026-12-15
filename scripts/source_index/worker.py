"""Serve repository selections over a private Unix socket. One job at a time."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import socketserver
import stat
import subprocess
import sys
import time
import traceback

from azure_index import HERE, write_once
from prepare import validate
from publish import publish, publish_local
from review import NoReadingPath


def isolated_env(work):
    return {"PATH": os.environ["PATH"], "HOME": str(work), "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_CONFIG_GLOBAL": os.devnull, "PYTHONNOUSERSITE": "1"}


def prepare_sources(args, work, *flags):
    env = isolated_env(work)
    if getattr(args, "public_token", ""):
        env["GITHUB_PUBLIC_TOKEN"] = args.public_token
    return subprocess.run([sys.executable, str(HERE / "prepare.py"), str(work), *flags],
                          env=env, timeout=110)


def run_local(args, work):
    # Only metadata preparation can use the optional public credential.
    prepared = prepare_sources(args, work, "--bare-only")
    if prepared.returncode == 3:
        return "unsupported"
    prepared.check_returncode()
    subprocess.run([sys.executable, "-I", str(HERE / "static_index.py"), str(work)],
                   env=isolated_env(work), timeout=90, check=True)
    publish_local(work, args.traces)
    return "ready"


def admitted(args, job, budget):
    selected = getattr(args, "short_selection", None)
    if selected is not None and job != selected:
        return False
    amount = 250000 if selected is not None else 500000
    return (not budget["unresolved_attempts"]
            and budget["reserved_usd_micros"] + amount <= args.ceiling)


def run_job(args, work):
    if getattr(args, "local_static", False):
        return run_local(args, work)
    job = json.loads((work / "job.json").read_text())
    booking = work / "azure"
    def script(name, *argv, timeout):
        return subprocess.run([sys.executable, str(HERE / name), *map(str, argv)], timeout=timeout)
    def probe(mode, *argv):
        return subprocess.check_output([args.probe, "-mode", mode, "-ledger", args.ledger, *argv], timeout=90)

    profile = ["--short-index"] if args.short_selection is not None else []
    prepared = prepare_sources(args, work, *profile)
    if prepared.returncode == 3:
        return "unsupported"
    prepared.check_returncode()
    for name in ["git.gz", *[line.split(" --")[0].replace("==", "-") + "-py2.py3-none-any.whl"
                             for line in (HERE / "requirements.txt").read_text().splitlines()]]:
        (work / name).symlink_to(args.inputs / name)
    budget = json.loads(probe("budget"))
    if not admitted(args, job, budget):
        return "unavailable"
    # Enforce the operator's cumulative ceiling inside the same ledger transaction as the charge.
    script("azure_index.py", "reserve", work, booking, job["commit"], "--probe", args.probe,
           "--ledger", args.ledger, "--ceiling", args.ceiling, *profile, timeout=120).check_returncode()
    watch = [sys.executable, str(HERE.parent / "azure_cleanup/watch.py"), booking]
    if sys.platform == "darwin":
        watch = ["/usr/bin/caffeinate", "-i", *watch]
    watchdog = subprocess.Popen(watch,
                                start_new_session=True, stdin=subprocess.DEVNULL)
    deadline = time.monotonic() + 60
    while not (booking / "armed.json").is_file():
        if watchdog.poll() is not None or time.monotonic() >= deadline:
            raise RuntimeError("cleanup did not arm")
        time.sleep(0.2)
    try:
        script("azure_index.py", "run", work, booking, job["commit"], *profile,
               timeout=110 if profile else 440).check_returncode()
    finally:
        if watchdog.wait(timeout=680) != 0:
            raise RuntimeError("cleanup could not be confirmed")
        probe("reconcile-index", "-receipt", booking)
    if profile and json.loads((booking / "cleanup.json").read_text())["age_absent_seconds"] > 120:
        raise RuntimeError("short index exceeded its qualified lifetime")
    publish(booking, work / "upstream.git", work / "repo.json", args.traces)
    return "ready"


class Selections(socketserver.StreamRequestHandler):
    def handle(self):
        self.request.settimeout(2)
        try:
            job = json.loads(self.rfile.readline(512))
            op = job.pop("operation")
            validate(job)
            if op not in ("start", "check") or set(job) != {"id", "slug", "commit"}:
                raise ValueError("unknown selection")
            status = self.select(op, job)
        except (ValueError, OSError, KeyError, TypeError, subprocess.SubprocessError):
            status = "unavailable"
        self.wfile.write(json.dumps({"state": status}).encode() + b"\n")

    def select(self, op, job):
        args = self.server.args
        work = args.jobs / (str(job["id"]) + "-" + job["commit"])
        with (args.jobs / "lease.lock").open("a+b") as lease:
            try:
                fcntl.flock(lease, fcntl.LOCK_EX | fcntl.LOCK_NB)
                available = True
            except BlockingIOError:
                available = False
            if work.exists():
                if json.loads((work / "job.json").read_text()) != job:
                    return "unavailable"
                if (work / "result.json").is_file():
                    return json.loads((work / "result.json").read_text())["state"]
                # A process that dies before writing its result cannot silently rebook the revision.
                lease.seek(0)
                return "preparing" if not available and lease.read() == work.name.encode() else "failed"
            if not available or op != "start":
                return "unavailable"
            if not getattr(args, "local_static", False):
                budget = json.loads(subprocess.check_output([args.probe, "-mode", "budget", "-ledger", args.ledger], timeout=1))
                if not admitted(args, job, budget):
                    return "unavailable"
            lease.seek(0)
            lease.truncate()
            lease.write(work.name.encode())
            lease.flush()
            work.mkdir(mode=0o700)
            write_once(work / "job.json", job)
            with (work / "worker.log").open("ab") as log:
                # The child holds the lease independently of the socket server and HTTP request.
                child_env = os.environ.copy()
                if getattr(args, "public_token", ""):
                    child_env["GITHUB_PUBLIC_TOKEN"] = args.public_token
                self.server.child = subprocess.Popen([sys.executable, __file__, *sys.argv[1:], "--job", work],
                    env=child_env, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                    start_new_session=True, pass_fds=(lease.fileno(),))
            return "preparing"


def serve(args):
    args.jobs.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (args.jobs / "server.lock").open("ab") as owner:
        fcntl.flock(owner, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if args.socket.exists():
            if not stat.S_ISSOCK(args.socket.stat().st_mode):
                raise ValueError("expected a Unix socket")
            args.socket.unlink()
        with socketserver.UnixStreamServer(str(args.socket), Selections) as server:
            server.args = args
            server.serve_forever()


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--local-static", action="store_true", help="use a local Python/Jedi parser without Azure")
    for option in ("socket", "jobs", "traces", "inputs", "ledger", "probe"):
        parser.add_argument("--" + option, type=lambda v: Path(v).resolve(), required=option in ("socket", "jobs", "traces"))
    parser.add_argument("--ceiling", type=int, help="cumulative experiment ceiling in USD micros")
    parser.add_argument("--short-selection", type=Path,
                        help="limit the two-minute Azure worker to one operator-approved job.json")
    parser.add_argument("--job", type=Path, help=argparse.SUPPRESS)
    args = parser.parse_args()
    # Keep this credential out of every Azure, probe, watchdog and analyzer
    # subprocess. Never put it in an argument, receipt or sandbox upload.
    args.public_token = os.environ.pop("GITHUB_PUBLIC_TOKEN", "")
    if args.local_static:
        if any(value is not None for value in (args.inputs, args.probe, args.ledger, args.ceiling, args.short_selection)):
            parser.error("local indexing does not accept Azure options")
        args.jobs = args.jobs / "local-static"
    elif not (args.inputs and args.probe and args.ledger and args.ceiling and 0 < args.ceiling < 5000000):
        parser.error("the ceiling must stay below five dollars")
    elif args.short_selection is not None:
        args.short_selection = json.loads(args.short_selection.read_text())
        validate(args.short_selection)
        if set(args.short_selection) != {"id", "slug", "commit"}:
            parser.error("expected an exact public repository selection")
    if args.job:
        try:
            result = run_job(args, args.job)
        except NoReadingPath:
            result = "unsupported"
        except Exception:
            traceback.print_exc()
            result = "failed"
        write_once(args.job / "result.json", {"state": result})
    else:
        serve(args)
