"""A bounded, offline PocketFlow reader. The guest proposes paths, never shell actions.

The trusted host reads the selected Git objects again. The same preview builder
interprets these files and files acquired synchronously via the GitHub API.
"""

import re

MAX_FILES = 12
MAX_BYTES = 128 << 10
ALLOWED = re.compile(
    r"(?:(?:docs?|\.github)/)?(?:readme(?:[-_.](?:hacking|dev|development))?|"
    r"contributing|hacking|development|develop|setup|installation|install|"
    r"getting[-_]started|testing|building|quickstart)(?:\.(?:md|rst|txt|mdx))?"
    r"|pyproject\.toml|package\.json|Cargo\.toml"
    r"|\.github/workflows/(?:ci|test|tests|python-app|main)\.ya?ml", re.I | re.ASCII
)
LOCAL_LINK = re.compile(r"\]\((?:\./)?([a-zA-Z0-9._/-]{1,96})(?:#[a-zA-Z0-9_-]+)?\)")
SIGNAL = re.compile(r"\b(?:install(?:ing|ation)?|setup|bootstrap|test(?:s|ing)?|"
                    r"development|contribut\w*|requirements|prerequisites|quick ?start|"
                    r"pytest|tox|make|working on|patches|submissions|pip)\b", re.I)


def inventory(rows):
    files = {}
    for row in filter(None, rows):
        meta, raw = row.split(b"\t", 1)
        mode, kind, sha, size = meta.split()
        name = raw.decode("ascii", errors="replace")
        if (mode in (b"100644", b"100755") and kind == b"blob" and ALLOWED.fullmatch(name)
                and re.fullmatch(b"[a-f0-9]{40}", sha) and 0 < int(size) <= MAX_BYTES):
            files[name] = sha.decode(), int(size)
    return files


def _read(files, name, read_blob):
    oid, size = files[name]
    data = read_blob(oid)
    if len(data) != size or b"\0" in data:
        raise ValueError("invalid setup blob")
    return data.decode("utf-8")


def verified_documents(files, selected, read_blob):
    """Do not accept content, object ids, URLs or sizes from a guest."""
    if type(selected) is not list or len(selected) > MAX_FILES or any(
            type(name) is not str or name not in files for name in selected):
        raise ValueError("unexpected setup source")
    if len(set(selected)) != len(selected) or sum(files[name][1] for name in selected) > MAX_BYTES:
        raise ValueError("invalid setup selection")
    return {name: _read(files, name, read_blob) for name in selected}


def investigate(files, read_blob):
    from pocketflow import Flow, Node

    class ChooseDocument(Node):
        def post(self, state, prep, result):
            while state["queue"] and len(state["seen"]) < MAX_FILES:
                name = state["queue"].pop(0)
                if name in state["seen"] or files[name][1] > state["remaining"]:
                    continue
                state["seen"].add(name)
                state["remaining"] -= files[name][1]
                state["name"] = name
                return "inspect"
            return "finish"

    class ReadDocument(Node):
        def prep(self, state):
            return state["name"]

        def exec(self, name):
            try:
                text = _read(files, name, read_blob)
            except ValueError:
                return False, []
            # Markdown may point at a developer guide the initial crawl missed.
            # Follow only exact matches from the admitted Git tree.
            links = [p for p in LOCAL_LINK.findall(text) if p in files]
            manifest = name.lower() in ("pyproject.toml", "package.json", "cargo.toml")
            return manifest or bool(SIGNAL.search(text)), list(dict.fromkeys(links))

        def post(self, state, prep, result):
            relevant, links = result
            if relevant:
                state["selected"].append(prep)
            state["queue"][:0] = links
            return "choose"

    def priority(name):
        if "/" not in name:
            return 0 if name.lower().endswith((".toml", ".json")) else 1
        return 3 if name.startswith(".github/workflows/") else 2

    choose, read, finish = ChooseDocument(), ReadDocument(), Node()
    choose.next(read, "inspect")
    read.next(choose, "choose")
    choose.next(finish, "finish")
    state = dict(queue=sorted(files, key=lambda name: (priority(name), name)),
                 seen=set(), remaining=MAX_BYTES, selected=[])
    Flow(start=choose).run(state)
    return state["selected"]
