#!/usr/bin/env python3
"""Exercise a real Pi executable via its documented stdio protocol."""
import json
import os
from pathlib import Path
import select
import shutil
import subprocess
import tempfile
import time

pi = os.environ.get("SBOX_PI_BIN") or shutil.which("pi")
if not pi:
    print("UNAVAILABLE Pi RPC executable")
    raise SystemExit(2)
with tempfile.TemporaryDirectory() as root:
    env = {"HOME": root, "PATH": os.environ["PATH"], "PI_CODING_AGENT_DIR": root + "/config"}
    version = subprocess.check_output([pi, "--version"], env=env, text=True, stderr=subprocess.STDOUT).strip()
    proc = subprocess.Popen([pi, "--mode", "rpc", "--continue", "--no-tools", "--no-skills",
                             "--no-extensions", "--session-dir", root + "/sessions"],
                            cwd=root, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, bufsize=0)
    try:
        counter = iter(range(32))
        def rpc(op, **fields):
            marker = str(next(counter))
            proc.stdin.write(json.dumps({"id": marker, "type": op, **fields}).encode() + b"\n")
            deadline = time.monotonic() + 10
            while select.select([proc.stdout], [], [], max(0, deadline - time.monotonic()))[0]:
                line = proc.stdout.readline()
                if not line:
                    raise RuntimeError("Pi exited before RPC acknowledgement")
                result = json.loads(line)
                if result.get("id") == marker:
                    assert result.get("success"), result
                    return result.get("data") or {}
            raise TimeoutError(op)
        for op in ["get_state", "get_fork_messages", "abort", "abort_bash"]:
            result = rpc(op)
            if op == "get_state":
                assert str(Path(root) / "sessions") in result["sessionFile"]
            print(f"PASS Pi {version} {op}")

        sessions = Path(root) / "sessions"
        archived = sessions / "restored.jsonl"
        stamp = "2025-01-01T00:00:00.000Z"
        rows = [
            {"type": "session", "version": 3, "id": "57b20ae7-93dc-4d07-bdcc-93bd789a9a13", "timestamp": stamp, "cwd": root},
            {"type": "message", "id": "aa11aa11", "parentId": None, "timestamp": stamp, "message": {"role": "user", "content": "first", "timestamp": 1}},
            {"type": "message", "id": "bb22bb22", "parentId": "aa11aa11", "timestamp": stamp, "message": {"role": "assistant", "content": [{"type": "text", "text": "saved"}], "timestamp": 2, "api": "anthropic-messages", "provider": "anthropic", "model": "fixture", "usage": {"input": 0, "output": 0, "totalTokens": 0}, "stopReason": "stop"}},
            {"type": "message", "id": "cc33cc33", "parentId": "bb22bb22", "timestamp": stamp, "message": {"role": "user", "content": "second", "timestamp": 3}},
        ]
        archived.write_text("".join(json.dumps(row) + "\n" for row in rows))
        assert not rpc("switch_session", sessionPath=str(archived))["cancelled"]
        assert rpc("get_messages")["messages"][-1]["content"] == "second"
        assert not rpc("clone")["cancelled"]
        clone = rpc("get_state")
        assert clone["sessionId"] != rows[0]["id"] and Path(clone["sessionFile"]) != archived
        assert rpc("get_messages")["messages"][-1]["content"] == "second"
        fork = rpc("fork", entryId="cc33cc33")
        assert not fork["cancelled"] and fork["text"] == "second"
        assert rpc("get_messages")["messages"][-1]["content"][0]["text"] == "saved"
        print(f"PASS Pi {version} restored JSONL, independent clone, fork and parent conversation")
    finally:
        proc.terminate()
        try:
            proc.wait(3)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
