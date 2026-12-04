#!/usr/bin/env python3
"""Run the built daemon and inspect the actual embedded service and MCP client."""
import argparse
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import tempfile
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--api-only", action="store_true", help="measure the running daemon and MCP without a browser")
args = parser.parse_args()
token = secrets.token_hex(24)
env = {**os.environ, "SBOX_ADMIN_TOKEN": token}
# No billable model is necessary for the cold control-plane checks.
for key in ("SBOX_MODEL_KEY","SBOX_MODEL","SBOX_MODEL_TARIFFS","SBOX_MODEL_ORIGIN"):
    env.pop(key,None)
env.pop("CREDENTIALS_DIRECTORY", None)
with tempfile.TemporaryDirectory() as folder:
    data = Path(folder) / "state"
    env["SBOX_RUNTIME_STATE"] = str(Path(folder) / "runtime")
    if not args.api_only:
        # Exercise the real capability checks with a deterministic missing runtime.
        env.update(SBOX_CRUN=str(Path(folder) / "missing-crun"), SBOX_NETWORK_ENABLED="0")
    p = subprocess.Popen([ROOT / "bin/sboxd", "-data", data, "-listen", "127.0.0.1:0"],
                         stderr=subprocess.PIPE, text=True, env=env)
    try:
        line = p.stderr.readline()
        found = re.search(r"workbench (http://127\.0\.0\.1:\d+)", line)
        if not found:
            raise RuntimeError("daemon failed to start: " + line)
        base = found.group(1)
        status = Path(f"/proc/{p.pid}/status").read_text()
        rss = int(re.search(r"VmRSS:\s+(\d+) kB", status)[1]) * 1024
        assert rss <= 40_000_000, rss
        print(f"PASS unloaded sboxd RSS={rss} bytes", flush=True)
        request = urllib.request.Request(base + "/api/v1/tasks", headers={"Authorization": "Bearer " + token})
        samples = []
        for _ in range(100):
            start = time.perf_counter_ns()
            with urllib.request.urlopen(request, timeout=3) as res:
                listed=json.load(res)
                assert [(v["id"],v["role"],v["nodes"]) for v in listed]==[("master","master",[])]
            samples.append((time.perf_counter_ns() - start) / 1e6)
        print(f"MEASURE unloaded task-list API P99={sorted(samples)[98]:.3f} ms (100 calls)", flush=True)
        frames = [
            {"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}},
            {"jsonrpc":"2.0","id":2,"method":"tools/list"},
            {"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"task_create","arguments":{"name":"mcp-smoke"}}},
        ]
        result = subprocess.run([ROOT / "bin/sbox-mcp"], env={**env, "SBOX_URL": base},
            input="".join(json.dumps(x) + "\n" for x in frames), text=True, capture_output=True, timeout=10, check=True)
        messages = [json.loads(line)["result"] for line in result.stdout.splitlines()]
        assert {"task_patch", "task_resume", "snapshot_list", "snapshot_create", "snapshot_restore", "task_prompt", "task_interrupt", "task_steer", "task_create", "task_status", "artifact_read","task_events","task_board","task_report","deliverable_list","deliverable_read","task_delete","model_list"} == {v["name"] for v in messages[1]["tools"]} and not messages[2]["isError"]
        actual = json.loads(messages[2]["content"][0]["text"])
        assert actual["name"] == "mcp-smoke" and actual["network"] == "offline"
        print("PASS eighteen-tool MCP discovery and task creation via running daemon", flush=True)
        if not args.api_only:
            sessions = data / "tasks" / actual["id"] / "agent-sessions"
            sessions.mkdir(parents=True, exist_ok=True)
            with (sessions / "fixture.jsonl").open("w") as output:
                for index in range(129):
                    row = {"id": f"native-{index}", "parentId": f"native-{index-1}" if index else None,
                           "type": "message", "message": {"role": "user", "content": f"Browser entry {index}"}}
                    output.write(json.dumps(row) + "\n")
            subprocess.run(["node", "web/scripts/daemon-smoke.mjs"], cwd=ROOT,
                env={**env, "SBOX_URL":base, "SBOX_TOKEN":token, "SBOX_TIMELINE_FIXTURE":"mcp-smoke"}, check=True, timeout=90)
    finally:
        p.terminate()
        try:
            p.wait(20)
        except subprocess.TimeoutExpired:
            p.kill()
            p.wait()
            raise
