#!/usr/bin/env python3
"""Exercise production task isolation and load in disposable, disconnected labs."""
import argparse
import concurrent.futures
import contextlib
import errno
import hashlib
import http.client
import http.server
import json
import math
import os
from pathlib import Path
import re
import secrets
import select
import shutil
import signal
import socket
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

from workload_cpu import capacity

repo = Path(__file__).resolve().parents[1]
PAIR_COUNT = 32
QUALIFICATION_PORT = "5001"
ISOLATION_WARMUP_SECONDS = 30

LIVE_LOG_COMMAND = ["python3", "-c", """
import sys, time
from pathlib import Path
sys.stdout.buffer.write(b'live-log begin\\n' + b'0123456789' * 4096 + b'\\n')
sys.stdout.flush()
deadline = time.monotonic() + 12
while not Path('out/live-log-release').is_file():
    if time.monotonic() >= deadline:
        sys.exit(1)
    time.sleep(.025)
sys.stdout.buffer.write('live-log end 界\\n'.encode())
"""]


def verify_live_log(pool, execute, api, base, route, task, workspace, token):
    first_bytes = len(b"live-log begin\n") + 40960 + 1
    suffix_bytes = len("live-log end 界\n".encode())
    job = pool.submit(execute, LIVE_LOG_COMMAND, 13)
    cursor = 0
    execution = None
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        if job.done():
            raise RuntimeError(f"live-log guest exited before subscription: {job.result()}")
        if execution is None:
            for event in api(route + f"/events?since_seq={cursor}", timeout=3):
                cursor = event["seq"]
                data = event["data"] or {}
                if event["kind"] == "exec.started" and data.get("argv") == LIVE_LOG_COMMAND and data.get("live_log") is True:
                    execution = data["exec_id"]
                    if not re.fullmatch(r"[0-9a-f]{24}", execution):
                        raise RuntimeError("unexpected live-log execution identifier")
                    break
        if execution:
            log = workspace / ".sbox" / "logs" / (execution + ".log")
            try:
                if log.stat().st_size == first_bytes:
                    break
            except FileNotFoundError:
                pass
        time.sleep(.025)
    else:
        raise RuntimeError("could not find the live guest command and its initial log bytes")
    verify_web_stream(workspace, base=base, token=token, task=task, execution=execution)
    result = job.result(timeout=3)
    if result["exit_code"] != 0 or result["bytes"] != first_bytes + suffix_bytes or not result["truncated"]:
        raise RuntimeError(f"guest live-log result did not match the bounded log fixture: {result}")


def verify_web_stream(directory, **options):
    node = os.environ.get("SBOX_QUALIFY_NODE", "node")
    subprocess.run([node, repo / "web/scripts/verify-live-workload-log.mjs"], cwd=directory,
                   input=json.dumps(options), text=True, check=True, timeout=35)


def verify_terminal(api, base, token, tasks):
    task = api("", {"name": "fresh shell qualification", "network": "offline",
                    "nodes": [{"name": name, "level": "L1"} for name in ("peer", "worker")]})
    task_id = task["id"]
    directory = tasks / task_id
    route = "/" + task_id
    if any(node["state"] != "STOPPED" for node in task["nodes"]):
        raise RuntimeError("fresh shell did not start with cold compute nodes")
    verify_web_stream(directory, base=base, token=token, task=task_id)
    task = api(route)
    if (task["state"] != "IDLE" or {node["name"]: node["state"] for node in task["nodes"]} != {"worker": "READY", "peer": "STOPPED"} or
            any(task.get(field, 0) for field in ("used_tokens", "reserved_tokens", "estimated_tokens", "spent_usd", "reserved_usd")) or
            any((directory / entry).exists() for entry in ("control.sock", "model.sock", "agent-sessions"))):
        raise RuntimeError(f"shell did not execute independently of Agent launch and accounting: {task}")
    print("PASS production cold L1 terminal starts only the second configured node, reconnects, and revokes the cookie with zero token/model activity", flush=True)
    # Contend only on this disposable daemon's WAL while reading real guest history.
    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        with contextlib.closing(sqlite3.connect(tasks.parent / "sbox.sqlite3")) as lock:
            if lock.execute("pragma journal_mode").fetchone() != ("wal",):
                raise RuntimeError("expected the running daemon's WAL database")
            lock.execute("BEGIN IMMEDIATE")
            history = api(route + "/events")
            if not history:
                raise RuntimeError("guest produced no durable events")
            interrupt = pool.submit(api, route + "/interrupt", {})
            try:
                time.sleep(.1)
                elapsed = []
                for _ in range(20):
                    start = time.perf_counter()
                    observed = api(route + "/events", timeout=1)
                    elapsed.append((time.perf_counter() - start) * 1000)
                    if observed != history:
                        raise RuntimeError("committed guest history changed while the WAL writer was held")
                    if interrupt.done():
                        interrupt.result()
                        raise RuntimeError("interrupt acknowledged before its durable commit")
            finally:
                lock.rollback()
        interrupt.result(timeout=10)
    if api(route)["state"] != "IDLE":
        raise RuntimeError("interrupt did not settle after the WAL writer released")
    print(f"PASS actual SQLite writer contention: 20 authenticated reads of committed guest events, worst {max(elapsed):.3f} ms; interrupt settled after release", flush=True)


def identity(*parts):
    return "sbox-" + hashlib.sha256("\0".join(parts).encode()).hexdigest()[:20]


def namespace_data(namespace, *args):
    return json.loads(subprocess.check_output(["ip", "-n", namespace, "-j", *args], timeout=5))


def verify_lab(task, names):
    bridge = identity(task, "network")
    ports = {f"port{index}" for index in range(2, len(names) + 2)}
    links = {link["ifname"]: link for link in namespace_data(bridge, "-d", "link", "show")}
    if (set(links) != ports | {"lo", "br-lab"} or links["br-lab"].get("linkinfo", {}).get("info_kind") != "bridge" or
            any(links[port].get("master") != "br-lab" or links[port].get("linkinfo", {}).get("info_kind") != "veth" for port in ports)):
        raise RuntimeError("traffic fixture requires an isolated bridge with only its expected task ports")
    forwarding = json.loads(subprocess.check_output(["ip", "netns", "exec", bridge, "bridge", "-j", "fdb", "show", "br", "br-lab"]))
    permanent = {(entry.get("mac"), entry.get("ifname", entry.get("dev"))) for entry in forwarding
                 if entry.get("state") in ("static", "permanent") or "static" in entry.get("flags", [])}
    endpoints = {}
    for index, name in enumerate(names, 2):
        if (f"02:82:00:00:00:{index:02x}", f"port{index}") not in permanent:
            raise RuntimeError(f"missing static forwarding entry for mesh port {index}: {forwarding[:4]}")
        namespace = identity(task, name, "netns")
        address = f"10.82.0.{index}"
        interfaces = {link["ifname"]: link for link in namespace_data(namespace, "-d", "link", "show")}
        peer = interfaces.get("eth0", {})
        addresses = namespace_data(namespace, "-4", "addr", "show", "dev", "eth0")
        if (set(interfaces) != {"lo", "eth0"} or peer.get("link_index") != links[f"port{index}"]["ifindex"] or
                len(addresses) != 1 or [(a["local"], a["prefixlen"]) for a in addresses[0]["addr_info"]] != [(address, 24)]):
            raise RuntimeError("unexpected task benchmark endpoint")
        endpoints[name] = (namespace, address)
    for namespace in [bridge, *(ns for ns, _ in endpoints.values())]:
        if any(namespace_data(namespace, family, "route", "show", "default") for family in ("-4", "-6")):
            raise RuntimeError("traffic fixture requires task network namespaces without an uplink")
    return endpoints


@contextlib.contextmanager
def observe_mesh_uplinks(bridge):
    def tracked():
        raw = subprocess.check_output(["ip", "netns", "exec", bridge, "cat", "/proc/sys/net/netfilter/nf_conntrack_count"], text=True)
        return int(raw.strip())

    interfaces = set()
    for family in ("-4", "-6"):
        routes = json.loads(subprocess.check_output(["ip", "-j", family, "route", "show", "default"]))
        interfaces.update(route["dev"] for route in routes if "dev" in route)
        for route in routes:
            interfaces.update(hop["dev"] for hop in route.get("nexthops", []) if "dev" in hop)
    if not interfaces:
        raise RuntimeError("no default host uplink for the mesh capture")
    with contextlib.ExitStack() as stack:
        captures = []
        for dev in sorted(interfaces):
            capture = stack.enter_context(tempfile.TemporaryFile())
            process = subprocess.Popen(["tcpdump", "-U", "-w", "-", "-i", dev, "-p", "-Q", "out", "-n", "-s", "64", "-c", "1",
                                        "net", "10.82.0.0/24"],
                                       stdout=capture, stderr=subprocess.PIPE, text=True,
                                       env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"})
            def stop(p):
                if p.poll() is None:
                    p.send_signal(signal.SIGINT)
                try:
                    p.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()
                p.stderr.close()
            stack.callback(stop, process)
            deadline = time.monotonic() + 5
            startup = bytearray()
            while b"listening on " not in startup:
                left = deadline - time.monotonic()
                if left <= 0 or len(startup) >= 4096 or not select.select([process.stderr], [], [], left)[0]:
                    break
                chunk = os.read(process.stderr.fileno(), 1024)
                if not chunk:
                    break
                startup.extend(chunk)
            if b"listening on " not in startup:
                raise RuntimeError(f"default uplink capture did not arm on {dev}: {startup.decode(errors='replace').strip()}")
            captures.append((dev, process, capture))
        initial = tracked()
        yield
        final = tracked()
        print(f"MEASURE loaded br-lab conntrack entries {initial} -> {final}", flush=True)
        for dev, process, capture in captures:
            if process.poll() is None:
                process.send_signal(signal.SIGINT)
            _, summary = process.communicate(timeout=5)
            print(f"MEASURE default host uplink {dev} outgoing mesh packets: {summary.strip()}", flush=True)
            pcap_bytes = capture.tell()
            print(f"MEASURE {dev} capture bytes={pcap_bytes} (empty pcap header=24)", flush=True)
            if process.returncode != 0 or pcap_bytes != 24 or not re.search(r"(?m)^0 packets? dropped by kernel", summary):
                raise RuntimeError(f"mesh containment failed on {dev}")
        if final != initial:
            raise RuntimeError("conntrack changed during the isolated mesh load")


def aggregate_load(api, prompt, execute, env, base, data):
    bundled = repo / "bin/sbox-qualify-iperf3"
    default_iperf = str(bundled) if os.access(bundled, os.X_OK) else "iperf"
    iperf = shutil.which(os.environ.get("SBOX_QUALIFY_IPERF", default_iperf))
    if not iperf:
        print("UNAVAILABLE install iperf 2 or iperf3 for the isolated task workload", flush=True)
        return 2
    senders = [f"tx-{index:02}" for index in range(PAIR_COUNT)]
    receivers = [f"rx-{index:02}" for index in range(PAIR_COUNT)]
    names = senders + receivers
    task = api("", {"name": "private aggregate throughput qualification", "network": "lab-mesh", "token_limit": 3000000,
                    "nodes": [{"name": name, "level": "L1"} for name in names]})["id"]
    route = "/" + task
    targets = Path(env.get("SBOX_TARGETS_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-targets.slice"))
    pool = None
    jobs = []
    try:
        provisioning = time.monotonic()
        prompt(route, 180)
        print(f"MEASURE ready task with {len(names)} production mesh nodes after {time.monotonic() - provisioning:.3f} s", flush=True)
        endpoints = verify_lab(task, names)
        # Both endpoints run under the same guest agent, UID, seccomp and
        # executable mounts as a user's sbx exec. Keep the host as an observer.
        work = data / "tasks" / task / "workspace" / "out"
        binary = work / "qualification-iperf"
        shutil.copyfile(iperf, binary)
        binary.chmod(0o555)
        guest_tool = "/workspace/out/" + binary.name
        def tool_info(option):
            result = execute([guest_tool, option], 5, receivers[0], task)
            if result["exit_code"] != 0:
                raise RuntimeError(f"guest benchmark {option}: {result}")
            return result["head"] + result["tail"]

        version = tool_info("--version")
        print("Guest executable: " + version.strip(), flush=True)
        options = set(re.findall(r"(?<![\w-])--[\w-]+", tool_info("--help")))
        iperf3 = version.lstrip().startswith("iperf 3.")
        # Only a qualification build with bounded UDP_SEGMENT batches can use
        # 64-byte datagrams on Linux. Distribution builds remain usable without GSO.
        gsro = iperf3 and "--gsro" in options and (Path(iperf).resolve() == bundled or os.environ.get("SBOX_QUALIFY_GSRO") == "1")
        batching = {"--sendmmsg", "--recvmmsg"} <= options
        sender_batch = ("--gsro",) if gsro else (("--sendmmsg=64",) if batching else ())
        receiver_batch = ("--recvmmsg=64",) if batching else ()
        print(f"UDP generator: {sender_batch or 'individual datagrams'}; 64 bytes, 24,000 datagrams/s/pair", flush=True)
        if gsro:
            # Force the kernel to split each bounded write into real frames
            # before nft ingress, and deliver individual datagrams at the far end.
            # Only the fixture's private veths are changed, after topology proof.
            for name in names:
                namespace, _ = endpoints[name]
                option, feature = ("tx-udp-segmentation", "tx-udp-segmentation") if name in senders else ("gro", "generic-receive-offload")
                prefix = ["ip", "netns", "exec", namespace, "ethtool"]
                subprocess.run([*prefix, "-K", "eth0", option, "off"], timeout=3, check=True, stdout=subprocess.DEVNULL)
                state = subprocess.check_output([*prefix, "-k", "eth0"], timeout=3, text=True)
                if not re.search(r"(?m)^\s*" + feature + r": off(?:\s|$)", state):
                    raise RuntimeError(f"could not confirm individual-frame accounting on {name}")

        # A hash in a throttled node cannot occupy its core until the next
        # quota period. Independent nodes keep real compute work runnable.
        parallel = min(len(names), 2 * math.ceil(capacity(targets)))
        pool = concurrent.futures.ThreadPoolExecutor(max_workers=len(names) + parallel)

        def launch(name, *argv):
            job = pool.submit(execute, [guest_tool, *argv], 45, name, task)
            jobs.append(job)
            return job

        def require_active(active):
            for job in active:
                if job.done():
                    raise RuntimeError("guest workload ended before the measurement: " + str(job.result()))

        with observe_mesh_uplinks(identity(task, "network")):
            for name in receivers:
                _, address = endpoints[name]
                launch(name, "-s", *(() if iperf3 else ("-u", "-w", "512K")), "-B", address, "-p", QUALIFICATION_PORT, *receiver_batch)
            time.sleep(.5)
            require_active(jobs)
            for sender, receiver in zip(senders, receivers, strict=True):
                _, source = endpoints[sender]
                _, destination = endpoints[receiver]
                launch(sender, "-u", "-c", destination, "-B", source, "-p", QUALIFICATION_PORT,
                       "-l", "64", "-b", "12288000" if iperf3 else "24000pps", "-t", "17", *sender_batch)
            busy = [pool.submit(execute, ["timeout", "16", "nice", "-n", "19", "sha256sum", "/dev/zero"], 20, name, task)
                    for name in names[:parallel]]
            time.sleep(1)
            require_active(jobs)
            result = subprocess.run([sys.executable, repo / "scripts/verify-loaded-api.py"], timeout=20,
                                    env=dict(env, SBOX_URL=base, SBOX_LOAD_CGROUP=str(targets), SBOX_LOAD_NETNS=identity(task, "network"),
                                             SBOX_LOAD_RECEIVERS=json.dumps([endpoints[name][0] for name in receivers])))
            require_active(jobs)
            if any(worker.result(timeout=12)["exit_code"] != 124 for worker in busy):
                raise RuntimeError("bounded CPU benchmark did not run to timeout")
            return result.returncode
    finally:
        try:
            api(route + "/interrupt", {})
        finally:
            if pool is not None:
                pool.shutdown(wait=True, cancel_futures=True)


class Model(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        self.server.started.set()
        if self.server.complete_turn:
            if self.server.release.wait(10):
                output = request.get("max_tokens") or request["max_completion_tokens"]
                usage = {"prompt_tokens": self.server.expected_total - output, "completion_tokens": output}
                with contextlib.suppress(OSError):
                    self.wfile.write(b"data: " + json.dumps({"choices": [], "usage": usage}).encode() + b"\n\ndata: [DONE]\n\n")
            return
        # Keep the turn open until the real Pi client closes this stream.
        self.connection.settimeout(100)
        with contextlib.suppress(OSError):
            self.connection.recv(1)


def exercise(data, runtime, model, gate, trace_go_gc):
    token = secrets.token_hex(32)
    env = dict(os.environ, SBOX_RUNTIME_STATE=str(runtime / "run"), SBOX_ADMIN_TOKEN=token,
               SBOX_QUOTA_REGISTRY=str(data / "quota"), SBOX_MODEL_ORIGIN=f"https://127.0.0.1:{model.server_port}",
               SBOX_MODEL_KEY="local-fixture", SBOX_MODEL="qualification", SBOX_MODEL_API="openai-completions",
               SBOX_MODEL_INPUT_LIMIT="32768", SSL_CERT_FILE=str(runtime / "cert.pem"),
               SBOX_INPUT_NUSD="0", SBOX_CACHED_NUSD="0", SBOX_CACHE_WRITE_NUSD="0", SBOX_OUTPUT_NUSD="0")
    if trace_go_gc:
        env["GODEBUG"] = ",".join(filter(None, (env.get("GODEBUG"), "gctrace=1")))
    unit = "sbox-qual-" + secrets.token_hex(5) + ".scope"
    control_slice = os.environ.get("SBOX_QUALIFY_CONTROL_SLICE", "sbox-control.slice")
    daemon = subprocess.Popen(["systemd-run", "--scope", "--quiet", f"--slice={control_slice}", "--unit", unit,
                               repo / "bin/sboxd", "-listen", "127.0.0.1:0", "-data", data],
                              env=env, stderr=subprocess.PIPE, text=True, umask=0o077)
    diagnostics = None
    try:
        for line in daemon.stderr:
            print(line, end="", file=sys.stderr, flush=True)
            found = re.search(r"workbench (http://127\.0\.0\.1:\d+)", line)
            if found:
                base = found[1]
                break
        else:
            raise RuntimeError(f"qualification daemon exited before listening (status {daemon.poll()})")

        def report_diagnostics():
            for line in daemon.stderr:
                print(line, end="", file=sys.stderr, flush=True)

        diagnostics = threading.Thread(target=report_diagnostics, daemon=True)
        diagnostics.start()

        def api(route, body=None, method=None, timeout=30):
            req = urllib.request.Request(base + "/api/v1/tasks" + route, headers={
                "Authorization": "Bearer " + token, "Content-Type": "application/json"},
                data=json.dumps(body).encode() if body is not None else None, method=method)
            try:
                with urllib.request.urlopen(req, timeout=timeout) as response:
                    raw = response.read()
                    return json.loads(raw) if raw else None
            except urllib.error.HTTPError as error:
                detail = error.read(2048).decode(errors="replace")
                raise RuntimeError(f"{req.get_method()} {route or '/'} returned {error.code}: {detail}") from error

        task = route = directory = None
        level = "L2" if gate == "interrupt-l2" else "L1"
        if gate != "loaded-api":
            task = api("", {"name": "local workload qualification", "network": "lab-mesh", "token_limit": 3000000,
                            "nodes": [{"name": name, "level": level} for name in ("worker", "peer")]})["id"]
            route = "/" + task
            directory = data / "tasks" / task

        def execute(argv, timeout=20, node="worker", task_id=task):
            conn = http.client.HTTPConnection("localhost", timeout=timeout + 5)
            with socket.socket(socket.AF_UNIX) as client:
                client.settimeout(timeout + 5)
                client.connect(str(data / "tasks" / task_id / "control.sock"))
                conn.sock = client
                conn.request("POST", "/exec", json.dumps({"node": node, "argv": argv, "timeout_ms": timeout * 1000}),
                             {"Content-Type": "application/json"})
                response = conn.getresponse()
                result = json.load(response)
                if response.status != 200:
                    raise RuntimeError(result)
                return result

        def prompt(task_route=route, timeout=30):
            model.started.clear()
            api(task_route + "/prompt", {"text": "Wait for the local transport check."}, timeout=timeout)
            if not model.started.wait(10):
                raise RuntimeError("production Pi did not reach the local model fixture")

        status = []
        if gate in {"all", "interrupt", "interrupt-l2"}:
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
                samples = []
                for i in range(24):
                    prompt()
                    marker = "ready-" + str(i)
                    job = pool.submit(execute, ["sh", "-c", "sleep 15 & child=$!; echo ready > out/" + marker + "; wait \"$child\""])
                    deadline = time.monotonic() + 5
                    while not (directory / "workspace/out" / marker).exists():
                        if job.done() or time.monotonic() >= deadline:
                            raise RuntimeError("guest job missing ready marker")
                        time.sleep(.003)
                    start = time.perf_counter()
                    api(route + "/interrupt", {})
                    result = job.result(timeout=3)
                    state = api(route)
                    if result["exit_code"] != 137 or not result["cancelled"] or state["state"] != "IDLE" or state.get("reserved_usd", 0):
                        raise RuntimeError("task did not quiesce after interrupt")
                    samples.append((time.perf_counter() - start) * 1000)
                p95 = sorted(samples)[math.ceil(.95 * len(samples)) - 1]
                print(f"MEASURE production REST/Pi/{level}/Guest interrupt n=24 P95={p95:.3f} ms", flush=True)
                status.append(int(p95 > 50))

                if gate == "interrupt-l2":
                    return int(p95 > 50)
                model.complete_turn = True
                prompt()
                job = pool.submit(execute, ["sh", "-c", "touch out/limit-ready; sleep 15 & wait"])
                deadline = time.monotonic() + 5
                while not (directory / "workspace/out/limit-ready").exists():
                    if job.done() or time.monotonic() >= deadline:
                        raise RuntimeError("quota test command did not start")
                    time.sleep(.005)
                current = api(route)
                reserved = current["reserved_tokens"]
                model.expected_total = reserved
                cap = current["used_tokens"] + current.get("estimated_tokens", 0) + reserved
                api(route, {"token_limit": cap}, "PATCH")
                model.release.set()
                outcome = job.result(timeout=8)
                deadline = time.monotonic() + 8
                while time.monotonic() < deadline:
                    current = api(route)
                    if current["state"] == "PAUSED" and not current.get("reserved_tokens"):
                        break
                    time.sleep(.05)
                if current["state"] != "PAUSED" or current.get("reserved_tokens") or current["used_tokens"] != reserved or not outcome["cancelled"] or outcome["exit_code"] != 137:
                    raise RuntimeError("token limit did not pause, settle and cancel the task")
                api(route, {"token_limit": 3000000}, "PATCH")
                if api(route)["state"] != "IDLE":
                    raise RuntimeError("replenishing tokens did not release the task")
                print(f"PASS token limit={cap}, confirmed={reserved}, remaining reservation=0, guest exit=137, replenished=IDLE", flush=True)

                model.complete_turn = False
                prompt()
                verify_live_log(pool, execute, api, base, route, task, directory / "workspace", token)
                benchmark = """import os, time
end = time.monotonic() + 20
while not os.path.exists("out/browser-log-start"):
    if time.monotonic() > end: raise TimeoutError("browser did not subscribe")
    time.sleep(.02)
start = time.monotonic()
for i in range(1000):
    print("SBOX_BROWSER_LOG_RUN", i, "x"*128, flush=True)
    time.sleep(max(0, start + (i + 1) / 250 - time.monotonic()))
"""
                measured_job = pool.submit(execute, ["python3", "-c", benchmark], 25)
                try:
                    verify_web_stream(directory / "workspace", base=base, token=token, task=task, benchmark=True)
                except (subprocess.SubprocessError, OSError) as error:
                    print(f"FAIL production browser log: {error}", flush=True)
                    status.append(1)
                finally:
                    (directory / "workspace/out/browser-log-start").touch(exist_ok=True)
                if measured_job.result(timeout=8)["exit_code"] != 0:
                    status.append(1)
                api(route + "/interrupt", {})

        if gate in {"all", "pid-limit", "oom-recovery"}:
            model.complete_turn = False
            prompt()
            group = Path(env.get("SBOX_TARGETS_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-targets.slice")) / identity(task, "worker", "L1")
            agent = Path(env.get("SBOX_AGENT_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-control.slice")) / identity(task, "agent")
            control = subprocess.check_output(["systemctl", "show", unit, "-p", "ControlGroup", "--value"], text=True).strip()
            observer_env = dict(env, SBOX_OBSERVE_TARGET=str(group), SBOX_OBSERVE_AGENT=str(agent),
                                SBOX_OBSERVE_CONTROL="/sys/fs/cgroup" + control)
            observer_args = [sys.executable, repo / "scripts/verify-isolation-window.py"]

            def reference_window(command, timeout):
                with subprocess.Popen([*observer_args, "--reference"], env=observer_env,
                                      stdout=subprocess.PIPE, text=True) as observer:
                    ready = observer.stdout.readline()
                    if "observing" not in ready:
                        raise RuntimeError("reference observer failed to arm: " + ready)
                    try:
                        result = execute(command, timeout)
                    finally:
                        print(ready + observer.communicate(timeout=18)[0], end="", flush=True)
                    if result["exit_code"] != 0:
                        raise RuntimeError("the matched guest command failed without an induced limit")
                    status.append(observer.returncode)

            print(f"MEASURE warming the live Pi and daemon for {ISOLATION_WARMUP_SECONDS} s before isolation windows", flush=True)
            time.sleep(ISOLATION_WARMUP_SECONDS)
            if gate in {"all", "pid-limit"}:
                observer_env["SBOX_OBSERVE_EVENT"] = "pid_limit"
                # One parent, at most 40 children, all inside the admitted compute node.
                program = """import errno, subprocess, sys
children = []
limited = False
try:
    for _ in range(40):
        try:
            children.append(subprocess.Popen(["sleep", "1"]))
        except OSError as failure:
            if failure.errno != errno.EAGAIN: raise
            limited = True
            break
finally:
    for child in children: child.wait()
print(f"children={len(children)}/40 admission_limited={limited}")
sys.exit(0 if limited == (sys.argv[1] == "limited") else 1)
"""
                reference_window(["python3", "-c", program, "reference"], 6)
                with subprocess.Popen(observer_args, env=observer_env,
                                      stdout=subprocess.PIPE, text=True) as observer:
                    ready = observer.stdout.readline()
                    if "observing" not in ready:
                        raise RuntimeError("isolation observer failed to arm: " + ready)
                    limit = group / "pids.max"
                    initial = limit.read_text()
                    current = int((group / "pids.current").read_text())
                    if initial.strip() == "max" or int(initial) < current + 42:
                        raise RuntimeError("PID qualification requires an isolated node with room for its bounded reference")
                    try:
                        limit.write_text(str(current + 24))
                        measured = execute(["python3", "-c", program, "limited"], 6)
                        print("MEASURE bounded child admission", measured["head"], flush=True)
                        if measured["exit_code"] != 0:
                            raise RuntimeError("guest child admission did not report its PID limit")
                    finally:
                        limit.write_text(initial)
                    print(ready + observer.communicate(timeout=18)[0], end="", flush=True)
                    status.append(observer.returncode)
            if gate in {"all", "oom-recovery"}:
                # The supervisor removes a dead node's cgroup. Its parent retains the OOM counter.
                observer_env.update(SBOX_OBSERVE_TARGET=str(group.parent), SBOX_OBSERVE_EVENT="oom_kill")
                command = ["python3", "-c", "bytearray(64 * 1024**2)"]
                reference_window(command, 5)
                with subprocess.Popen(observer_args, env=observer_env,
                                      stdout=subprocess.PIPE, text=True) as observer:
                    ready = observer.stdout.readline()
                    if "observing" not in ready:
                        raise RuntimeError("OOM observer failed to arm: " + ready)
                    limit = group / "memory.max"
                    original = limit.read_text()
                    current = int((group / "memory.current").read_text())
                    try:
                        limit.write_text(str(current + 32 * 1024**2))
                        with contextlib.suppress(RuntimeError, OSError, http.client.HTTPException):
                            execute(command, 5)
                    finally:
                        try:
                            limit.write_text(original)
                        except OSError as error:
                            if error.errno not in (errno.ENOENT, errno.ENODEV):
                                raise
                    print(ready + observer.communicate(timeout=18)[0], end="", flush=True)
                    status.append(observer.returncode)
                state = api(route)
                nodes = {n["name"]: n["state"] for n in state["nodes"]}
                if nodes["worker"] != "FAILED" or execute(["true"], node="peer")["exit_code"] != 0:
                    raise RuntimeError("OOM did not isolate the failed worker: " + str(nodes))
                print(f"MEASURE after OOM: worker={nodes['worker']}, peer exec=0, task={state['state']}", flush=True)
            api(route + "/interrupt", {})
        if gate in {"all", "loaded-api"}:
            status.append(aggregate_load(api, prompt, execute, env, base, data))
        if gate in {"all", "interrupt"}:
            verify_terminal(api, base, token, data / "tasks")
        if any(code not in {0, 2} for code in status):
            return 1
        return 2 if 2 in status else 0
    finally:
        subprocess.run(["systemctl", "stop", unit], stdout=subprocess.DEVNULL, check=False)
        daemon.wait(timeout=25)
        if diagnostics is not None:
            diagnostics.join(timeout=2)
        for record in (data / "quota").glob("[0-9]*"):
            allocation = json.loads(record.read_text())
            if not record.name.isdecimal() or not Path(allocation["Path"]).is_relative_to(data / "tasks"):
                raise RuntimeError("unrecognized qualification quota record")
            mount = subprocess.check_output(["findmnt", "-n", "-o", "TARGET", "-T", data], text=True).strip()
            subprocess.run(["xfs_quota", "-x", "-c", f"limit -p bhard=0 ihard=0 {record.name}", mount], check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--gate", choices=("all", "interrupt", "interrupt-l2", "pid-limit", "oom-recovery", "loaded-api"), default="all")
    parser.add_argument("--trace-go-gc", action="store_true", help="emit diagnostic Go GC timing for the hosted daemon")
    args = parser.parse_args()
    hardware = os.environ.get("SBOX_HARDWARE_DIR")
    if os.geteuid() or not hardware or os.environ.get("SBOX_NETWORK_ENABLED") != "1":
        print("UNAVAILABLE production workload qualification needs the physical network host")
        return 2
    with tempfile.TemporaryDirectory(dir=hardware, prefix=".sbox-workload-") as d, tempfile.TemporaryDirectory(dir="/run", prefix="sbox-w-") as r:
        runtime = Path(r)
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=localhost",
                        "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", runtime / "key.pem", "-out", runtime / "cert.pem"],
                       check=True, stderr=subprocess.DEVNULL)
        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
            tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            tls.load_cert_chain(runtime / "cert.pem", runtime / "key.pem")
            server.socket = tls.wrap_socket(server.socket, server_side=True)
            server.started = threading.Event()
            server.release = threading.Event()
            server.complete_turn = False
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                return exercise(Path(d), runtime, server, args.gate, args.trace_go_gc)
            finally:
                server.shutdown()


if __name__ == "__main__":
    sys.exit(main())
