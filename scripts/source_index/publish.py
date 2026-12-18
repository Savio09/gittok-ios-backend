"""Publish an indexed call path and optional contributor notes at the verified commit."""

import argparse
import hashlib
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path

from review import automatic_review, graph
from setup_agent import inventory, verified_documents


def evidence(step, node, key, next_key, index, tests):
    start, end = step["lines"]
    if not node["start"] <= start <= end <= node["end"] or end - start > 16:
        raise ValueError("excerpt outside indexed definition")
    lo, hi = step.get("focus", [start, end])
    if not start <= lo <= hi <= end:
        raise ValueError("highlight outside cited excerpt")
    if next_key and not any(
        edge["from"] == key and edge["to"] == next_key and lo <= edge["line"] <= hi
        for edge in index["edges"]
    ):
        raise ValueError("no resolved call in the highlighted lines")
    result = {}
    if "focus" in step:
        result.update(focus_start=lo, focus_end=hi)
    if "contribution" in step:
        result["contribution"] = step["contribution"]
    if "test" in step:
        if step["test"] not in tests.get(key, ()):
            raise ValueError("test does not call the cited definition")
        test = index["blocks"][step["test"]]
        result["test"] = dict(path=test["path"], symbol=test["name"],
                              start=test["start"], end=test["end"])
    return result


def test_excerpt(reference, key, target, index, lines, line=None, proof=None):
    """Keep the direct call and its surroundings, even in a long, table-driven test."""
    resolved = [e["line"] for e in index["edges"] if e["from"] == key and e["to"] == target]
    line = min(resolved) if line is None else line
    if line not in resolved:
        raise ValueError("test excerpt must highlight a resolved call")
    start, end = reference["start"], reference["end"]
    if not 1 <= start <= line <= end <= len(lines):
        raise ValueError("test outside indexed source")
    if end - start > 16:
        start = max(start, line - (5 if proof else 2))
        end = min(end, start + 16)
    code = "\n".join(lines[start - 1:end])
    if code and len(code.encode()) <= 2048:
        reference.update(start=start, end=end, call_line=line, code=code)


def validated_example(step, ref, key, node, lines, index):
    item = step.get("example")
    if not item:
        return
    line = item["line"]
    if item["kind"] == "doc" and node.get("example") == item and node["start"] < line < node["end"]:
        pair = lines[line - 1:line + 1]
        if [text.strip() for text in pair] == [">>> " + item["expression"], item["expected"]]:
            return dict(item, code="\n".join(pair))
    if item["kind"] == "test" and ref and ref.get("code") and ref["call_line"] <= line <= ref["end"]:
        assertion = ref["code"].splitlines()[line - ref["start"]]
        if (item["expression"] in assertion and item["expected"] in assertion
                and any(e["from"] == step["test"] and e["to"] == key
                        and e["line"] == ref["call_line"] and e.get("example") == item
                        for e in index["edges"])):
            return item


def read(path):
    return json.loads(path.read_bytes())


def publish_local(work, store):
    """A separate, unpaid producer. Never synthesize a sandbox receipt."""
    job, index, metadata = (read(work / name) for name in ("job.json", "index.json", "repo.json"))
    if (job["id"], job["slug"], job["commit"]) != (metadata["id"], metadata["full_name"], index["commit"]):
        raise ValueError("local index differs from selection")
    return _publish_graph(index, work / "upstream.git", metadata, store, "local_static")


def publish(state, repository, metadata_file, store, review=None):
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
    if metadata["private"]:
        raise ValueError("public repository identity mismatch")
    commit = index["commit"]
    if (
        receipt["commit"] != commit
        or not re.fullmatch("[0-9a-f]{40}", commit)
    ):
        raise ValueError("source revision mismatch")
    return _publish_graph(index, repository, metadata, store, "sandbox_static", review)


def _publish_graph(index, repository, metadata, store, origin_kind, review=None):
    commit = index["commit"]
    if metadata["private"] is not False or not re.fullmatch("[0-9a-f]{40}", commit):
        raise ValueError("expected a pinned public repository")

    def git(*args):
        return subprocess.check_output(
            ["git", "-C", str(repository), *args], timeout=15
        )

    origin = git("remote", "get-url", "origin").decode().strip().removesuffix(".git")
    if origin.lower() != ("https://github.com/" + metadata["full_name"]).lower():
        raise ValueError("checkout origin differs from reviewed repository")
    rows = git("ls-tree", "-rz", "--long", commit).split(b"\0")
    tree = {
        os.fsdecode(path): meta.split()[2].decode()
        for row in rows
        if row
        for meta, path in [row.split(b"\t", 1)]
    }
    if tree != {name: entry["blob"] for name, entry in index["files"].items()}:
        raise ValueError("index does not cover this commit tree")
    # Setup is useful even for a repository without a teachable Python graph.
    # Re-read the actual blobs from the host clone, never guest-supplied prose.
    selected = index.get("setup_documents", [])
    if selected:
        docs = verified_documents(inventory(rows), selected, lambda oid: git("cat-file", "blob", oid))
        payload = dict(repo_id=metadata["id"], slug=metadata["full_name"], commit=commit,
                       origin=origin_kind, documents=docs)
        atomic_json(store / "setup", f"{metadata['id']}-{commit}.json", payload)
    plan = read(review) if review else automatic_review(index, metadata)
    if (metadata["id"], metadata["full_name"], commit) != (
        plan["repo_id"], plan["slug"], plan["commit"]
    ):
        raise ValueError("review does not match the indexed public revision")
    if (
        not 2 <= len(plan["steps"]) <= 10
        or type(plan["repo_id"]) is not int
        or plan["repo_id"] <= 0
    ):
        raise ValueError("invalid walkthrough")
    _, _, tests = graph(index)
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
        next_key = resolved[i + 1][0] if i + 1 < len(resolved) else None
        details = evidence(step, node, key, next_key, index, tests)
        if "test" in details:
            ref = details["test"]
            test_blob = git("cat-file", "blob", tree[ref["path"]])
            try:
                lines = test_blob.decode().splitlines()
            except UnicodeDecodeError:
                pass  # Keep a link to the original for non-UTF-8 tests.
            else:
                test_excerpt(ref, step["test"], key, index, lines, step.get("test_line"), step.get("example"))
        source = git("cat-file", "blob", tree[node["path"]]).decode().splitlines()
        if end > len(source):
            raise ValueError("excerpt extends beyond the source file")
        if review is None:
            example = validated_example(step, details.get("test"), key, node, source, index)
            if example:
                details["example"] = example
            if step.get("call_name"):
                details["call_name"] = step["call_name"]
            if "caller_count" in step:
                details["caller_count"] = step["caller_count"]
        blocks.append(
            {
                **details,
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
        "origin": origin_kind,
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
    if len(json.dumps(result, ensure_ascii=False).encode()) > 64 * 1024:
        raise ValueError("trace exceeds preview limit")
    atomic_json(store, f"{plan['repo_id']}-{commit}.json", result)


def atomic_json(store, name, result):
    store.mkdir(mode=0o700, parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=store, mode="w", delete=False) as f:
        json.dump(result, f, ensure_ascii=False)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, store / name)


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
