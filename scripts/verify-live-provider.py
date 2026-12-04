#!/usr/bin/env python3
"""Exercise a configured provider through the deployed control plane and a real Pi/L2 task."""
import argparse
import json
import os
from pathlib import Path
import secrets
import time
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import Request, urlopen


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--model", required=True)
    parser.add_argument("--url", default="http://127.0.0.1:8173")
    parser.add_argument("--token-file", type=Path, default=Path("/var/lib/sbox/admin-token"))
    args = parser.parse_args()
    if urlsplit(args.url).hostname not in {"127.0.0.1", "::1"}:
        parser.error("the live service must be reached through loopback")
    token = os.environ.get("SBOX_ADMIN_TOKEN") or args.token_file.read_text().strip()

    def api(path, body=None, method=None, raw=False):
        request = Request(args.url.rstrip("/") + "/api/v1/" + path,
                          data=None if body is None else json.dumps(body).encode(),
                          headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
                          method=method)
        with urlopen(request, timeout=30) as response:
            data = response.read()
            return data if raw else (json.loads(data) if data else None)

    if api("capabilities").get("model") != args.model:
        raise RuntimeError("the deployed model differs from the authorized model")
    marker = secrets.token_hex(12)
    cap = 30000
    task = api("tasks", {"name": "Live provider verification " + marker, "engine": "pi", "network": "offline",
                         "token_limit": cap, "nodes": [{"name": "worker", "level": "L2"}]})
    route = "tasks/" + task["id"]
    print("Task", task["id"], "model", args.model, "token limit", cap, flush=True)
    try:
        command = "sbx exec worker -- sh -c 'printf %s " + marker + " > out/qualification.txt'"
        api(route + "/prompt", {"text": "Run this exact command once with the bash tool: " + command +
                                ". After it succeeds reply with just " + marker + "."})
        cursor = 0
        receipts = []
        reply_seen = False
        deadline = time.monotonic() + 120
        while time.monotonic() < deadline:
            page = api(route + "/events?since_seq=" + str(cursor))
            for event in page:
                cursor = event["seq"]
                data = event["data"]
                if event["kind"] != "agent.raw" or data.get("type") != "message_end":
                    continue
                message = data.get("message", {})
                if message.get("role") != "assistant":
                    continue
                if message.get("model") != args.model or message.get("stopReason") == "error":
                    raise RuntimeError("unexpected model or unsuccessful provider response")
                usage = message["usage"]
                receipts.append([usage.get(k, 0) for k in ("input", "output", "cacheRead", "cacheWrite")])
                reply_seen |= any(marker in part.get("text", "") for part in message.get("content", []))
            task = api(route)
            if task["state"] in {"PAUSED", "FAILED"}:
                raise RuntimeError("the active turn reached " + task["state"])
            if task["state"] == "IDLE" and not page and reply_seen:
                break
            time.sleep(.15)
        else:
            raise TimeoutError("live Pi turn did not complete")
        used = task["used_tokens"]
        if used <= 0 or used != sum(map(sum, receipts)) or task.get("estimated_tokens") or task.get("reserved_tokens"):
            raise RuntimeError("provider receipt totals and committed task tokens differ")
        if api(route + "/artifacts/out/qualification.txt", raw=True) != marker.encode():
            raise RuntimeError("the guest artifact differs from the requested bytes")
        points = api(route + "/snapshots")
        if len(points) != 1 or not points[0].get("session_node_id"):
            raise RuntimeError("the completed turn has no unique native Pi checkpoint")
        api(route, {"token_limit": used}, "PATCH")
        try:
            api(route + "/prompt", {"text": "Reply OK."})
        except HTTPError as error:
            if error.code != 429:
                raise
        else:
            raise RuntimeError("the exhausted token cap admitted a new turn")
        task = api(route)
        if task["state"] != "PAUSED" or task["used_tokens"] != used:
            raise RuntimeError("the exhausted task changed its ledger or remained runnable")
        api(route, {"token_limit": cap, "resume": True}, "PATCH")
        if api(route)["state"] != "IDLE":
            raise RuntimeError("replenishing the tested limit did not resume the task")
        print("Provider input/output/cache-read/cache-write per response", receipts, "confirmed total", used)
        print("Native checkpoint", points[0]["id"], "leaf", points[0]["session_node_id"])
    finally:
        if api(route)["state"] in {"RUNNING", "INTERRUPTING"}:
            api(route + "/interrupt", {})
        api(route + "/release", {})
    if any(node["state"] != "STOPPED" for node in api(route)["nodes"]):
        raise RuntimeError("qualification left an active compute node")
    print("PASS real model, guest artifact, checkpoint, token-only limit, replenishment and release")


if __name__ == "__main__":
    main()
