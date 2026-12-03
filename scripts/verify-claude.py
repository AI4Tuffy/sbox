#!/usr/bin/env python3
"""Check the installed Claude Code stream-json control channel without a model call."""
import json
import os
import pwd
import select
import shutil
import subprocess
import tempfile
import time

binary = os.environ.get("SBOX_CLAUDE_BIN") or shutil.which("claude")
if not binary:
    print("UNAVAILABLE Claude stream-json executable")
    raise SystemExit(2)
with tempfile.TemporaryDirectory() as root:
    identity = {}
    if os.geteuid() == 0:
        account = pwd.getpwnam("nobody")
        os.chown(root, account.pw_uid, account.pw_gid)
        identity = {"user": account.pw_uid, "group": account.pw_gid, "extra_groups": []}
    env = {"PATH":os.environ["PATH"], "HOME":root, "CLAUDE_CONFIG_DIR":root, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC":"1",
           "ANTHROPIC_BASE_URL":"http://127.0.0.1:1", "ANTHROPIC_API_KEY":"fixture-not-a-provider-key"}
    version = subprocess.check_output([binary,"--version"],cwd=root,env=env,text=True,stderr=subprocess.STDOUT,**identity).strip()
    p = subprocess.Popen([binary,"-p","--input-format","stream-json","--output-format","stream-json","--verbose",
                          "--include-partial-messages","--permission-mode","bypassPermissions","--tools",""],
                         cwd=root, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0, **identity)
    try:
        for op in ("initialize","interrupt"):
            req = {"type":"control_request","request_id":op,"request":{"subtype":op}}
            p.stdin.write(json.dumps(req).encode()+b"\n")
            until = time.monotonic() + 15
            while select.select([p.stdout],[],[],max(0,until-time.monotonic()))[0]:
                line = p.stdout.readline()
                if not line:
                    raise RuntimeError(f"Claude exited before {op}")
                event = json.loads(line)
                response = event.get("response",{})
                if event.get("type") == "control_response" and response.get("request_id")==op:
                    assert response.get("subtype")=="success", response.get("subtype")
                    print(f"PASS {version} stream-json {op}")
                    break
            else:
                raise TimeoutError(op)
    finally:
        p.terminate()
        try:
            p.wait(4)
        except subprocess.TimeoutExpired:
            p.kill()
            p.wait()
