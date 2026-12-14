"""Build a single-use, managed-identity cleanup workflow for the SAV-53 group."""

import re

REGION = "northcentralus"
RESOURCE_GROUP = "rg-gittok-sav53"
GROUP = "gittok-sav53"
DATA_VERSION = "2026-09-01-preview"
TIMER_SECONDS = 115  # Allow five seconds for deletion and its independent readback.
READ = "Microsoft.App/sandboxGroups/sandboxes/read"
DELETE = "Microsoft.App/sandboxGroups/sandboxes/delete"


def after(name):
    return {name: ["Succeeded"]}


def http(method, uri, previous=None):
    return {
        "type": "Http",
        "inputs": {
            "method": method,
            "uri": uri,
            "retryPolicy": {"type": "none"},
            "authentication": {
                "type": "ManagedServiceIdentity",
                "audience": "https://dynamicsessions.io",
            },
        },
        "runAfter": after(previous) if previous else {},
        "operationOptions": "DisableAsyncPattern",
    }


def fail(reason):
    return {
        "type": "Terminate",
        "inputs": {
            "runStatus": "Failed",
            "runError": {"code": reason, "message": reason},
        },
    }


def workflow(subscription, attempt, purpose="independent-expiry"):
    if not re.fullmatch(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", subscription):
        raise ValueError("invalid subscription")
    if not re.fullmatch(r"[0-9a-f]{32}", attempt) or purpose not in {
        "independent-expiry",
        "static-web-capture",
    }:
        raise ValueError("invalid attempt binding")
    base = (
        f"https://management.{REGION}.azuredevcompute.io/subscriptions/{subscription}"
        f"/resourceGroups/{RESOURCE_GROUP}/sandboxGroups/{GROUP}/sandboxes"
    )
    query = "?api-version=" + DATA_VERSION
    labels = {
        "project": "gittok",
        "experiment": "sav53",
        "purpose": purpose,
        "attempt": attempt,
    }

    def owned(obj):
        return [f"equals({obj}?['labels']?['{k}'],'{v}')" for k, v in labels.items()]

    match = "first(variables('matches'))"
    target = base + "/@{encodeUriComponent(" + match + "?['id'])}" + query
    active = "body('Read_target')"
    checks = owned(active) + [
        f"equals({active}?['id'],{match}?['id'])",
        f"equals({active}?['createdAt'],{match}?['createdAt'])",
    ]
    delete = {
        "type": "If",
        "expression": "@and(" + ",".join(checks) + ")",
        "actions": {"Delete_exact": http("DELETE", target)},
        "else": {"actions": {"Wrong_owner": fail("OwnershipChanged")}},
        "runAfter": after("Read_target"),
    }
    wait = {
        "type": "Wait",
        "inputs": {
            "until": {
                "timestamp": f"@addSeconds({match}?['createdAt'],{TIMER_SECONDS})"
            }
        },
    }
    discover = {
        "type": "Until",
        "expression": "@greater(length(variables('matches')),0)",
        "limit": {"count": 24, "timeout": "PT3M"},
        "runAfter": after("Ready"),
        "actions": {
            "Pause": {
                "type": "Wait",
                "inputs": {"interval": {"count": 5, "unit": "Second"}},
            },
            "List": http("GET", base + query, "Pause"),
            "Filter": {
                "type": "Query",
                "inputs": {
                    "from": "@body('List')['value']",
                    "where": "@and("
                    + ",".join(owned("item()") + ["empty(body('List')?['nextLink'])"])
                    + ")",
                },
                "runAfter": after("List"),
            },
            "Save": {
                "type": "SetVariable",
                "inputs": {"name": "matches", "value": "@body('Filter')"},
                "runAfter": after("Filter"),
            },
        },
    }
    actions = {
        "Init": {
            "type": "InitializeVariable",
            "inputs": {
                "variables": [{"name": "matches", "type": "Array", "value": []}]
            },
        },
        "Ready": http("GET", base + query, "Init"),
        "Discover": discover,
        "Unique": {
            "type": "If",
            "expression": "@equals(length(variables('matches')),1)",
            "actions": {
                "Deadline": wait,
                "Read_target": http("GET", target, "Deadline"),
                "Check_owner": delete,
            },
            "else": {"actions": {"Ambiguous": fail("NoUniqueTarget")}},
            "runAfter": after("Discover"),
        },
    }
    return {
        "location": REGION,
        "identity": {"type": "SystemAssigned"},
        "tags": {"project": "gittok", "attempt": attempt},
        "properties": {
            "state": "Enabled",
            "accessControl": {"triggers": {"allowedCallerIpAddresses": []}},
            "definition": {
                "$schema": "https://schema.management.azure.com/providers/Microsoft.Logic/schemas/2016-06-01/workflowdefinition.json#",
                "contentVersion": "1.0.0.0",
                "triggers": {"manual": {"type": "Request", "kind": "Http"}},
                "actions": actions,
            },
        },
    }
