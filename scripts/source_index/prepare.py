"""Stage an immutable public Python tree without checking it out on the operator."""
import json
import os
from pathlib import Path
import re
import resource
import subprocess
import sys
import urllib.request

from azure_index import NoRedirect

MIB = 1024 * 1024
SLUG = re.compile(r"[a-zA-Z0-9][a-zA-Z0-9-]{0,38}/[a-zA-Z0-9_.-]{1,100}")
SHA = re.compile(r"[0-9a-f]{40}")


class Unsupported(ValueError):
    pass


def validate(job):
    if (type(job.get("id")) is not int or not 0 < job["id"] < 2**63
            or not SLUG.fullmatch(job.get("slug", "")) or job["slug"].split("/")[1] in (".", "..")
            or not SHA.fullmatch(job.get("commit", ""))):
        raise ValueError("invalid repository selection")


def github(path, token=""):
    request = urllib.request.Request("https://api.github.com/repos/" + path,
                                     headers={"User-Agent": "GitTok-source-index"})
    if token:
        if not re.fullmatch(r"ghp_[a-zA-Z0-9]+", token):
            raise ValueError("public metadata requires a classic no-scope credential")
        request.add_unredirected_header("Authorization", "Bearer " + token)
    with urllib.request.build_opener(NoRedirect).open(request, timeout=15) as response:
        if token:
            # Match the Go public client. Check every response before reading
            # its body and never retry a rejected credential anonymously.
            scopes = response.headers.get_all("X-OAuth-Scopes")
            if not scopes or any(value.strip() for value in scopes):
                raise ValueError("cannot verify empty GitHub scopes")
        data = response.read(2 * MIB + 1)
    if len(data) > 2 * MIB:
        raise Unsupported("repository metadata exceeds limit")
    return json.loads(data)


def eligible(tree, *, bare_only=False, short_index=False):
    files = [e for e in tree["tree"] if e["type"] != "tree"]
    if (tree.get("truncated") is not False or not 1 <= len(files) <= 2000
            or any(e["mode"] not in ("100644", "100755") for e in files)
            or sum(e["size"] for e in files) > 8 * MIB):
        raise Unsupported("tree exceeds the supported checkout")
    if short_index and (len(files) > 100 or sum(e["size"] for e in files) > MIB):
        raise Unsupported("tree exceeds the two-minute index limits")
    paths = [e["path"].lower() for e in files]
    # A documentation template is not an application entry point. The local
    # reader inventories it but only materializes .py blobs. Leave the paid
    # capture/index routing policy unchanged.
    web = any(p.endswith((".htm", ".html"))
              and not (bare_only and p.startswith(("docs/", "doc/"))) for p in paths)
    if web or not any(p.endswith(".py") for p in paths):
        raise Unsupported("outside the Python fallback")


def prepare(job, work, *, bare_only=False, short_index=False, public_token=""):
    validate(job)
    slug, commit = job["slug"], job["commit"]
    meta = github(slug, public_token)
    if (meta["private"] is not False or (meta["id"], meta["full_name"]) != (job["id"], slug)
            or meta["language"] != "Python" or meta["size"] > 8192):
        raise Unsupported("repository outside the public Python fallback")
    eligible(github(slug + "/git/trees/" + commit + "?recursive=1", public_token), bare_only=bare_only,
             short_index=short_index)
    (work / "repo.json").write_text(json.dumps({k: meta[k] for k in ("id", "full_name", "private")}))
    repo = work / "upstream.git"
    env = {"PATH": os.environ["PATH"], "HOME": str(work), "GIT_CONFIG_NOSYSTEM": "1",
           "GIT_CONFIG_GLOBAL": os.devnull, "GIT_TERMINAL_PROMPT": "0", "GIT_ALLOW_PROTOCOL": "https"}
    def git(*args):
        return subprocess.check_output(["git", "-c", "core.hooksPath=/dev/null", "-c",
                                        "http.followRedirects=false", *args], env=env, timeout=45)
    git("init", "--bare", "--template=", str(repo))
    git("-C", str(repo), "remote", "add", "origin", "https://github.com/" + slug + ".git")
    git("-C", str(repo), "fetch", "--depth=1", "--no-tags", "--no-recurse-submodules",
        "origin", commit + ":refs/heads/source")
    git("-C", str(repo), "symbolic-ref", "HEAD", "refs/heads/source")
    if git("-C", str(repo), "rev-parse", "HEAD").decode().strip() != commit:
        raise ValueError("unexpected checkout")
    if bare_only:
        return
    git("-C", str(repo), "bundle", "create", str(work / "source.bundle"), "HEAD", "refs/heads/source")
    if short_index and (work / "source.bundle").stat().st_size > 256 << 10:
        raise Unsupported("bundle exceeds the two-minute index limits")


if __name__ == "__main__":
    resource.setrlimit(resource.RLIMIT_FSIZE, (12 * MIB, 12 * MIB))
    directory = Path(sys.argv[1]).resolve()
    try:
        prepare(json.loads((directory / "job.json").read_text()), directory,
                bare_only="--bare-only" in sys.argv[2:], short_index="--short-index" in sys.argv[2:],
                public_token=os.environ.pop("GITHUB_PUBLIC_TOKEN", ""))
    except Unsupported as error:
        print(error, file=sys.stderr)
        sys.exit(3)
