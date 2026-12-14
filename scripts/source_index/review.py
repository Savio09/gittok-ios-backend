"""Build a reading path using only calls resolved by the isolated indexer."""

from collections import defaultdict
from pathlib import Path
import re


def role(node):
    path = Path(node["path"].lower())
    dirs = set(path.parts[:-1])
    if dirs & {"tests", "test", "testing"} or path.stem.startswith("test_") or path.stem.endswith("_test"):
        return "test"
    if dirs & {"tools", "scripts", "benchmarks", "docs", "vendor", "vendored"} or path.name in {"setup.py", "conftest.py"}:
        return "support"
    if dirs & {"examples", "example", "demo", "demos"}:
        return "example"
    return "product"


def graph(index):
    nodes = index["blocks"]
    roles = {key: role(node) for key, node in nodes.items()}
    calls, callers, tests = defaultdict(dict), defaultdict(set), defaultdict(set)
    for edge in index["edges"]:
        src, dst, line = edge["from"], edge["to"], edge["line"]
        if src == dst or roles[dst] != "product" or not nodes[src]["start"] <= line <= nodes[src]["end"]:
            continue
        if roles[src] == "test" and nodes[src]["name"].startswith("test"):
            tests[dst].add(src)
        if roles[src] in {"example", "product"}:
            calls[src][dst] = min(line, calls[src].get(dst, line))
            if roles[src] == "product":
                callers[dst].add(src)
    return calls, callers, tests


def test_subject(name):
    words = re.sub(r"(?<=[a-z0-9])(?=[A-Z])", " ", name.removeprefix("test"))
    return " ".join(words.replace("_", " ").lower().split())[:85]


def automatic_review(index, metadata):
    nodes = index["blocks"]
    calls, callers, tests = graph(index)
    if not calls:
        raise ValueError("no resolved call into product code")

    def rank(key):
        # Prefer routines used both by the application and by tests. Repeated
        # calls from one caller don't count as independent evidence.
        return (
            role(nodes[key]) != "product",
            not (tests[key] and callers[key]),
            not any(tests[target] for target in calls.get(key, ())),
            -len(tests[key]),
            -len(callers[key]),
            nodes[key]["name"].startswith("_"),
            key,
        )

    path = [min(calls, key=rank)]
    while len(path) < 4:
        options = set(calls.get(path[-1], ())) - set(path)
        if not options:
            break

        def follow(key):
            onward = set(calls.get(key, ())) - set(path)
            return (-len(tests[key]), not any(tests[target] for target in onward),
                    -len(onward), calls[path[-1]][key], key)

        path.append(min(options, key=follow))

    steps = []
    for pos, key in enumerate(path):
        node = nodes[key]
        name, start, end = node["name"], node["start"], node["end"]
        target = path[pos + 1] if pos + 1 < len(path) else None
        line = calls[key][target] if target else node.get("decision", start)
        lo = max(start, min(line - 7, end - 16))
        hi = min(end, lo + 16)
        previous = path[pos - 1] if pos else min(callers[key], default=None)
        caller = nodes[previous]["name"] if previous else None
        if caller and target:
            why = f"{caller} relies on {name}, which calls {nodes[target]['name']}."
        elif target:
            why = f"{name} passes control to {nodes[target]['name']} on line {line}."
        else:
            why = f"{caller} calls this implementation in {Path(node['path']).name}."
        if node.get("purpose"):
            why = f'“{node["purpose"]}” {why}'
        elif len(callers[key]) > 1:
            why += f" Changes here can affect {len(callers[key])} project functions."
        step = dict(path=node["path"], symbol=name, definition=start, title=name,
                    lines=[lo, hi], focus=[line, line], explanation=why)
        if tests[key]:
            test = min(tests[key], key=lambda k: (name.lower() not in nodes[k]["name"].lower(), k))
            step["test"] = test
            subject = test_subject(nodes[test]["name"])
            step["contribution"] = (
                f"Read the “{subject}” test. What input would you add before changing {name}?"
                if subject else f"Check what the test expects from {name} before changing it."
            )
        elif target:
            step["contribution"] = f"What does {name} pass to {nodes[target]['name']}? Pick one boundary case to test."
        else:
            step["contribution"] = f"Try a test that exercises {name} through {caller}. What result should stay the same?"
        steps.append(step)
    return {
        "repo_id": metadata["id"], "slug": metadata["full_name"], "commit": index["commit"],
        "title": f"How {steps[0]['symbol']} uses {steps[-1]['symbol']}", "steps": steps,
    }
