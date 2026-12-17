"""Turn the selected graph edges into short, source-backed reading steps."""
import re
from collections import defaultdict


def purpose(node):
    text = re.sub(r":(?:\w+:)*\w+:\x60([^\x60]+)\x60", r"\1", node.get("purpose", ""))
    text = re.sub(r" <[\w.]+>", "", text)
    text = re.sub(r"\x60+([^\x60]+)\x60+|\*([\w.]+)\*", r"\1\2", text)
    return text if not text.startswith((":", ">>>", "#", "..")) else ""


def test_edges(index, tests):
    by_target = defaultdict(list)
    for edge in index["edges"]:
        if edge["from"] in tests.get(edge["to"], ()):
            by_target[edge["to"]].append(edge)
    return by_target


def pick_test(node, candidates, nodes):
    def score(edge):
        test = nodes[edge["from"]]
        return (
            "example" not in edge,
            test["name"].casefold() != "test_" + node["name"].casefold(),
            node["name"].lower() not in test["name"].lower(),
            test["end"] - test["start"] > 16,
            abs(test["end"] - test["start"] - 7),
            test["path"], test["start"], edge["line"],
        )
    return min(candidates, key=score, default=None)


def excerpt(node, focus):
    first, last = node["body_start"], node["end"]
    start, end = focus
    if first > start:
        first = node["start"]
    # Avoid displaying half a docstring above the first line of implementation.
    if first - node["start"] <= 1 and last - node["start"] < 10:
        first = node["start"]
    if last - first <= 10:
        return [first, last]
    lo = max(first, start - 3)
    if first <= node.get("decision", -1) < start and end - node["decision"] < 8:
        lo = node["decision"]
    hi = min(last, max(end + 3, lo + 7), lo + 16)
    return [lo, hi]


def transfer(node, edge):
    name = node["name"]
    expr = edge.get("expression", edge["called_as"] + "(…)")
    binding = edge.get("binding")
    use = edge.get("use")
    if use == "iteration" and binding:
        return f"For each {binding}", f"The loop gets each {binding} from {expr}."
    if use == "argument" and binding:
        return f"Prepare {binding}’s input", f"{binding} receives the result of {expr}."
    if use == "tuple":
        return "Build the result", f"{expr} supplies item {binding} in the returned tuple."
    if use == "binding" and binding:
        if edge.get("returned"):
            return f"Return {binding}", f"{name} calls {expr} and returns the result as {binding}."
        if edge.get("consumer"):
            return f"Before {edge['consumer']}", f"{expr} runs first. Its result goes into {edge['consumer']} as {binding}."
        if edge.get("comparison"):
            return f"Look up {binding}", f"{expr} gives {binding} its value. The next branch checks {edge['comparison']}."
        return f"Set {binding}", f"{name} stores the result of {expr} in {binding}."
    if use == "return":
        if edge.get("receiver") and edge["called_as"] == name:
            receiver, arg = edge["receiver"], edge["forwarded"]
            return f"Follow {arg}", f"{name} passes {arg} to {receiver}.{name} and returns its result."
        return "Pass back the result", f"{name} returns the result of {expr} directly."
    if edge.get("condition"):
        return "Check the condition", f"The highlighted branch checks {edge['condition']} around {expr}."
    return f"Inside {name}", f"The highlighted call is {expr}."


def explain(node, edge, first, bounds):
    summary, condition = purpose(node), node.get("condition")
    pieces = []
    if summary and (not first or len(summary) > 95):
        pieces.append(summary.rstrip(".") + ".")
    if condition and node.get("outcome") and bounds[0] <= node["decision"] <= bounds[1]:
        pieces.append(f"If {condition}, {node['name']} {node['outcome']}.")
    if edge:
        title, flow = transfer(node, edge)
        pieces.append(flow)
    else:
        title = f"Inside {node['name']}"
        if init := node.get("constructor"):
            title = f"Set {init['field']}"
            pieces.append(f"The constructor stores {init['argument']} in {init['field']}.")
        elif condition:
            title = "Which branch wins?"
        elif node.get("outcome") and not pieces:
            pieces.append(f"{node['name']} {node['outcome']}.")
        if not pieces:
            pieces.append(f"Check the implementation of {node['name']} at line {node.get('decision', node['body_start'])}.")
    if len(" ".join(pieces)) > 195 and len(pieces) > 2:
        pieces = pieces[-2:]
    return title, " ".join(pieces)


def next_change(node, edge, example, bounds, previous, test, variation=None, constructor=None):
    condition = node.get("condition")
    if init := node.get("constructor"):
        where = f" in {test['name']}" if test else ""
        return f"Create two {node['name']} instances with different {init['argument']} values{where}. Does each keep its own value?"
    if condition and bounds[0] <= node["decision"] <= bounds[1]:
        if example and example["kind"] == "doc" and node.get("string_condition"):
            return f"Run the same example with an empty {condition} and with a dash. Compare the two results."
        if condition.startswith("not ") and condition[4:].replace(".", "").isidentifier():
            return f"Compare a case where {condition[4:]} is empty with one where it has a value."
        if node.get("outcome"):
            return f"Compare the result with {condition} true and false. Does the caller handle both?"
        return f"Vary the input so {condition} is true in one case and false in another. Compare the results."
    if example and example["kind"] == "doc":
        expr = example["expression"]
        if re.search(r"[a-zA-Z] [a-zA-Z]", expr):
            variant = re.sub(r"(?<=[a-zA-Z]) (?=[a-zA-Z])", "  ", expr, count=1)
            return f"Try {variant} with an extra space. Should the output change?"
        if re.search(r"[a-z][A-Z]", expr.split("(", 1)[-1]) and expr.split("(", 1)[0].islower():
            variant = re.sub(r"([a-z])([A-Z])", r"\1-\2", expr, count=1)
            return f"Compare {expr} with {variant}. Should they give the same result?"
        if any(c.isalpha() and not c.isascii() for c in expr):
            return f"Try another non-ASCII word beside {expr}. Check which characters survive."
        return f"Start with {expr}. Change one argument and compare the two results."
    if variation and "pair" in variation:
        a, b = variation["pair"]
        default = node.get("default_one")
        if default and default[0] == variation.get("positional"):
            return f"Try {default[1]}=0 instead of the default 1 in {test['name']}. What changes in {a} and {b}?"
        return f"Check both {a} and {b} with the smallest input in {test['name']}. Which part changes first?"
    if variation and "observed" in variation:
        return f"Try {variation['variant']} instead of {variation['original']} in {test['name']}. What should {variation['observed']} be?"
    if variation and "variant" in variation:
        return f"Try {variation['variant']} instead of {variation['original']}. What should the result contain?"
    if example:
        return f"Change one input in {test['name']}. Check whether {example['expression']} should stay the same."
    if edge and edge.get("use") == "iteration":
        return f"Try an empty result from {edge['called_as']}, then two items. Check what {node['name']} returns."
    if edge and edge.get("use") == "binding" and edge.get("binding"):
        if (constructor and constructor["first"] and edge.get("returned")
                and edge.get("first_input") == constructor["argument"]):
            field = constructor["field"].split(".")[-1]
            return f"Call {node['name']} with two different {edge['first_input']} values. Check {edge['binding']}.{field} after each call."
        return f"Check how {edge['binding']} is used after {edge['called_as']} returns. Add a case for the smallest valid input."
    if edge and edge.get("condition"):
        return f"Change the input that controls {edge['condition']}. Does {edge['called_as']} still run?"
    if test:
        return f"Add a second input beside the existing assertion in {test['name']}. Check which part of the result changes."
    if edge:
        return f"Test {node['name']} with a boundary input before changing {edge['called_as']}."
    return f"Exercise {node['name']} through {previous}. Check its result before and after the change."


def teach(step, node, target, test_edge, nodes, previous, first, callers):
    edge = target if target and target.get("called_as") else None
    if edge:
        step["call_name"] = edge["called_as"]
    test = None
    if test_edge:
        step["test"] = test_edge["from"]
        step["test_line"] = test_edge["line"]
        test = nodes[step["test"]]
    example = (test_edge or {}).get("example") or node.get("example")
    if example:
        step["example"] = example
    bounds = excerpt(node, step["focus"])
    note = next(((n, text) for n, text in node.get("notes", [])
                 if bounds[0] - 2 <= n <= bounds[1] and bounds[1] - n <= 16), None)
    if note:
        bounds[0] = min(note[0], bounds[0])
    step["lines"] = bounds
    step["title"], step["explanation"] = explain(node, edge, first, bounds)
    init = nodes[edge["to"]].get("constructor") if edge else None
    step["contribution"] = next_change(node, edge, example, bounds, previous, test,
                                       (test_edge or {}).get("variation"), init)
    if note:
        step["contribution"] = f"Source note on line {note[0]} — “{note[1]}”. Check whether the tests already cover it."
    step["caller_count"] = len(callers)
