"""Issue a single on-disk receipt from the operator's existing experiment ledger."""
import argparse
import hashlib
import os
import re
import subprocess
from pathlib import Path

from azure import write_once


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("probe")
    parser.add_argument("ledger", type=Path)
    parser.add_argument("state", type=Path)
    args = parser.parse_args()
    args.state.mkdir(mode=0o700)
    digest = hashlib.sha256(Path(__file__).with_name("workflow.py").read_bytes()).hexdigest()
    attempt = subprocess.check_output([args.probe, "-mode", "reserve-cleanup", "-ledger", str(args.ledger),
                                      "-policy-digest", digest], text=True).strip()
    if not re.fullmatch("[0-9a-f]{32}", attempt):
        raise ValueError("invalid budget receipt")
    write_once(args.state / "reservation.json", {"attempt": attempt, "policy_digest": digest,
                                                "max_usd": 0.50, "max_transfer_bytes": 16 << 20})
    print("Reserved $0.50 for workflow qualification and one XS probe.", flush=True)


if __name__ == "__main__":
    os.umask(0o077)
    main()
