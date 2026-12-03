#!/usr/bin/env python3
"""Run real control, Pi RPC, proxy, and isolated guest components against a local model fixture."""
import importlib.util
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import sys
sys.dont_write_bytecode = True

repo = Path(__file__).resolve().parents[1]
pi = os.environ.get("SBOX_PI_BIN") or shutil.which("pi")
if not pi:
    print("UNAVAILABLE cloud cascade test requires Pi RPC")
    raise SystemExit(2)
spec = importlib.util.spec_from_file_location("guest_verify", repo / "cmd/sbox-guest/testdata/verify.py")
fixture = importlib.util.module_from_spec(spec)
spec.loader.exec_module(fixture)
with tempfile.TemporaryDirectory(prefix="sbox-chain-") as folder:
    stage = Path(folder)
    test = stage / "chain.test"
    subprocess.run(["go","test","-tags","sbox_cloud","-c","-o",test,"./internal/control"],cwd=repo,check=True)
    with fixture.guest_fixture(stage / "guest-root", force_channel=True) as (gate, _):
        subprocess.run([test,"-test.v","-test.run","^TestCloudCascade$","-test.timeout","120s"],
                       cwd=repo,env={**os.environ,"SBOX_CLOUD_GATE":str(gate.fileno()),
                                     "SBOX_CLOUD_ROOT":str(stage / "guest-root"),"SBOX_PI_BIN":pi},
                       pass_fds=(gate.fileno(),),check=True)
