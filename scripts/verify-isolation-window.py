#!/usr/bin/env python3
"""Observe a bounded target-limit exercise on a provisioned host without generating load."""
import os
import time
from pathlib import Path

keys = ("SBOX_OBSERVE_TARGET", "SBOX_OBSERVE_AGENT", "SBOX_OBSERVE_CONTROL")
if not all(os.environ.get(k) for k in keys):
    print("UNAVAILABLE need target, Agent Box and daemon cgroup paths for a limit-event window")
    raise SystemExit(2)
target, agent, daemon = [Path(os.environ[k]) for k in keys]

def counters(path):
    return {k:int(v) for k,v in (l.split() for l in path.read_text().splitlines())}

def processes(group):
    return set((group / "cgroup.procs").read_text().split())

def domain(group):
    return int((group / "memory.current").read_text()), counters(group / "cpu.stat")["usage_usec"]

def limit_events():
    oom = counters(target / "memory.events")
    pids = counters(target / "pids.events")
    return oom.get("oom_kill",0), pids.get("max",0)

groups = [agent, daemon]
identities = [processes(g) for g in groups]
if any(not item for item in identities):
    raise RuntimeError("missing live control processes")
initial = [domain(g) for g in groups]
memory_types = ("anon", "file", "kernel")
start = time.monotonic()
time.sleep(2)
baseline = [domain(g) for g in groups]
baseline_types = [counters(g / "memory.stat") for g in groups]
seconds = time.monotonic() - start
base_cpu = [(new[1]-old[1])/seconds/10000 for old,new in zip(initial,baseline)]
events = limit_events()
print("MEASURE observing the target resource-limit window for 10 s",flush=True)
start = time.monotonic()
peak = [0.,0.]
for _ in range(40):
    time.sleep(.25)
    for i,g in enumerate(groups):
        ram,_ = domain(g)
        peak[i] = max(peak[i],abs(ram-baseline[i][0])*100/max(1,baseline[i][0]))
        if not identities[i].issubset(processes(g)):
            raise RuntimeError("control or agent process exited")
elapsed = time.monotonic()-start
cpu_change = [abs((domain(g)[1]-baseline[i][1])/elapsed/10000-base_cpu[i]) for i,g in enumerate(groups)]
latest = limit_events()
print(f"MEASURE OOM-kill/PID-limit counters {events} -> {latest}; peak RAM changes (%) {peak}; CPU changes (percentage points) {cpu_change}")
for name, group, initial_types, (initial_bytes, _) in zip(("agent","control"), groups, baseline_types, baseline):
    final_types = counters(group / "memory.stat")
    changes = {k: final_types[k] - initial_types[k] for k in memory_types}
    print(f"MEASURE {name} baseline={initial_bytes} bytes, window memory.stat deltas={changes}")
required_event = os.environ.get("SBOX_OBSERVE_EVENT")
observed = latest[0] > events[0] if required_event == "oom_kill" else latest != events
if not observed:
    print("UNAVAILABLE no target limit event during observation")
    raise SystemExit(2)
raise SystemExit(0 if max(peak+cpu_change)<2 else 1)
