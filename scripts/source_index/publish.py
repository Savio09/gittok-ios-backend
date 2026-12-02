"""Publish an editor-selected path only if every step and connection is in the guest index."""
import argparse
import hashlib
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path


def publish(state, repository, review, store):
    read = lambda path: json.loads(path.read_bytes())
    data = (state / "index.json").read_bytes()
    receipt = read(state / "index-receipt.json")
    if hashlib.sha256(data).hexdigest() != receipt["sha256"]:
        raise ValueError("index receipt mismatch")
    index = json.loads(data)
    plan = read(review)
    commit = plan["commit"]
    if index["commit"] != commit or receipt["commit"] != commit or not re.fullmatch("[0-9a-f]{40}", commit):
        raise ValueError("source revision mismatch")
    if not 2 <= len(plan["steps"]) <= 10 or not isinstance(plan["repo_id"], int) or plan["repo_id"] <= 0:
        raise ValueError("invalid walkthrough")
    def git(*args):
        return subprocess.check_output(["git", "-C", str(repository), *args], timeout=15)
    tree = {os.fsdecode(path): meta.split()[2].decode() for row in git("ls-tree", "-rz", commit).split(b"\0")
            if row for meta, path in [row.split(b"\t", 1)]}
    if tree != {name: entry["blob"] for name, entry in index["files"].items()}:
        raise ValueError("index does not cover this commit tree")
    resolved = []
    for step in plan["steps"]:
        matches = [(k, b) for k, b in index["blocks"].items()
                   if (b["name"], b["path"]) == (step["symbol"], step["path"])]
        if len(matches) != 1:
            raise ValueError("ambiguous or missing symbol")
        resolved.append(matches[0])
    blocks = []
    for i, ((key, node), step) in enumerate(zip(resolved, plan["steps"])):
        start, end = step["lines"]
        if not node["start"] <= start <= end <= node["end"] or end - start > 16:
            raise ValueError("excerpt outside indexed definition")
        if i + 1 < len(resolved):
            if not any(e["from"] == key and e["to"] == resolved[i+1][0] and start <= e["line"] <= end for e in index["edges"]):
                raise ValueError("no resolved call in the cited lines")
        source = git("cat-file", "blob", tree[node["path"]]).decode().splitlines()
        blocks.append({"title": step["title"], "explanation": step["explanation"], "symbol": node["name"],
                       "path": node["path"], "start": start, "end": end, "code": "\n".join(source[start-1:end])})
    coverage = [f["coverage"] for f in index["files"].values()]
    result = {"repo_id": plan["repo_id"], "slug": plan["slug"], "commit": commit, "title": plan["title"],
              "tracked": len(tree), "indexed": coverage.count("indexed"), "partial": any(s not in ("indexed","non-Python") for s in coverage),
              "unresolved_or_external": index["unresolvedOrExternal"], "blocks": blocks}
    store.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=store, mode="w", delete=False) as f:
        json.dump(result, f, ensure_ascii=False)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, store / f"{plan['repo_id']}-{commit}.json")


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    for name in ("state", "repository", "review", "store"):
        p.add_argument(name, type=Path)
    a = p.parse_args()
    publish(a.state, a.repository, a.review, a.store)
