"""Provision and remove only the one-shot cleanup worker and its two scoped grants."""

import argparse
import json
import re
import time
from pathlib import Path

from azure import Azure
from workflow import DELETE, READ, workflow


def provision(client):
    role = {
        "properties": {
            "roleName": "GitTok sandbox cleanup " + client.attempt,
            "description": "Read and delete sandbox instances for the GitTok cleanup experiment.",
            "type": "CustomRole",
            "assignableScopes": [client.rg],
            "permissions": [
                {
                    "actions": [],
                    "notActions": [],
                    "dataActions": [READ, DELETE],
                    "notDataActions": [],
                }
            ],
        }
    }
    status, old = client.arm("GET", client.flow, accept=(200, 404))
    if status == 200 and old.get("tags", {}).get("attempt") != client.attempt:
        raise RuntimeError("workflow ownership mismatch")
    _, deployed = client.arm("PUT", client.flow, workflow(client.sub, client.attempt))
    principal = deployed.get("identity", {}).get("principalId")
    if not principal:
        _, current = client.arm("GET", client.flow)
        principal = current["identity"]["principalId"]
    _, definition = client.arm("PUT", client.role, role)
    perms = definition["properties"]["permissions"]
    if (
        len(perms) != 1
        or set(perms[0]["dataActions"]) != {READ, DELETE}
        or perms[0].get("actions")
    ):
        raise RuntimeError("deployed permissions mismatch")
    assignment = {
        "properties": {
            "roleDefinitionId": definition["id"],
            "principalId": principal,
            "principalType": "ServicePrincipal",
        }
    }
    client.arm("PUT", client.assignment, assignment)
    print(
        "Consumption workflow and group-scoped sandbox read/delete assignment ready.",
        flush=True,
    )


def remove(client):
    status, w = client.arm("GET", client.flow, accept=(200, 404))
    if status == 200 and w.get("tags", {}).get("attempt") != client.attempt:
        raise RuntimeError("workflow ownership mismatch")
    status, a = client.arm("GET", client.assignment, accept=(200, 404))
    if status == 200:
        props = a["properties"]
        if (
            props["roleDefinitionId"].lower() != client.role.lower()
            or props["scope"].lower() != client.group.lower()
        ):
            raise RuntimeError("unexpected role assignment")
        client.arm("DELETE", client.assignment)
    status, r = client.arm("GET", client.role, accept=(200, 404))
    if status == 200:
        if r["properties"]["roleName"] != "GitTok sandbox cleanup " + client.attempt:
            raise RuntimeError("unexpected role definition")
        client.arm("DELETE", client.role)
    if w.get("id"):
        client.arm("DELETE", client.flow)
    for path in (client.assignment, client.role, client.flow):
        for _ in range(15):
            status, _ = client.arm("GET", path, accept=(200, 404))
            if status == 404:
                break
            time.sleep(2)
        else:
            raise RuntimeError("temporary Azure resource still present")
    print("Verified workflow, assignment and custom role removed.", flush=True)


def load(state):
    attempt = json.loads((Path(state) / "reservation.json").read_text())["attempt"]
    if not re.fullmatch("[0-9a-f]{32}", attempt):
        raise ValueError("invalid reservation")
    return Azure(attempt)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("action", choices=["provision", "remove"])
    parser.add_argument("state")
    args = parser.parse_args()
    client = load(args.state)
    if args.action == "provision":
        provision(client)
    else:
        remove(client)
