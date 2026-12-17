"""Build a reading path using only calls resolved by the isolated indexer."""

from collections import defaultdict
from lessons import pick_test, purpose, teach, test_edges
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
            if dst not in calls[src] or line < calls[src][dst]["line"]:
                calls[src][dst] = edge
            if roles[src] == "product":
                callers[dst].add(src)
    return calls, callers, tests


def test_subject(name):
    words = re.sub(r"(?<=[a-z0-9])(?=[A-Z])", " ", name.removeprefix("test"))
    return " ".join(words.replace("_", " ").lower().split())[:85]


def highlight(source, line, start, end):
    # Older indexes contain just the call line. Only expand it with a bounded
    # statement from this same definition that includes the selected call.
    region = source.get("region")
    if (isinstance(region, list) and len(region) == 2
            and all(type(n) is int for n in region)
            and start <= region[0] <= line <= region[1] <= end
            and region[1] - region[0] < 8):
        return region, source.get("kind")
    return [line, line], None


class NoReadingPath(ValueError):
    """There is no connected product path to teach at this revision."""


def automatic_review(index, metadata):
    nodes = index["blocks"]
    calls, callers, tests = graph(index)
    if not calls:
        raise NoReadingPath("no resolved call into product code")

    candidates = test_edges(index, tests)
    selected_test = {k: pick_test(nodes[k], edges, nodes) for k, edges in candidates.items()}

    def rank(key):
        # Prefer routines used both by the application and by tests. Repeated
        # calls from one caller don't count as independent evidence.
        return (
            role(nodes[key]) != "product",
            nodes[key]["name"].startswith("_") and "body_start" in nodes[key],
            not (tests[key] and (nodes[key].get("example") or selected_test[key].get("example"))),
            not (tests[key] and callers[key]),
            -len(tests[key]),
            not any(tests[target] for target in calls.get(key, ())),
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
                    -len(onward), calls[path[-1]][key]["line"], key)

        path.append(min(options, key=follow))

    steps = []
    for pos, key in enumerate(path):
        node = nodes[key]
        name, start, end = node["name"], node["start"], node["end"]
        target = path[pos + 1] if pos + 1 < len(path) else None
        selected = calls[key][target] if target else node
        line = selected["line"] if target else node.get("decision", start)
        focus, kind = highlight(selected, line, start, end)
        lo = max(start, min(line - 7, end - 16))
        hi = min(end, lo + 16)
        previous = path[pos - 1] if pos else min(callers[key], default=None)
        caller = nodes[previous]["name"] if previous else None
        if "body_start" in node:
            step = dict(path=node["path"], symbol=name, definition=start, focus=focus)
            teach(step, node, selected if target else None, selected_test.get(key), nodes,
                  caller, pos == 0, callers[key])
            steps.append(step)
            continue
        # Legacy sandbox exports do not carry AST usage or assertion facts.
        if target and caller and caller != name:
            why = f"{caller} calls {name}. Follow the call to {nodes[target]['name']} on line {line}."
        elif target:
            why = f"{name} calls {nodes[target]['name']} on line {line}."
        else:
            why = f"{caller} calls this implementation in {Path(node['path']).name}."
        if node.get("purpose"):
            why = f'“{node["purpose"]}” {why}'
        elif len(callers[key]) > 1:
            why += f" Changes here can affect {len(callers[key])} project functions."
        step = dict(path=node["path"], symbol=name, definition=start, title=name,
                    lines=[lo, hi], focus=focus, explanation=why)
        question = {
            "branch": "Which inputs make this condition true and false?",
            "loop": "What happens if the loop runs zero times? What about twice?",
        }.get(kind)
        condition = selected.get("condition")
        if (kind == "branch" and isinstance(condition, str) and condition.isprintable()
                and 0 < len(condition) <= 60):
            if target:
                question = f"Can {nodes[target]['name']} still run when “{condition}” is false?"
            else:
                question = f"What changes when “{condition}” is false?"
        if tests[key]:
            test = min(tests[key], key=lambda k: (name.lower() not in nodes[k]["name"].lower(), k))
            step["test"] = test
            subject = test_subject(nodes[test]["name"])
            intro = f"Read the “{subject}” test." if subject else f"Read the test for {name}."
            step["contribution"] = intro + " " + (question or f"What input would you add before changing {name}?")
        elif question:
            step["contribution"] = question
        elif target:
            step["contribution"] = f"What does {name} pass to {nodes[target]['name']}? Pick one boundary case to test."
        else:
            step["contribution"] = f"Try a test that exercises {name} through {caller}. What result should stay the same?"
        steps.append(step)
    subject = purpose(nodes[path[0]]) if nodes[path[0]].get("body_start") else ""
    # A convenience function often only forwards to a method of the same name.
    # Prefer the implementation's description of the behavior in that case.
    if (len(path) > 1 and nodes[path[0]]["name"] == nodes[path[1]]["name"]
            and calls[path[0]][path[1]].get("use") == "return"):
        subject = purpose(nodes[path[1]]) or subject
    if len(subject) > 60:
        clause = re.split(r" (?:so that|in order to|for which) ", subject, maxsplit=1)[0]
        if len(clause) >= 24:
            subject = clause
    title = subject.rstrip(".") if subject and len(subject) <= 95 else (
        f"How {steps[0]['symbol']} uses {steps[-1]['symbol']}")
    return {
        "repo_id": metadata["id"], "slug": metadata["full_name"], "commit": index["commit"],
        "title": title, "steps": steps,
    }
