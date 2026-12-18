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


def stage_sources(repo, files, root):
    """Materialize only bounded Python text in a new, private, disposable import tree."""
    import re

    selected = []
    for name, entry in files.items():
        if entry["coverage"] != "pending":
            continue
        if not re.fullmatch(r"(?:[\w-]+/)*[\w-]+\.py", name) or len(name.encode()) > 512:
            entry["coverage"] = "unsupported path"
            continue
        selected.append((name, entry))
    if not selected:
        return
    blobs = subprocess.check_output(
        ["git", "-C", str(repo), "cat-file", "--batch"],
        input=b"".join(e["blob"].encode() + b"\n" for _, e in selected), timeout=20,
    )
    offset = 0
    for name, entry in selected:
        header = blobs.index(b"\n", offset)
        oid, kind, size = blobs[offset:header].split()
        offset = header + 1
        data = blobs[offset:offset + int(size)]
        offset += int(size) + 1
        if oid.decode() != entry["blob"] or kind != b"blob" or len(data) != int(size):
            raise ValueError("inconsistent source blob")
        try:
            data.decode("utf-8")
        except UnicodeError:
            entry["coverage"] = "encoding unsupported"
            continue
        target = root / name
        target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        with target.open("xb") as f:
            f.write(data)


def scan(root, commit, *, repository=None):
    import jedi
    from lesson_facts import annotate
    from setup_agent import inventory, investigate

    repo = repository or root
    if git(repo, "rev-parse", "HEAD").decode().strip() != commit:
        raise ValueError("unexpected checkout revision")
    files = {}
    blocks = {}
    calls = []
    jedi.settings.auto_import_modules = []
    rows = git(repo, "ls-tree", "-rz", "--long", "HEAD").split(b"\0")
    if len(rows) > 5001:
        raise ValueError("tree exceeds the 5000-file inventory limit")
    documents = investigate(inventory(rows), lambda oid: git(repo, "cat-file", "blob", oid))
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
        entry["coverage"] = "pending"
    if repository is not None:
        stage_sources(repository, files, root)
    # Many packages put the import root under src/. Never import a project
    # module or infer paths from its virtualenv or setup.py.
    roots = [str(root / "src"), str(root)] if (root / "src").is_dir() else [str(root)]
    project = jedi.Project(root, sys_path=roots, smart_sys_path=False, load_unsafe_extensions=False)
    for path, entry in files.items():
        if entry["coverage"] != "pending":
            continue
        try:
            with tokenize.open(root / path) as f:
                source = f.read()
        except (UnicodeError, LookupError, SyntaxError):
            entry["coverage"] = "encoding unsupported"
            continue
        try:
            tree = ast.parse(source)
        except (ValueError, SyntaxError):
            entry["coverage"] = "syntax unsupported"
            continue
        entry["coverage"] = "indexed"
        script = jedi.Script(source, path=root / path, project=project)
        first_call = len(calls)
        lines = source.splitlines()
        visit(tree, None, lines, path, root, script, blocks, calls)
        annotate(tree, lines, path, blocks, calls[first_call:])
    edges = [e for e in calls if e.get("to") in blocks]
    return {
        "commit": commit,
        "indexer": "jedi",
        "version": jedi.__version__,
        "files": files,
        "setup_documents": documents,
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
        edge = {"from": owner, "line": node.lineno, "column": node.col_offset, **(context or {})}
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
