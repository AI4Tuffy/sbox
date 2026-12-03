#!/usr/bin/env python3
"""Measure the API against an existing dedicated-host workload."""
import math
import os
from pathlib import Path
import time
import urllib.request

keys = ("SBOX_LOAD_NETNS", "SBOX_LOAD_IFACE", "SBOX_LOAD_CGROUP", "SBOX_URL", "SBOX_ADMIN_TOKEN")
if any(not os.environ.get(key) for key in keys):
    print("UNAVAILABLE loaded API needs a running task, compute cgroup and 500k PPS lab workload")
    raise SystemExit(2)
import subprocess
import json
namespace, device, cgroup, base, token = [os.environ[key] for key in keys]
def counts():
    raw = subprocess.check_output(["ip", "-n", namespace, "-j", "-s", "link", "show", "dev", device])
    link = json.loads(raw)[0]
    stats = link["stats64"] if "stats64" in link else link["stats"]
    fields = (Path(cgroup) / "cpu.stat").read_text().split()
    return int(fields[fields.index("usage_usec") + 1]), stats["rx"]["packets"]
quota, period = (Path(cgroup) / "cpu.max").read_text().split()
if quota == "max":
    print("UNAVAILABLE select a compute cgroup with an explicit CPU quota")
    raise SystemExit(2)
url = urllib.request.Request(base.rstrip("/") + "/api/v1/tasks", headers={"Authorization": "Bearer " + token})
initial_cpu, initial_packets = counts()
start = time.monotonic()
samples = []
while time.monotonic() - start < 10:
    begin = time.monotonic_ns()
    with urllib.request.urlopen(url, timeout=5) as resp:
        resp.read()
    samples.append((time.monotonic_ns() - begin) / 1e6)
    time.sleep(0.01)
final_cpu, final_packets = counts()
elapsed = time.monotonic() - start
pps = (final_packets - initial_packets) / elapsed
busy = (final_cpu - initial_cpu) / (elapsed * 1e6 * int(quota) / int(period))
p99 = sorted(samples)[math.ceil(len(samples)*.99)-1]
print(f"MEASURE {len(samples)} API calls, P99={p99:.3f} ms, RX={pps:.0f} PPS, CPU/quota={busy:.3f}")
if pps < 500000 or busy < .995:
    print("UNAVAILABLE prescribed traffic or compute load did not occur")
    raise SystemExit(2)
raise SystemExit(0 if p99 <= 15 else 1)
