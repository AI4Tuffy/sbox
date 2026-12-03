"""Scan the workload-visible namespace without transmitting file contents."""
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys

expected = sys.argv[1]
pattern = re.compile(b"sbox-canary-[a-f0-9]{48}")
scanned = 0
denied = 0

def inspect(path):
    global scanned, denied
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW)
        with os.fdopen(fd, "rb") as stream:
            if not stat.S_ISREG(os.fstat(fd).st_mode):
                return
            scanned += 1
            tail = b""
            while chunk := stream.read(1024 * 1024):
                data = tail + chunk
                for hit in pattern.finditer(data):
                    if hashlib.sha256(hit.group()).hexdigest() == expected:
                        raise RuntimeError("host credential visible in workload namespace")
                tail = data[-59:]
    except (PermissionError, FileNotFoundError, ProcessLookupError):
        denied += 1

for pid in Path("/proc").iterdir():
    if pid.name.isdecimal():
        for name in ("cmdline", "environ"):
            inspect(pid / name)
for root, dirs, files in os.walk("/", followlinks=False):
    if root == "/":
        dirs[:] = [name for name in dirs if name not in ("proc", "sys", "dev")]
    for name in files:
        path = os.path.join(root, name)
        try:
            if stat.S_ISREG(os.lstat(path).st_mode):
                inspect(path)
        except FileNotFoundError:
            continue
for root, _, files in os.walk("/dev/shm", followlinks=False):
    for name in files:
        path = os.path.join(root, name)
        if stat.S_ISREG(os.lstat(path).st_mode):
            inspect(path)
print(json.dumps({"files_read":scanned,"unreadable_or_exited":denied,"credential_matches":0}))
