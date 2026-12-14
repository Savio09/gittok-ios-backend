"""Small Azure clients for this fixed student experiment. No credentials are persisted here."""

import datetime as dt
import json
import os
import subprocess
import tempfile
import urllib.error
import urllib.request
import uuid

from workflow import DATA_VERSION, GROUP, REGION, RESOURCE_GROUP


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def az(*args):
    return subprocess.check_output(["az", *args], text=True).strip()


def now():
    return dt.datetime.now(dt.timezone.utc)


def request(token, method, url, data=None, timeout=12):
    payload = None if data is None else json.dumps(data).encode()
    req = urllib.request.Request(
        url,
        data=payload,
        method=method,
        headers={
            "Authorization": "Bearer " + token,
            "Content-Type": "application/json",
        },
    )
    try:
        response = urllib.request.build_opener(NoRedirect).open(req, timeout=timeout)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        raw = response.read(512 * 1024 + 1)
        if len(raw) > 512 * 1024:
            raise ValueError("response too large")
        try:
            body = json.loads(raw) if raw else {}
        except ValueError:
            body = {}
        return response.status, body


class Azure:
    def __init__(self, attempt):
        self.sub = str(
            uuid.UUID(
                az(
                    "account",
                    "show",
                    "--subscription",
                    "Azure for Students",
                    "--query",
                    "id",
                    "-o",
                    "tsv",
                )
            )
        )
        self.attempt = attempt
        self.arm_token = None
        self.data_token = self.token("https://dynamicsessions.io")
        self.rg = f"/subscriptions/{self.sub}/resourceGroups/{RESOURCE_GROUP}"
        self.group = self.rg + "/providers/Microsoft.App/sandboxGroups/" + GROUP
        self.base = f"https://management.{REGION}.azuredevcompute.io{self.rg}/sandboxGroups/{GROUP}/"
        self.flow = (
            self.rg + "/providers/Microsoft.Logic/workflows/sav53-clean-" + attempt[:16]
        )
        role_id = uuid.uuid5(uuid.NAMESPACE_URL, self.flow + "/role")
        assignment_id = uuid.uuid5(uuid.NAMESPACE_URL, self.flow + "/assignment")
        self.role = f"/subscriptions/{self.sub}/providers/Microsoft.Authorization/roleDefinitions/{role_id}"
        self.assignment = (
            self.group
            + f"/providers/Microsoft.Authorization/roleAssignments/{assignment_id}"
        )

    def token(self, resource):
        return az(
            "account",
            "get-access-token",
            "--subscription",
            self.sub,
            "--resource",
            resource,
            "--query",
            "accessToken",
            "-o",
            "tsv",
        )

    def arm(self, method, path, data=None, accept=(200, 201, 202, 204)):
        if self.arm_token is None:
            self.arm_token = self.token("https://management.azure.com/")
        version = "2022-04-01" if "/Microsoft.Authorization/" in path else "2016-06-01"
        status, body = request(
            self.arm_token,
            method,
            "https://management.azure.com" + path + "?api-version=" + version,
            data,
        )
        if status not in accept:
            info = body.get("error", {})
            raise RuntimeError(
                f"{method} {path.rsplit('/', 1)[-1]} returned {status}: {info.get('code')} {str(info.get('message', ''))[:400]}"
            )
        return status, body

    def data(self, method, path, body=None, timeout=12):
        return request(
            self.data_token,
            method,
            self.base + path + "?api-version=" + DATA_VERSION,
            body,
            timeout=timeout,
        )

    def empty(self):
        for resource in ("sandboxes", "snapshots", "volumes"):
            status, body = self.data("GET", resource)
            if status != 200 or body.get("value") != [] or body.get("nextLink"):
                raise RuntimeError(f"{resource} inventory is nonempty or unverified")


def write_once(path, value):
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, encoding="utf8") as out:
        json.dump(value, out, indent=2)
        out.write("\n")
        out.flush()
        os.fsync(out.fileno())
        os.link(out.name, path)
    fd = os.open(path.parent, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
