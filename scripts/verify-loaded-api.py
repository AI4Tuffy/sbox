#!/usr/bin/env python3
"""Measure one API workload window against actual compute CPU and receiver counters."""
import contextlib
import ctypes
import json
import math
import os
from pathlib import Path
import re
import subprocess
import threading
import time
import urllib.request
from dataclasses import dataclass

from workload_cpu import capacity

WINDOW = 10
MIN_PPS = 500_000
MIN_CPU = 0.995
MAX_P99 = 15
PAIR_COUNT = 32
MAX_COUNTER_SKEW = .050


@dataclass(frozen=True)
class Sample:
    at: float
    cpu: int
    packets: tuple
    span: float
    forwarded: int | None = None


def udp_received(lines):
    rows = [line.split() for line in lines if line.startswith("Udp:")]
    if len(rows) != 2:
        raise RuntimeError("missing receiving namespace UDP kernel counters")
    return int(rows[1][rows[0].index("InDatagrams")])


@contextlib.contextmanager
def receiver_counts(names):
    if (len(names) != PAIR_COUNT or len(set(names)) != PAIR_COUNT or
            any(not isinstance(name, str) or not re.fullmatch(r"sbox-[0-9a-f]{20}", name) for name in names)):
        raise ValueError("the qualification requires 32 distinct SBOX receiver namespaces")
    with contextlib.ExitStack() as stack:
        original = stack.enter_context(open("/proc/thread-self/ns/net", "rb"))
        receivers = [stack.enter_context(open("/run/netns/" + name, "rb")) for name in names]
        libc = ctypes.CDLL(None, use_errno=True)
        libc.setns.argtypes = (ctypes.c_int, ctypes.c_int)
        libc.setns.restype = ctypes.c_int

        def switch(ns):
            if libc.setns(ns.fileno(), 0) != 0:
                raise OSError(ctypes.get_errno(), "setns: " + ns.name)

        def counts():
            packets = []
            try:
                for receiver in receivers:
                    switch(receiver)
                    with open("/proc/thread-self/net/snmp", encoding="ascii") as counters:
                        packets.append(udp_received(counters))
            finally:
                switch(original)
            return tuple(packets)

        yield counts


def link_received(namespace, device):
    raw = subprocess.check_output(["ip", "-n", namespace, "-j", "-s", "link", "show", "dev", device])
    link = json.loads(raw)[0]
    return (link.get("stats64", link.get("stats"))["rx"]["packets"],)


def bridge_forwarded(namespace):
    if not re.fullmatch(r"sbox-[0-9a-f]{20}", namespace or ""):
        raise ValueError("expected a private SBOX bridge namespace")
    raw = subprocess.check_output(["ip", "netns", "exec", namespace, "nft", "-j", "list", "counter", "bridge", "sbox", "mesh_forward"])
    counters = [item["counter"] for item in json.loads(raw)["nftables"] if "counter" in item]
    if len(counters) != 1 or counters[0]["name"] != "mesh_forward":
        raise ValueError("missing production bridge forward counter")
    return int(counters[0]["packets"])


def take_sample(group, received, forwarded=None):
    begin = time.monotonic()
    packets = received()
    switched = forwarded() if forwarded else None
    fields = dict(line.split() for line in (group / "cpu.stat").read_text().splitlines())
    end = time.monotonic()
    return Sample((begin + end) / 2, int(fields["usage_usec"]), packets, end - begin, switched)


def calculate(initial, final, quota, period, samples):
    elapsed = final.at - initial.at
    deltas = [after - before for before, after in zip(initial.packets, final.packets, strict=True)]
    if min(deltas) < 0 or final.cpu < initial.cpu:
        raise RuntimeError("resource counters reset during qualification")
    pps = sum(deltas) / elapsed
    busy = (final.cpu - initial.cpu) / (elapsed * 1e6 * quota / period)
    p99 = sorted(samples)[math.ceil(len(samples) * .99) - 1]
    return elapsed, deltas, pps, busy, p99


def measure(url, group, received, forwarded=None):
    cores = capacity(group)
    initial = take_sample(group, received, forwarded)
    deadline = initial.at + WINDOW
    samples = []
    errors = []

    def api_calls():
        while time.monotonic() < deadline:
            begin = time.monotonic_ns()
            try:
                with urllib.request.urlopen(url, timeout=5) as response:
                    response.read()
            except OSError as problem:
                errors.append(problem)
                return
            samples.append((time.monotonic_ns() - begin) / 1e6)
            time.sleep(min(.01, max(0, deadline - time.monotonic())))

    client = threading.Thread(target=api_calls)
    client.start()
    try:
        time.sleep(max(0, deadline - initial.span / 2 - time.monotonic()))
        final = take_sample(group, received, forwarded)
    finally:
        client.join()
    if errors:
        raise RuntimeError(f"control API request failed during qualification: {errors[0]}")
    if not samples:
        raise RuntimeError("no control API samples recorded")
    elapsed, deltas, pps, busy, p99 = calculate(initial, final, cores, 1, samples)
    print(f"MEASURE {elapsed:.6f}s, {len(samples)} API calls, P99={p99:.3f} ms, "
          f"RX={pps:.1f} PPS, CPU/quota={busy:.4f}, RX counters={len(deltas)}, "
          f"sample spans={1000 * initial.span:.3f}/{1000 * final.span:.3f} ms")
    switched_pps = None
    print(f"Compute cgroup {group.name}, effective capacity {cores:.3f} logical CPUs")
    if forwarded:
        switched_pps = (final.forwarded - initial.forwarded) / elapsed
        print(f"MEASURE production br-lab forward hook={switched_pps:.1f} PPS")
    if len(deltas) > 1:
        print("Receiver UDP InDatagrams deltas: " + ", ".join(map(str, deltas)))
    if max(initial.span, final.span, abs(elapsed - WINDOW)) > MAX_COUNTER_SKEW:
        print("UNAVAILABLE CPU and receiver counters could not be aligned to the same 10-second window")
        return 2
    if min(deltas) == 0 or pps < MIN_PPS or busy < MIN_CPU or (switched_pps is not None and switched_pps < MIN_PPS):
        print("UNAVAILABLE prescribed traffic or compute load did not occur")
        return 2
    return int(p99 > MAX_P99)


def main():
    group, base, token = (os.environ.get(key) for key in ("SBOX_LOAD_CGROUP", "SBOX_URL", "SBOX_ADMIN_TOKEN"))
    receivers = os.environ.get("SBOX_LOAD_RECEIVERS")
    namespace, device = (os.environ.get(key) for key in ("SBOX_LOAD_NETNS", "SBOX_LOAD_IFACE"))
    if not (group and base and token and (receivers or (namespace and device))):
        print("UNAVAILABLE loaded API needs a running task, compute cgroup and 500k PPS lab workload")
        return 2
    url = urllib.request.Request(base.rstrip("/") + "/api/v1/tasks", headers={"Authorization": "Bearer " + token})
    if receivers:
        names = json.loads(receivers)
        if not isinstance(names, list) or not all(isinstance(name, str) for name in names):
            raise ValueError("SBOX_LOAD_RECEIVERS requires a JSON list of SBOX namespaces")
        with receiver_counts(names) as received:
            return measure(url, Path(group), received, lambda: bridge_forwarded(namespace))
    return measure(url, Path(group), lambda: link_received(namespace, device))


if __name__ == "__main__":
    raise SystemExit(main())
