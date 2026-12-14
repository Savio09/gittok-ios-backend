"""Index tracked Python definitions and resolve call sites without importing target modules."""

import ast
import hashlib
import json
import os
import subprocess
import sys
import tokenize
from pathlib import Path


def git(root, *args):
    return subprocess.check_output(["git", "-C", str(root), *args], timeout=20)


def scan(root, commit):
    import jedi

    if git(root, "rev-parse", "HEAD").decode().strip() != commit:
        raise ValueError("unexpected checkout revision")
    files = {}
    blocks = {}
    calls = []
    project = jedi.Project(
        root, sys_path=[str(root)], smart_sys_path=False, load_unsafe_extensions=False
    )
    jedi.settings.auto_import_modules = []
    rows = git(root, "ls-tree", "-rz", "--long", "HEAD").split(b"\0")
    if len(rows) > 5001:
        raise ValueError("tree exceeds the 5000-file inventory limit")
    source_bytes = 0
    for row in filter(None, rows):
        meta, raw = row.split(b"\t", 1)
        mode, _, blob, size = meta.decode().split()
        path = os.fsdecode(raw)
        entry = files[path] = {"blob": blob, "coverage": "non-Python"}
        if mode not in ("100644", "100755"):
            entry["coverage"] = "non-regular"
            continue
        if not path.endswith(".py"):
            continue
        if int(size) > 512 * 1024 or source_bytes + int(size) > 8 << 20:
            entry["coverage"] = "size limit"
            continue
        source_bytes += int(size)
        with tokenize.open(root / path) as f:
            source = f.read()
        try:
            tree = ast.parse(source)
        except (ValueError, SyntaxError):
            entry["coverage"] = "syntax unsupported"
            continue
        entry["coverage"] = "indexed"
        script = jedi.Script(source, path=root / path, project=project)
        visit(tree, None, source.splitlines(), path, root, script, blocks, calls)
    edges = [e for e in calls if e.get("to") in blocks]
    return {
        "commit": commit,
        "indexer": "jedi",
        "version": jedi.__version__,
        "files": files,
        "blocks": blocks,
        "edges": edges,
        "callSites": len(calls),
        "unresolvedOrExternal": len(calls) - len(edges),
    }


def statement_context(node):
    """Retain a short syntactic unit, never a fixed number of neighboring lines."""
    end = node.end_lineno
    if isinstance(node, ast.If) and end - node.lineno >= 8:
        # In a long if/elif chain the first arm can still fit on one screen.
        end = node.body[-1].end_lineno
    if end - node.lineno >= 8:
        return {}
    if isinstance(node, ast.If):
        kind = "branch"
    elif isinstance(node, (ast.For, ast.AsyncFor, ast.While)):
        kind = "loop"
    elif node.end_lineno > node.lineno:
        kind = "statement"
    else:
        return {}
    result = {"region": [node.lineno, end], "kind": kind}
    if isinstance(node, ast.If):
        condition = ast.unparse(node.test)
        if len(condition) <= 60 and condition.isprintable():
            result["condition"] = condition
    return result


def definition_context(node):
    """Keep the author's short description and a real decision in a terminal function."""
    context = {}
    doc = ast.get_docstring(node)
    if doc:
        paragraph = " ".join(doc.strip().split("\n\n", 1)[0].split())
        first, period, _ = paragraph.partition(". ")
        summary = first + ("." if period else "")
        if 1 <= len(summary) <= 140 and summary.isprintable():
            context["purpose"] = summary
    if not isinstance(node, ast.ClassDef):
        for statement in node.body:
            if isinstance(statement, (ast.If, ast.For, ast.While, ast.Try, ast.Return, ast.Raise)):
                context["decision"] = statement.lineno
                context.update(statement_context(statement))
                break
    return context


def visit(node, owner, lines, path, root, script, blocks, calls, context=None):
    if isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
        context = None
        owner = f"{path}:{node.lineno}"
        blocks[owner] = {
            "name": node.name,
            "path": path,
            "start": node.lineno,
            "end": node.end_lineno,
            **definition_context(node),
        }
    elif isinstance(node, ast.stmt) and owner:
        # Prefer the nearest compact decision to a single statement inside it.
        if (not context or node.lineno > context["region"][1]
                or isinstance(node, (ast.If, ast.For, ast.AsyncFor, ast.While))):
            context = statement_context(node)
    if isinstance(node, ast.Call) and owner:
        fn = node.func
        edge = {"from": owner, "line": node.lineno, **(context or {})}
        calls.append(edge)
        if isinstance(fn, (ast.Name, ast.Attribute)):
            # AST columns are UTF-8 byte offsets. Jedi positions count text characters.
            column = (
                len(lines[fn.end_lineno - 1].encode()[: fn.end_col_offset].decode()) - 1
            )
            targets = script.goto(fn.end_lineno, column, follow_imports=True)
            if (
                len(targets) == 1
                and targets[0].type in ("class", "function")
                and targets[0].module_path
                and targets[0].line
            ):
                try:
                    target_path = targets[0].module_path.relative_to(root)
                except ValueError:
                    pass
                else:
                    edge["to"] = f"{target_path.as_posix()}:{targets[0].line}"
    for child in ast.iter_child_nodes(node):
        visit(child, owner, lines, path, root, script, blocks, calls, context)


if __name__ == "__main__":
    root, commit, output = sys.argv[1:]
    graph = scan(Path(root).resolve(), commit)
    data = json.dumps(graph, separators=(",", ":")).encode()
    if len(data) > 2 << 20:
        raise ValueError("index exceeds export ceiling")
    Path(output).write_bytes(data)
    print(
        json.dumps(
            {
                "commit": commit,
                "sha256": hashlib.sha256(data).hexdigest(),
                "bytes": len(data),
                "indexer": graph["indexer"],
                "version": graph["version"],
            }
        )
    )
