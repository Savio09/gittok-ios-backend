"""Bounded static indexing for a loopback development worker. No Azure resources."""
import json
from pathlib import Path
import resource
import sys
import tempfile


def main():
    # Run under python -I. Only the tool directory is trusted for imports.
    sys.path.insert(0, str(Path(__file__).resolve().parent))
    from index_python import scan

    work = Path(sys.argv[1]).resolve()
    job = json.loads((work / "job.json").read_text())
    resource.setrlimit(resource.RLIMIT_CPU, (65, 70))
    resource.setrlimit(resource.RLIMIT_FSIZE, (12 << 20, 12 << 20))
    with tempfile.TemporaryDirectory(dir=work) as scratch:
        graph = scan(Path(scratch), job["commit"], repository=work / "upstream.git")
        data = json.dumps(graph, separators=(",", ":")).encode()
        if len(data) > 2 << 20:
            raise ValueError("index exceeds export ceiling")
        (work / "index.json").write_bytes(data)


if __name__ == "__main__":
    main()
