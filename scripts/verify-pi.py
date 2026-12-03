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
        for index, op in enumerate(["get_state", "get_fork_messages", "abort", "abort_bash"]):
            marker = str(index)
            proc.stdin.write(json.dumps({"id": marker, "type": op}).encode() + b"\n")
            deadline = time.monotonic() + 10
            while select.select([proc.stdout], [], [], max(0, deadline - time.monotonic()))[0]:
                line = proc.stdout.readline()
                if not line:
                    raise RuntimeError("Pi exited before RPC acknowledgement")
                result = json.loads(line)
                if result.get("id") != marker:
                    continue
                assert result.get("success"), result
                if op == "get_state":
                    assert str(Path(root) / "sessions") in result["data"]["sessionFile"]
                print(f"PASS Pi {version} {op}")
                break
            else:
                raise TimeoutError(op)
    finally:
        proc.terminate()
        try:
            proc.wait(3)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
