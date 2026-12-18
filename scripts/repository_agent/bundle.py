"""Emit a self-contained RunShellScript for a dedicated Ubuntu worker.

Run python3 -I bundle.py --bootstrap > /tmp/install-reader.sh on the operator
host. Use --update to refresh just the reader. Invoke with Azure Run Command
on a running VM with scheduled shutdown. No account metadata enters the bundle.
"""

import argparse
import base64
import hashlib
import zlib
from pathlib import Path


def build(fresh):
    root = Path(__file__).resolve().parent
    files = [root / "reader.py"]
    if fresh:
        files.extend(
            (root / "install-vm.sh", root.parent / "source_index" / "requirements.txt")
        )
    commands = [
        "#!/bin/bash",
        "set -euo pipefail",
        "umask 022",
        "install -d -m 755 /opt/gittok-reader",
        "cd /opt/gittok-reader",
        "python3 -I - <<'ENDPY'",
        "import base64,hashlib,pathlib,zlib",
        "def put(name, data, digest):",
        "    raw=zlib.decompress(base64.b64decode(data,validate=True))",
        "    if hashlib.sha256(raw).hexdigest()!=digest: raise ValueError('Integrity check failed')",
        "    tmp=pathlib.Path(name+'.new')",
        "    tmp.write_bytes(raw)",
        "    tmp.chmod(0o644)",
        "    tmp.replace(name)",
    ]
    for path in files:
        raw = path.read_bytes()
        encoded = base64.b64encode(zlib.compress(raw, 9)).decode()
        commands.append(
            f"put('{path.name}', '{encoded}', '{hashlib.sha256(raw).hexdigest()}')"
        )
    commands.extend(["ENDPY", "sha256sum reader.py"])
    if fresh:
        commands.append("bash ./install-vm.sh")
    commands.extend(
        [
            "systemctl is-active gittok-model",
            "runuser -u gittok-reader -- env/bin/python -I -B -c 'import pocketflow;print(\"PocketFlow ready\")'",
            "curl -fsS --max-time 5 http://127.0.0.1:8819/health",
        ]
    )
    return "\n".join(commands) + "\n"


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    action = cli.add_mutually_exclusive_group(required=True)
    action.add_argument("--bootstrap", action="store_true")
    action.add_argument("--update", action="store_true")
    print(build(cli.parse_args().bootstrap), end="")
