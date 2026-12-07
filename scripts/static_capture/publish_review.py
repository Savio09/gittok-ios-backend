"""Sign a review of a collected static capture after its independent teardown.

This offline command takes an operator-owned archive and a review key. The
server only receives the public key and the atomically published bundle.
"""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile

from candidate import HERE, SCENARIOS, checked_input


def sha(data):
    return hashlib.sha256(data).hexdigest()


def require(condition, message):
    if not condition:
        raise ValueError(message)


def publish(args):
    def read(name):
        return json.loads((args.state / name).read_bytes())

    review = checked_input(args.source_review, args.source_zip)
    obs = read("observation.json")
    booking = read("reservation.json")
    http = read("http.json")
    cleanup = read("cleanup.json")
    instance = read("instance.json")
    browser = read("browser.json")
    require(booking["purpose"] == "static-web-capture"
            and all(x["attempt"] == booking["attempt"] for x in (obs, http, cleanup, instance))
            and http["id"] == cleanup["id"] == instance["id"]
            and http["created"] == cleanup["created"]
            and 0 < cleanup["age_absent_seconds"] <= 600
            and cleanup["remaining"] == {"sandboxes": 0, "snapshots": 0, "volumes": 0},
            "unmatched capture or teardown receipts")
    require(http["repo_id"] == review["repo_id"] and http["commit"] == obs["commit"] == review["commit"]
            and http["verified_http_files"] == len(review["assets"])
            and http["namespace_checks"]["private_network"] and http["namespace_checks"]["nonroot_user_namespace"],
            "source or isolation receipt mismatch")
    hashes = booking["hashes"]
    require(sha(json.dumps(hashes, sort_keys=True).encode()) == booking["policy_digest"]
            and hashes[args.source_review.name] == sha(args.source_review.read_bytes())
            and hashes[args.source_zip.name] == sha(args.source_zip.read_bytes())
            and hashes["browser"] == browser["sha256"], "reservation inputs differ")
    _, scenario, filename = SCENARIOS[review["repo_id"]]
    if scenario == "todo-persistence-v1":
        require(hashes.get("observe.py") == sha((HERE / "observe.py").read_bytes()), "unreviewed observer")
    clip = args.state / filename
    require(0 < clip.stat().st_size == obs["media_bytes"] <= 5 << 20, "unexpected clip size")
    video = clip.read_bytes()
    require(sha(video) == obs["media_sha256"] == args.media_sha256, "clip differs from reviewed digest")
    # Decode these exact finalized bytes. No capture, outbound protocol or source execution is needed.
    options = ["-v", "error", "-protocol_whitelist", "file,pipe", "-f", "mov"]
    stream = json.loads(subprocess.check_output(
        ["ffprobe", *options, "-show_streams", "-show_format", "-of", "json", clip], timeout=10))
    tracks = stream["streams"]
    require(len(tracks) == 1 and tracks[0]["codec_name"] == "h264"
            and (tracks[0]["width"], tracks[0]["height"]) == (obs["width"], obs["height"]) == (430, 700),
            "unexpected media tracks")
    duration = round(float(stream["format"]["duration"]) * 1000)
    require(0 < duration <= 60_000, "unexpected clip duration")
    subprocess.run(["ffmpeg", "-nostdin", "-xerror", *options, "-threads", "1", "-i", clip,
                    "-map", "0:v:0", "-f", "null", "-"], check=True, timeout=15)
    names = ("observation.json", "reservation.json", "browser.json", "http.json", "instance.json", "cleanup.json")
    receipt_hashes = {name: sha((args.state / name).read_bytes()) for name in names}
    report = json.dumps({
        "kind": "gittok.capture-review.v1", "scenario": scenario,
        "slug": review["owner"] + "/" + review["name"], "repo_id": review["repo_id"],
        "captured_at": http["created"], "duration_ms": duration, "observation": obs,
        "receipt_sha256": sha(json.dumps(receipt_hashes, sort_keys=True).encode()),
    }, separators=(",", ":"), sort_keys=True).encode()
    require(stat.S_IMODE(args.key.stat().st_mode) & 0o077 == 0, "review key must be private")
    with tempfile.NamedTemporaryFile() as source:
        source.write(report)
        source.flush()
        signature = subprocess.check_output(
            ["openssl", "pkeyutl", "-sign", "-rawin", "-inkey", args.key, "-in", source.name], timeout=5)
    require(len(signature) == 64, "expected Ed25519 signature")
    args.store.mkdir(mode=0o700, exist_ok=True, parents=True)
    filename = args.store / f"{review['repo_id']}-{obs['commit']}.json"
    bundle = {k: base64.b64encode(v).decode() for k, v in (("review", report), ("signature", signature), ("video", video))}
    with tempfile.NamedTemporaryFile(dir=args.store, mode="w") as out:
        json.dump(bundle, out)
        out.flush()
        os.fsync(out.fileno())
        try:
            os.link(out.name, filename)
        except FileExistsError:
            require(json.loads(filename.read_bytes()) == bundle, "another reviewed capture already occupies this revision")
    print("Published reviewed recording", sha(report))


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("state", "source_review", "source_zip", "key", "store"):
        parser.add_argument(name, type=Path)
    parser.add_argument("--media-sha256", required=True)
    publish(parser.parse_args())
