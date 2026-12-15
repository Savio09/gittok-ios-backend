"""Extract small, citable facts from Python syntax. Never evaluate examples."""
import ast
from io import StringIO
import re
import tokenize


def compact(node, limit=55):
    text = ast.unparse(node)
    if 0 < len(text) <= limit and text.isprintable():
        return text
    return ""


def literal(node):
    if isinstance(node, ast.Constant):
        return isinstance(node.value, (str, int, float, bool)) or node.value is None
    if isinstance(node, (ast.List, ast.Tuple)) and len(node.elts) <= 5:
        return all(isinstance(item, ast.Constant) and literal(item) for item in node.elts)
    return False


def source_part(line, node):
    return line.encode()[node.col_offset:node.end_col_offset].decode()


def challenge(expression, expected, alternative, line, kind):
    if (expression and expected and alternative and expected != alternative
            and len(expression) <= 64 and max(len(expected), len(alternative)) <= 46
            and all(x.isprintable() for x in (expression, expected, alternative))):
        return dict(kind=kind, line=line, expression=expression, expected=expected, alternative=alternative)


def distractor(node, subject):
    # Options are alternatives to the cited expectation, never claimed test runs.
    if isinstance(node, ast.List):
        return "[]" if node.elts else "[None]"
    if isinstance(node, ast.Tuple):
        return "()" if node.elts else "(None,)"
    value = node.value
    if type(value) is bool:
        return str(not value)
    if isinstance(value, int):
        return str(value + 1)
    if isinstance(value, str):
        if isinstance(subject, ast.Call) and subject.args and isinstance(subject.args[0], ast.Constant):
            original = subject.args[0].value
            if isinstance(original, str) and original != value:
                return repr(original)
        if value:
            return "''"
    return None


def documented_example(node, lines):
    if not ast.get_docstring(node):
        return
    doc = node.body[0]
    for number in range(doc.lineno, doc.end_lineno):
        first, second = lines[number - 1].strip(), lines[number].strip()
        if not first.startswith(">>> ") or max(len(first), len(second)) > 80:
            continue
        try:
            call = ast.parse(first[4:], mode="eval").body
            value = ast.parse(second, mode="eval").body
        except (SyntaxError, ValueError):
            continue
        if not (isinstance(call, ast.Call) and isinstance(call.func, ast.Name)
                and call.func.id == node.name and not call.keywords and all(map(literal, call.args))
                and literal(value) and source_part(second, value) == second):
            continue
        item = challenge(first[4:], second, distractor(value, call), number, "doc")
        if item:
            return item


def assertion(node, lines, call):
    """Use one literal equality, never a negation, an arbitrary expression or a guess."""
    if node.lineno != node.end_lineno or len(lines[node.lineno-1]) > 170:
        return
    if isinstance(node, ast.Assert):
        test = node.test
        if not (isinstance(test, ast.Compare) and len(test.ops) == 1
                and isinstance(test.ops[0], (ast.Eq, ast.Is))):
            return
        a, b = test.left, test.comparators[0]
    elif isinstance(node, ast.Expr) and isinstance(node.value, ast.Call):
        test = node.value
        if not (isinstance(test.func, ast.Attribute) and test.func.attr == "assertEqual"
                and isinstance(test.func.value, ast.Name) and test.func.value.id == "self"
                and len(test.args) >= 2):
            return
        a, b = test.args[:2]
    else:
        return
    if literal(a):
        a, b = b, a
    if not literal(b):
        return
    # A direct call or an observable value after it. A test may check a side
    # effect, so never label a named observation as the function's return value.
    if a is not call and not isinstance(a, (ast.Name, ast.Attribute)):
        return
    line = lines[node.lineno-1]
    return challenge(source_part(line, a), source_part(line, b), distractor(b, a), node.lineno, "test")


def outcome(statement):
    if isinstance(statement, ast.If):
        statement = statement.body[0]
    if isinstance(statement, ast.Return):
        if statement.value is None:
            return "returns without a value"
        value = compact(statement.value, 45)
        if value:
            return "returns " + value
    if isinstance(statement, ast.Raise) and statement.exc:
        name = statement.exc.func if isinstance(statement.exc, ast.Call) else statement.exc
        if isinstance(name, (ast.Name, ast.Attribute)):
            return "raises " + compact(name)


def describe(call, parents):
    """Distinguish feeding a helper, returning its value and iterating its result."""
    fn = call.func
    alias = fn.id if isinstance(fn, ast.Name) else fn.attr
    fact = {"called_as": alias}
    expression = compact(call, 52)
    if expression:
        fact["expression"] = expression
    child = call
    while child in parents:
        parent = parents[child]
        if isinstance(parent, ast.Call) and child in parent.args:
            name = compact(parent.func, 32)
            if name:
                fact.update(use="argument", binding=name)
            break
        if isinstance(parent, (ast.For, ast.AsyncFor)) and child is parent.iter:
            fact.update(use="iteration", binding=compact(parent.target, 28))
            break
        if isinstance(parent, ast.Assign) and child is parent.value:
            fact.update(use="binding", binding=compact(parent.targets[0], 28))
            # Only name a consumer in the immediately following statement.
            owner = parents.get(parent)
            body = getattr(owner, "body", None)
            if isinstance(body, list) and parent in body and isinstance(parent.targets[0], ast.Name):
                offset = body.index(parent) + 1
                if offset < len(body):
                    statement = body[offset]
                    value = getattr(statement, "value", None)
                    if isinstance(value, ast.Call) and any(isinstance(arg, ast.Name)
                            and arg.id == fact["binding"] for arg in value.args):
                        fact["consumer"] = compact(value.func, 36)
                    elif isinstance(statement, ast.If) and any(isinstance(n, ast.Name)
                            and n.id == fact["binding"] for n in ast.walk(statement.test)):
                        fact["comparison"] = compact(statement.test, 48)
            break
        if isinstance(parent, ast.Tuple) and isinstance(parents.get(parent), ast.Return):
            fact.update(use="tuple", binding=str(parent.elts.index(child) + 1))
            break
        if isinstance(parent, ast.Return) and child is parent.value:
            fact.update(use="return")
            break
        if isinstance(parent, ast.stmt):
            break
        if not isinstance(parent, ast.Await):
            break
        child = parent
    return fact


def source_notes(lines):
    """Only cite actual comments. Text inside a string is not a task."""
    notes = {}
    try:
        for token in tokenize.generate_tokens(StringIO("\n".join(lines)).readline):
            if token.type != tokenize.COMMENT:
                continue
            match = re.fullmatch(r"#\s*(TODO|FIXME)\b[:\s-]+(.{4,100})", token.string, re.I)
            if match and match[2].isprintable():
                notes[token.start[0]] = match[2].strip()
    except (tokenize.TokenError, IndentationError):
        return {}
    return notes


def annotate(tree, lines, path, blocks, edges):
    """Enrich resolved calls only. Join by byte position, even for nested calls."""
    notes = source_notes(lines)
    parents = {child: parent for parent in ast.walk(tree) for child in ast.iter_child_nodes(parent)}
    by_position = {(e["line"], e.pop("column")): e for e in edges if "to" in e}
    for node in ast.walk(tree):
        if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
            block = blocks[f"{path}:{node.lineno}"]
            doc = documented_example(node, lines)
            if doc:
                block["example"] = doc
            if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
                for arg, default in zip(reversed(node.args.args), reversed(node.args.defaults)):
                    if (arg.arg == block.get("condition") and isinstance(default, ast.Constant)
                            and isinstance(default.value, str)):
                        block["string_condition"] = True
            body = node.body[1:] if ast.get_docstring(node) is not None else node.body
            if body:
                block["body_start"] = body[0].lineno
                first = max(node.lineno + 1, body[0].lineno - 2)
                near = [[line, text] for line, text in notes.items() if first <= line <= node.end_lineno]
                if near:
                    block["notes"] = near[:4]
            for stmt in body:
                if stmt.lineno == block.get("decision"):
                    result = outcome(stmt)
                    if result:
                        block["outcome"] = result
                    break
        if not isinstance(node, ast.Call):
            continue
        edge = by_position.get((node.lineno, node.col_offset))
        if not edge:
            continue
        edge.update(describe(node, parents))
        if not blocks[edge["from"]]["name"].startswith("test"):
            continue
        stmt = node
        while stmt in parents and not isinstance(stmt, ast.stmt):
            stmt = parents[stmt]
        check = assertion(stmt, lines, node)
        if not check:
            # Follow a call out of a context manager to its first assertion.
            current = stmt
            while isinstance(parents.get(current), (ast.With, ast.AsyncWith)):
                current = parents[current]
            parent = parents.get(current)
            siblings = getattr(parent, "body", None)
            if isinstance(siblings, list) and current in siblings:
                i = siblings.index(current)
                for candidate in siblings[i + 1:i + 4]:
                    if candidate.end_lineno - node.lineno > 9:
                        break
                    check = assertion(candidate, lines, node)
                    if check or not isinstance(candidate, ast.Expr):
                        break
        if check:
            edge["example"] = check
