"""Trusted guest observer for reviewed static applications, inside a fresh loopback-only namespace."""

import base64
import fcntl
import hashlib
import json
import os
import re
import resource
import select
import socket
import struct
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path("/tmp/gittok-static")
OUT = ROOT / "out"
PROFILE = Path("/tmp/gittok-browser-home")
BROWSER = ROOT / "browser/chrome-headless-shell"
START = time.monotonic()
WIDTH, HEIGHT = 430, 700


def millis():
    return int(1000 * (time.monotonic() - START))


def chrome(reader, writer):
    # Remap after the subprocess FD allowlist is applied. Duplicate above
    # 16 first to avoid a collision if a pipe is already FD 3 or 4.
    r = fcntl.fcntl(reader, fcntl.F_DUPFD, 16)
    w = fcntl.fcntl(writer, fcntl.F_DUPFD, 16)
    os.dup2(r, 3)
    os.dup2(w, 4)
    for fd in {r, w, reader, writer} - {3, 4}:
        os.close(fd)
    os.execv(
        BROWSER,
        [
            str(BROWSER),
            "--headless",
            "--remote-debugging-pipe",
            "--disable-gpu",
            "--disable-background-networking",
            "--disable-dev-shm-usage",
            "--no-first-run",
            "--user-data-dir=" + str(PROFILE / "profile"),
            "--window-size=430,700",
            "about:blank",
        ],
    )


class Pipe:
    def __init__(self, reader, writer):
        self.reader, self.writer = reader, writer
        self.buffer = bytearray()
        self.seq = 0
        self.session = None

    def call(self, name, params=None, browser=False, timeout=6):
        self.seq += 1
        message = {"id": self.seq, "method": name, "params": params or {}}
        if self.session and not browser:
            message["sessionId"] = self.session
        os.write(self.writer, json.dumps(message).encode() + b"\0")
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            pos = self.buffer.find(b"\0")
            if pos < 0:
                if not select.select(
                    [self.reader], [], [], max(0, end - time.monotonic())
                )[0]:
                    break
                chunk = os.read(self.reader, 65536)
                if not chunk:
                    raise RuntimeError("browser closed its debugging pipe")
                self.buffer.extend(chunk)
                if len(self.buffer) > 2 << 20:
                    raise RuntimeError("browser message too large")
                continue
            response = json.loads(self.buffer[:pos])
            del self.buffer[: pos + 1]
            if response.get("id") == self.seq:
                if "error" in response:
                    raise RuntimeError(
                        f"{name}: {response['error'].get('message', '')[:100]}"
                    )
                return response["result"]
        raise TimeoutError(name)


def descendants(node):
    yield node
    for child in node.get("children", []):
        yield from descendants(child)


def board(pipe):
    root = pipe.call("DOM.getDocument", {"depth": -1})["root"]
    result = [[0] * 4 for _ in range(4)]
    for node in descendants(root):
        attrs = node.get("attributes", [])
        classes = dict(zip(attrs[::2], attrs[1::2])).get("class", "").split()
        if "tile" not in classes:
            continue
        coord = next(
            (
                re.fullmatch(r"tile-position-([1-4])-([1-4])", c)
                for c in classes
                if c.startswith("tile-position-")
            ),
            None,
        )
        values = [n["nodeValue"] for n in descendants(node) if n["nodeName"] == "#text"]
        if not coord or len(values) != 1 or not re.fullmatch(r"[0-9]{1,4}", values[0]):
            raise ValueError("unsettled tile")
        x, y = map(int, coord.groups())
        if result[y - 1][x - 1]:
            raise ValueError("overlapping tiles")
        result[y - 1][x - 1] = int(values[0])
    return result


def choose(before):
    # Prefer a legal slide without a merge so that the spawning tile is observable.
    choices = []
    for key, code, vertical, reverse in [
        ("ArrowLeft", 37, False, False),
        ("ArrowUp", 38, True, False),
        ("ArrowRight", 39, False, True),
        ("ArrowDown", 40, True, True),
    ]:
        distance = 0
        for line in range(4):
            row = [before[i][line] if vertical else before[line][i] for i in range(4)]
            if reverse:
                row.reverse()
            tiles = [v for v in row if v]
            if any(x == y for x, y in zip(tiles, tiles[1:])):
                break
            distance += sum(i for i, v in enumerate(row) if v) - sum(range(len(tiles)))
        else:
            if distance:
                choices.append((distance, key, code))
    if not choices:
        raise ValueError("no legal observable slide")
    return max(choices)[1:]


def observe_move(pipe, record):
    for _ in range(25):
        if sum(v > 0 for row in board(pipe) for v in row) == 2:
            break
        time.sleep(0.12)
    time.sleep(0.35)
    control = board(pipe)
    if sum(v > 0 for row in control for v in row) != 2:
        raise ValueError("expected two initial tiles")
    samples = [millis()]
    record(1.15)
    before = board(pipe)
    samples.append(millis())
    if control != before:
        raise ValueError("board changed without input")
    key, code = choose(before)
    time.sleep(0.035)
    samples.append(millis())
    event = {
        "key": key,
        "code": key,
        "windowsVirtualKeyCode": code,
        "nativeVirtualKeyCode": code,
    }
    pipe.call("Input.dispatchKeyEvent", dict(event, type="rawKeyDown"))
    pipe.call("Input.dispatchKeyEvent", dict(event, type="keyUp"))
    record(0.7)
    after = board(pipe)
    samples.append(millis())
    record(1.4)
    settled = board(pipe)
    samples.append(millis())
    return {"key": key, "control": control, "before": before, "after": after,
            "settled": settled, "millis": samples}


TODO_TASK = "Review the repository"


def todo_state(pipe):
    frame = pipe.call("Page.getFrameTree")["frameTree"]["frame"]
    world = pipe.call("Page.createIsolatedWorld", {"frameId": frame["id"], "worldName": "observer"})
    # Read the live checkbox property in an isolated world. A checked attribute
    # in the source HTML need not agree with the state shown after a click.
    expression = """(() => {
        if (document.readyState !== 'complete') return null;
        const list = document.querySelector('#root ul.todo-list');
        if (!list) return null;
        const rows = list.querySelectorAll('li');
        if (!rows.length && list.textContent.includes('Nothing to do')) return {state:'empty'};
        if (rows.length !== 1) return null;
        const text = rows[0].querySelector('span.editable');
        const check = rows[0].querySelector('input[type=checkbox]');
        if (!text || !check || check.checked !== !!text.querySelector('s')) return null;
        return {state:check.checked ? 'complete' : 'added', text:text.textContent};
    })()"""
    result = pipe.call("Runtime.evaluate", {"contextId": world["executionContextId"],
                       "expression": expression, "returnByValue": True})
    return result["result"].get("value"), frame["loaderId"]


def click_selector(pipe, selector):
    doc = pipe.call("DOM.getDocument")["root"]["nodeId"]
    node = pipe.call("DOM.querySelector", {"nodeId": doc, "selector": selector})["nodeId"]
    box = pipe.call("DOM.getBoxModel", {"nodeId": node})["model"]["content"]
    pos = {"x": sum(box[::2]) / 4, "y": sum(box[1::2]) / 4, "button": "left", "clickCount": 1}
    for event in ("mousePressed", "mouseReleased"):
        pipe.call("Input.dispatchMouseEvent", dict(pos, type=event))


def observe_todo(pipe, record):
    for _ in range(25):
        state, loader = todo_state(pipe)
        if state == {"state": "empty"}:
            break
        time.sleep(0.1)
    else:
        raise ValueError("expected an empty to-do list")
    samples, states = [millis()], [state]

    def sample(expected, *, reloaded=False):
        state, current = todo_state(pipe)
        if state != expected or not current or (loader != current) != reloaded:
            raise ValueError("to-do state or document differs from the expected interaction")
        states.append(state)
        samples.append(millis())
        return current

    record(0.8)
    click_selector(pipe, 'form input[name=todo]')
    pipe.call("Input.insertText", {"text": TODO_TASK})
    record(0.5)
    sample({"state": "empty"})
    click_selector(pipe, 'form button')
    record(0.8)
    sample({"state": "added", "text": TODO_TASK})
    click_selector(pipe, '.todo-list input[type=checkbox]')
    record(0.8)
    completed = {"state": "complete", "text": TODO_TASK}
    sample(completed)
    pipe.call("Page.reload", {"ignoreCache": True})
    # A screenshot requested while Chrome is replacing the document can stall.
    # Wait for the new loader and restored UI before recording the final frames.
    for _ in range(40):
        frame = pipe.call("Page.getFrameTree")["frameTree"]["frame"]
        if frame["loaderId"] != loader:
            restored, current = todo_state(pipe)
            if current == frame["loaderId"] and restored == completed:
                break
        time.sleep(0.05)
    else:
        raise ValueError("completed task did not reload in a new document")
    record(1.0)
    new_loader = sample(completed, reloaded=True)
    return {"todo_states": states, "initial_loader": loader.lower(), "reloaded_loader": new_loader.lower(),
            "millis": samples}


def observe(pipe, attempt, commit, scenario):
    # This first response includes cold browser startup on a fresh runner.
    target = pipe.call("Target.createTarget", {"url": "about:blank"}, browser=True, timeout=20)["targetId"]
    pipe.session = pipe.call(
        "Target.attachToTarget", {"targetId": target, "flatten": True}, True
    )["sessionId"]
    pipe.call("Page.enable")
    pipe.call(
        "Emulation.setDeviceMetricsOverride",
        {"width": WIDTH, "height": HEIGHT, "deviceScaleFactor": 1, "mobile": False},
    )
    pipe.call("Page.navigate", {"url": "http://127.0.0.1:8000/index.html"})
    frame_times = []

    def record(seconds):
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            frame = pipe.call(
                "Page.captureScreenshot", {"format": "jpeg", "quality": 88}
            )
            data = base64.b64decode(frame["data"], validate=True)
            if len(data) > 500000 or len(frame_times) >= 100:
                raise ValueError("recording limit")
            (OUT / f"frame-{len(frame_times):03}.jpg").write_bytes(data)
            frame_times.append(time.monotonic())
            time.sleep(0.07)

    if scenario == "2048-arrow-v1":
        evidence = observe_move(pipe, record)
    elif scenario == "todo-persistence-v1":
        evidence = observe_todo(pipe, record)
    else:
        raise ValueError("unsupported observation scenario")
    manifest = []
    for i, t in enumerate(frame_times):
        delta = (frame_times[i + 1] - t) if i + 1 < len(frame_times) else 0.1
        manifest.extend([f"file 'frame-{i:03}.jpg'", f"duration {delta:.6f}"])
    manifest.append(f"file 'frame-{len(frame_times) - 1:03}.jpg'")
    (OUT / "frames.txt").write_text("\n".join(manifest) + "\n")
    subprocess.run(
        [
            "/usr/bin/ffmpeg",
            "-v",
            "error",
            "-nostdin",
            "-f",
            "concat",
            "-safe",
            "1",
            "-i",
            "frames.txt",
            "-t",
            "10",
            "-vf",
            "fps=24,format=yuv420p",
            "-c:v",
            "libx264",
            "-crf",
            "19",
            "-movflags",
            "+faststart",
            "move.mp4",
        ],
        cwd=OUT,
        check=True,
        timeout=15,
        env={"PATH": "/usr/bin:/bin", "HOME": str(OUT)},
    )
    media = (OUT / "move.mp4").read_bytes()
    if not 0 < len(media) < 5 << 20:
        raise ValueError("video size limit")
    report = {
        "attempt": attempt,
        "commit": commit,
        **evidence,
        "frames": len(frame_times),
        "width": WIDTH,
        "height": HEIGHT,
        "media_bytes": len(media),
        "media_sha256": hashlib.sha256(media).hexdigest(),
    }
    (OUT / "observation.json").write_text(json.dumps(report))
    return report


def main(attempt, commit, scenario):
    if not re.fullmatch("[0-9a-f]{32}", attempt) or not re.fullmatch(
        "[0-9a-f]{40}", commit
    ):
        raise ValueError("invalid binding")
    if os.readlink("/proc/self/ns/net") == os.environ["OUTER_NETNS"]:
        raise RuntimeError("renderer did not enter a new network namespace")
    # Some kernels create a disabled sit0 IPv6 tunnel in every new namespace.
    # Read flags using network-namespace-local ioctls, since sysfs can describe
    # the outer namespace. All external links must be down and without routes.
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as fd:
        for _, name in socket.if_nameindex():
            bits = fcntl.ioctl(fd, 0x8913, struct.pack("16sH14x", name.encode(), 0))
            if name != "lo" and struct.unpack("16sH14x", bits)[1] & 1:
                raise RuntimeError("renderer has an active external interface")
    routes4 = Path("/proc/net/route").read_text().splitlines()[1:]
    routes6 = Path("/proc/net/ipv6_route").read_text().splitlines()
    if any(line.split()[0] != "lo" for line in routes4) or any(
        line.split()[-1] != "lo" for line in routes6
    ):
        raise RuntimeError("renderer has an external route")
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as fd:
        req = struct.pack("16sH14x", b"lo", 0)
        flags = struct.unpack("16sH14x", fcntl.ioctl(fd, 0x8913, req))[1]
        fcntl.ioctl(fd, 0x8914, struct.pack("16sH14x", b"lo", flags | 1))
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    resource.setrlimit(resource.RLIMIT_FSIZE, (50 << 20, 50 << 20))
    OUT.mkdir(mode=0o700)
    PROFILE.mkdir(mode=0o700)
    os.chown(OUT, 65531, 65531)
    os.chown(PROFILE, 65534, 65534)
    env = {
        "PATH": "/usr/bin:/bin",
        "LANG": "C.UTF-8",
        "HOME": str(PROFILE),
        "TMPDIR": str(PROFILE),
    }
    static_server = subprocess.Popen(
        [
            "/usr/bin/python3",
            "-I",
            "-m",
            "http.server",
            "8000",
            "--bind",
            "127.0.0.1",
            "--directory",
            str(ROOT / "site"),
        ],
        user=65532,
        group=65532,
        extra_groups=[],
        env={"PATH": "/usr/bin:/bin"},
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    child_read, write = os.pipe()
    read, child_write = os.pipe()
    with (OUT / "browser.log").open("w") as logs:
        browser_process = subprocess.Popen(
            [
                "/usr/bin/python3",
                "-I",
                __file__,
                "--chrome",
                str(child_read),
                str(child_write),
            ],
            user=65534,
            group=65534,
            extra_groups=[],
            pass_fds=(child_read, child_write),
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=logs,
        )
    os.close(child_read)
    os.close(child_write)
    os.setgroups([])
    os.setgid(65531)
    os.setuid(65531)
    # The browser and static server have different UIDs and cannot write OUT.
    try:
        if static_server.poll() is not None or browser_process.poll() is not None:
            raise RuntimeError("static server or browser exited before capture")
        report = observe(Pipe(read, write), attempt, commit, scenario)
        print(json.dumps(report), flush=True)
    finally:
        os.close(write)
        os.close(read)


if __name__ == "__main__":
    if sys.argv[1] == "--chrome":
        chrome(int(sys.argv[2]), int(sys.argv[3]))
    else:
        trial = int(sys.argv[3])
        if trial not in range(1, 5):
            raise ValueError("invalid observation trial")
        OUT = ROOT / f"out-{trial}"
        PROFILE = Path(f"/tmp/gittok-browser-home-{trial}")
        main(sys.argv[1], sys.argv[2], sys.argv[4] if len(sys.argv) > 4 else "2048-arrow-v1")
