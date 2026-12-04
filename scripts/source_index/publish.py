"""Publish an editor-selected path only if every step and connection is in the guest index."""

import argparse
import hashlib
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path


def automatic_review(index, metadata):
    """Prefer a CLI entry and two successive cross-file calls when available."""
    nodes = index["blocks"]
    outgoing = {}
    for edge in index["edges"]:
        caller, target = nodes[edge["from"]], nodes[edge["to"]]
        if caller["path"] != target["path"]:
            outgoing.setdefault(edge["from"], []).append(edge)
    if not outgoing:
        raise ValueError("no cross-file call resolved at this revision")

    def rank(key):
        node = nodes[key]
        support = any(
            part in ("tests", "test", "tools", "examples")
            for part in Path(node["path"]).parts
        )
        return (
            support,
            node["name"] != "main",
            not node["path"].endswith("__main__.py"),
            key,
        )

    caller = min(outgoing, key=rank)
    first = next(
        (edge for edge in outgoing[caller] if edge["to"] in outgoing),
        outgoing[caller][0],
    )
    edges = [first]
    for edge in outgoing.get(first["to"], []):
        if nodes[edge["to"]]["path"] != nodes[caller]["path"]:
            edges.append(edge)
            break
    steps = []
    for edge in edges:
        node = nodes[edge["from"]]
        target = nodes[edge["to"]]
        line = edge["line"]
        steps.append(
            {
                "path": node["path"],
                "symbol": node["name"],
                "definition": node["start"],
                "title": node["name"],
                "explanation": f"Line {line} calls {target['name']} in {target['path']}.",
                "lines": [max(node["start"], line - 2), min(node["end"], line + 2)],
            }
        )
    last = nodes[edges[-1]["to"]]
    preceding = nodes[edges[-1]["from"]]
    steps.append(
        {
            "path": last["path"],
            "symbol": last["name"],
            "definition": last["start"],
            "title": last["name"],
            "explanation": f"The call from {preceding['name']} resolves to this definition on line {last['start']}.",
            "lines": [last["start"], min(last["end"], last["start"] + 7)],
        }
    )
    return {
        "repo_id": metadata["id"],
        "slug": metadata["full_name"],
        "commit": index["commit"],
        "title": f"From {Path(nodes[caller]['path']).name} to {last['name']}",
        "steps": steps,
    }


def publish(state, repository, metadata_file, store, review=None):
    def read(path):
        return json.loads(path.read_bytes())

    data = (state / "index.json").read_bytes()
    receipt = read(state / "index-receipt.json")
    if hashlib.sha256(data).hexdigest() != receipt["sha256"]:
        raise ValueError("index receipt mismatch")
    index = json.loads(data)
    metadata = read(metadata_file)
    booking = read(state / "reservation.json")
    cleanup = read(state / "cleanup.json")
    if (
        receipt["attempt"] != booking["attempt"]
        or receipt["attempt"] != cleanup["attempt"]
        or receipt["sandbox"] != cleanup["id"]
        or receipt["indexer"] != index["indexer"]
        or receipt["version"] != index["version"]
    ):
        raise ValueError("guest index does not match the completed Azure attempt")
    plan = read(review) if review else automatic_review(index, metadata)
    if metadata["private"] or (metadata["id"], metadata["full_name"]) != (
        plan["repo_id"],
        plan["slug"],
    ):
        raise ValueError("public repository identity mismatch")
    commit = plan["commit"]
    if (
        index["commit"] != commit
        or receipt["commit"] != commit
        or not re.fullmatch("[0-9a-f]{40}", commit)
    ):
        raise ValueError("source revision mismatch")
    if (
        not 2 <= len(plan["steps"]) <= 10
        or not isinstance(plan["repo_id"], int)
        or plan["repo_id"] <= 0
    ):
        raise ValueError("invalid walkthrough")

    def git(*args):
        return subprocess.check_output(
            ["git", "-C", str(repository), *args], timeout=15
        )

    origin = git("remote", "get-url", "origin").decode().strip().removesuffix(".git")
    if origin.lower() != ("https://github.com/" + plan["slug"]).lower():
        raise ValueError("checkout origin differs from reviewed repository")
    tree = {
        os.fsdecode(path): meta.split()[2].decode()
        for row in git("ls-tree", "-rz", commit).split(b"\0")
        if row
        for meta, path in [row.split(b"\t", 1)]
    }
    if tree != {name: entry["blob"] for name, entry in index["files"].items()}:
        raise ValueError("index does not cover this commit tree")
    resolved = []
    for step in plan["steps"]:
        matches = [
            (k, b)
            for k, b in index["blocks"].items()
            if (b["name"], b["path"]) == (step["symbol"], step["path"])
            and b["start"] == step.get("definition", b["start"])
        ]
        if len(matches) != 1:
            raise ValueError("ambiguous or missing symbol")
        resolved.append(matches[0])
    blocks = []
    for i, ((key, node), step) in enumerate(zip(resolved, plan["steps"])):
        start, end = step["lines"]
        if not node["start"] <= start <= end <= node["end"] or end - start > 16:
            raise ValueError("excerpt outside indexed definition")
        if i + 1 < len(resolved) and not any(
            e["from"] == key
            and e["to"] == resolved[i + 1][0]
            and start <= e["line"] <= end
            for e in index["edges"]
        ):
            raise ValueError("no resolved call in the cited lines")
        source = git("cat-file", "blob", tree[node["path"]]).decode().splitlines()
        blocks.append(
            {
                "title": step["title"],
                "explanation": step["explanation"],
                "symbol": node["name"],
                "path": node["path"],
                "start": start,
                "end": end,
                "code": "\n".join(source[start - 1 : end]),
            }
        )
    coverage = [f["coverage"] for f in index["files"].values()]
    result = {
        "repo_id": plan["repo_id"],
        "slug": plan["slug"],
        "commit": commit,
        "title": plan["title"],
        "tracked": len(tree),
        "indexed": coverage.count("indexed"),
        "partial": any(s not in ("indexed", "non-Python") for s in coverage),
        "unresolved_or_external": index["unresolvedOrExternal"],
        "blocks": blocks,
    }
    store.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=store, mode="w", delete=False) as f:
        json.dump(result, f, ensure_ascii=False)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, store / f"{plan['repo_id']}-{commit}.json")


if __name__ == "__main__":
    p = argparse.ArgumentParser()
    p.add_argument(
        "--review",
        type=Path,
        help="Optional editorial titles and a selected path through the verified graph",
    )
    for name in ("state", "repository", "metadata", "store"):
        p.add_argument(name, type=Path)
    a = p.parse_args()
    publish(a.state, a.repository, a.metadata, a.store, a.review)
