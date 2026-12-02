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
    parser.add_argument("--standalone", action="store_true")
    parser.add_argument("probe")
    parser.add_argument("ledger", type=Path)
    parser.add_argument("state", type=Path)
    args = parser.parse_args()
    args.state.mkdir(mode=0o700)
    implementation = "watch.py" if args.standalone else "workflow.py"
    amount = 0.25 if args.standalone else 0.50
    mode = "reserve-process" if args.standalone else "reserve-cleanup"
    digest = hashlib.sha256(
        Path(__file__).with_name(implementation).read_bytes()
    ).hexdigest()
    attempt = subprocess.check_output(
        [
            args.probe,
            "-mode",
            mode,
            "-ledger",
            str(args.ledger),
            "-policy-digest",
            digest,
        ],
        text=True,
    ).strip()
    if not re.fullmatch("[0-9a-f]{32}", attempt):
        raise ValueError("invalid budget receipt")
    write_once(
        args.state / "reservation.json",
        {
            "attempt": attempt,
            "policy_digest": digest,
            "max_usd": amount,
            "max_transfer_bytes": 16 << 20,
        },
    )
    print(
        f"Reserved ${amount:.2f} for cleanup qualification and one XS probe.",
        flush=True,
    )


if __name__ == "__main__":
    os.umask(0o077)
    main()
