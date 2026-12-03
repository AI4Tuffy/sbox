#!/usr/bin/env python3
"""Observe a bounded target-limit exercise on a provisioned host without generating load."""
import argparse
import os
import time
from pathlib import Path

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--reference", action="store_true", help="record a paired window without triggering a target limit")
args = parser.parse_args()

keys = ("SBOX_OBSERVE_TARGET", "SBOX_OBSERVE_AGENT", "SBOX_OBSERVE_CONTROL")
if not all(os.environ.get(k) for k in keys):
    print("UNAVAILABLE need target, Agent Box and daemon cgroup paths for a limit-event window")
    raise SystemExit(2)
target, agent, daemon = [Path(os.environ[k]) for k in keys]

def counters(path):
    return {k:int(v) for k,v in (l.split() for l in path.read_text().splitlines())}

def processes(group):
    return set((group / "cgroup.procs").read_text().split())

def process_rss(pids):
    fields = {"Name", "VmRSS", "RssAnon", "RssFile"}
    result = {}
    for pid in sorted(pids):
        raw = Path(f"/proc/{pid}/status").read_text()
        values = {}
        for line in raw.splitlines():
            name, _, value = line.partition(":")
            if name in fields:
                values[name] = value.strip()
        result[pid] = values
    return result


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
memory_types = ("anon", "file", "kernel", "sock", "slab_reclaimable", "slab_unreclaimable", "pagetables", "percpu")
start = time.monotonic()
time.sleep(2)
baseline = [domain(g) for g in groups]
baseline_types = [counters(g / "memory.stat") for g in groups]
baseline_rss = [process_rss(pids) for pids in identities]
seconds = time.monotonic() - start
base_cpu = [(new[1]-old[1])/seconds/10000 for old,new in zip(initial,baseline)]
events = limit_events()
window = "reference window without an induced limit" if args.reference else "target resource-limit window"
print(f"MEASURE observing the {window} for 10 s", flush=True)
start = time.monotonic()
peak = [0., 0.]
peak_current_delta = [0, 0]
peak_types = baseline_types.copy()
for _ in range(40):
    time.sleep(.25)
    for i,g in enumerate(groups):
        ram,_ = domain(g)
        delta = ram-baseline[i][0]
        change = abs(delta)*100/max(1,baseline[i][0])
        if change > peak[i]:
            peak[i] = change
            peak_current_delta[i] = delta
            peak_types[i] = counters(g / "memory.stat")
        if not identities[i].issubset(processes(g)):
            raise RuntimeError("control or agent process exited")
elapsed = time.monotonic()-start
cpu_change = [abs((domain(g)[1]-baseline[i][1])/elapsed/10000-base_cpu[i]) for i,g in enumerate(groups)]
latest = limit_events()
print(f"MEASURE OOM-kill/PID-limit counters {events} -> {latest}; peak RAM changes (%) {peak}; CPU changes (percentage points) {cpu_change}")
for index, (name, group, initial_types, (initial_bytes, _)) in enumerate(zip(("agent", "control"), groups, baseline_types, baseline)):
    final_types = counters(group / "memory.stat")
    changes = {k: final_types.get(k, 0) - initial_types.get(k, 0) for k in memory_types}
    peak_changes = {k: peak_types[index].get(k, 0) - initial_types.get(k, 0) for k in memory_types}
    print(f"MEASURE {name} baseline={initial_bytes} bytes, memory.current signed peak delta={peak_current_delta[index]} bytes, "
          f"memory.stat peak deltas={peak_changes}, final deltas={changes}")
    print(f"MEASURE {name} process RSS baseline={baseline_rss[index]}, final={process_rss(identities[index])}")
if args.reference:
    if latest != events:
        print("UNAVAILABLE target-limit counters changed during the paired reference")
        raise SystemExit(2)
    print("MEASURE paired reference completed; the stressed gate uses its own absolute changes")
    raise SystemExit(0)
event_index = {"oom_kill": 0, "pid_limit": 1}
required_event = os.environ.get("SBOX_OBSERVE_EVENT")
if required_event and required_event not in event_index:
    raise ValueError(f"unknown target limit event {required_event}")
observed = any(new > old for old, new in zip(events, latest))
if required_event:
    index = event_index[required_event]
    observed = latest[index] > events[index]
if not observed:
    print(f"UNAVAILABLE no {required_event or 'target limit'} event during observation")
    raise SystemExit(2)
raise SystemExit(0 if max(peak+cpu_change)<2 else 1)
