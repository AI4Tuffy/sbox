#!/usr/bin/env python3
"""Exercise the production task path inside a disposable, disconnected two-node lab."""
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
import shutil
import socket
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

repo = Path(__file__).resolve().parents[1]


def identity(*parts):
    return "sbox-" + hashlib.sha256("\0".join(parts).encode()).hexdigest()[:20]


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
                usage = {"prompt_tokens": 32768, "completion_tokens": request.get("max_tokens") or request["max_completion_tokens"]}
                with contextlib.suppress(OSError):
                    self.wfile.write(b"data: " + json.dumps({"choices": [], "usage": usage}).encode() + b"\n\ndata: [DONE]\n\n")
            return
        # Keep the turn open until the real Pi client closes this stream.
        self.connection.settimeout(100)
        with contextlib.suppress(OSError):
            self.connection.recv(1)


def exercise(data, runtime, model):
    token = secrets.token_hex(32)
    env = dict(os.environ, SBOX_RUNTIME_STATE=str(runtime / "run"), SBOX_ADMIN_TOKEN=token,
               SBOX_QUOTA_REGISTRY=str(data / "quota"), SBOX_MODEL_ORIGIN=f"https://127.0.0.1:{model.server_port}",
               SBOX_MODEL_KEY="local-fixture", SBOX_MODEL="qualification", SBOX_MODEL_API="openai-completions",
               SBOX_MODEL_INPUT_LIMIT="32768", SSL_CERT_FILE=str(runtime / "cert.pem"),
               SBOX_INPUT_NUSD="0", SBOX_CACHED_NUSD="0", SBOX_CACHE_WRITE_NUSD="0", SBOX_OUTPUT_NUSD="0")
    unit = "sbox-qual-" + secrets.token_hex(5) + ".scope"
    daemon = subprocess.Popen(["systemd-run", "--scope", "--quiet", "--slice=sbox-control.slice", "--unit", unit,
                               repo / "bin/sboxd", "-listen", "127.0.0.1:0", "-data", data],
                              env=env, stderr=subprocess.PIPE, text=True, umask=0o077)
    try:
        first = daemon.stderr.readline()
        base = re.search(r"workbench (http://127\.0\.0\.1:\d+)", first)
        if not base:
            raise RuntimeError("qualification daemon startup: " + first)
        base = base[1]

        def api(route, body=None, method=None):
            req = urllib.request.Request(base + "/api/v1/tasks" + route, headers={
                "Authorization": "Bearer " + token, "Content-Type": "application/json"},
                data=json.dumps(body).encode() if body is not None else None, method=method)
            with urllib.request.urlopen(req, timeout=30) as response:
                raw = response.read()
                return json.loads(raw) if raw else None

        task = api("", {"name": "local workload qualification", "network": "lab-mesh", "token_limit": 3000000,
                        "nodes": [{"name": name, "level": "L1"} for name in ("worker", "peer")]})["id"]
        route = "/" + task
        directory = data / "tasks" / task

        def execute(argv, timeout=20, node="worker"):
            conn = http.client.HTTPConnection("localhost", timeout=timeout + 5)
            with socket.socket(socket.AF_UNIX) as client:
                client.settimeout(timeout + 5)
                client.connect(str(directory / "control.sock"))
                conn.sock = client
                conn.request("POST", "/exec", json.dumps({"node": node, "argv": argv, "timeout_ms": timeout * 1000}),
                             {"Content-Type": "application/json"})
                response = conn.getresponse()
                result = json.load(response)
                if response.status != 200:
                    raise RuntimeError(result)
                return result

        def prompt():
            model.started.clear()
            api(route + "/prompt", {"text": "Wait for the local transport check."})
            if not model.started.wait(10):
                raise RuntimeError("production Pi did not reach the local model fixture")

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
            print(f"MEASURE production REST/Pi/crun/Guest interrupt n=24 P95={p95:.3f} ms", flush=True)
            failed = p95 > 50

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
            group = Path(env.get("SBOX_TARGETS_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-targets.slice")) / identity(task, "worker", "L1")
            agent = Path(env.get("SBOX_AGENT_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-control.slice")) / identity(task, "agent")
            control = subprocess.check_output(["systemctl", "show", unit, "-p", "ControlGroup", "--value"], text=True).strip()
            observer_env = dict(env, SBOX_OBSERVE_TARGET=str(group), SBOX_OBSERVE_AGENT=str(agent),
                                SBOX_OBSERVE_CONTROL="/sys/fs/cgroup" + control)
            with subprocess.Popen([repo / "scripts/verify-isolation-window.py"], env=observer_env,
                                  stdout=subprocess.PIPE, text=True) as observer:
                ready = observer.stdout.readline()
                if "observing" not in ready:
                    raise RuntimeError("isolation observer failed to arm: " + ready)
                limit = group / "pids.max"
                initial = limit.read_text()
                try:
                    limit.write_text((group / "pids.current").read_text())
                    with contextlib.suppress(RuntimeError):
                        execute(["true"], 3)
                finally:
                    limit.write_text(initial)
                print(ready + observer.communicate(timeout=18)[0], end="", flush=True)
                failed |= observer.returncode != 0

            ns = identity(task, "network")
            source = identity(task, "worker", "netns")
            peer = identity(task, "peer", "netns")
            def netns(name, *args):
                return ["ip", "netns", "exec", name, *args]

            # Both endpoints and the observed bridge are private to this newly created task.
            if subprocess.check_output(["ip", "-n", ns, "route", "show", "default"]).strip():
                raise RuntimeError("traffic fixture requires a task bridge without an uplink")
            sender_ip = json.loads(subprocess.check_output(["ip", "-n", source, "-4", "-j", "addr", "show", "eth0"]))[0]["addr_info"][0]["local"]
            peer_ip = json.loads(subprocess.check_output(["ip", "-n", peer, "-4", "-j", "addr", "show", "eth0"]))[0]["addr_info"][0]["local"]
            if {sender_ip, peer_ip} != {"10.82.0.2", "10.82.0.3"}:
                raise RuntimeError("unexpected task benchmark addresses")
            if not shutil.which("iperf"):
                print("UNAVAILABLE install iperf 2 for the isolated task workload", flush=True)
                return 1 if failed else 2
            with subprocess.Popen(netns(peer, "iperf", "-s", "-u", "-B", peer_ip), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as sink:
                try:
                    busy = pool.submit(execute, ["timeout", "16", "sha256sum", "/dev/zero"], 20)
                    with subprocess.Popen(netns(source, "iperf", "-u", "-c", peer_ip, "-B", sender_ip,
                                                "-l", "64", "-P", "4", "-b", "160000pps", "-t", "15"),
                                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True) as traffic:
                        time.sleep(1)
                        result = subprocess.run([repo / "scripts/verify-loaded-api.py"], env=dict(env, SBOX_URL=base,
                            SBOX_LOAD_NETNS=ns, SBOX_LOAD_IFACE="port" + sender_ip.rsplit(".", 1)[1], SBOX_LOAD_CGROUP=str(group)))
                        summary = traffic.communicate(timeout=15)[0]
                        print(summary, flush=True)
                    if busy.result()["exit_code"] != 124:
                        raise RuntimeError("bounded CPU benchmark did not run to timeout")
                finally:
                    sink.terminate()
            # The supervisor removes a dead node's cgroup. Its parent retains the OOM counter.
            observer_env.update(SBOX_OBSERVE_TARGET=str(group.parent), SBOX_OBSERVE_EVENT="oom_kill")
            with subprocess.Popen([repo / "scripts/verify-isolation-window.py"], env=observer_env,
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
                        execute(["python3", "-c", "bytearray(64 * 1024**2)"], 5)
                finally:
                    try:
                        limit.write_text(original)
                    except OSError as error:
                        if error.errno not in (errno.ENOENT, errno.ENODEV):
                            raise
                print(ready + observer.communicate(timeout=18)[0], end="", flush=True)
                failed |= observer.returncode != 0
            state = api(route)
            nodes = {n["name"]: n["state"] for n in state["nodes"]}
            if nodes["worker"] != "FAILED" or execute(["true"], node="peer")["exit_code"] != 0:
                raise RuntimeError("OOM did not isolate the failed worker: " + str(nodes))
            print(f"MEASURE after OOM: worker={nodes['worker']}, peer exec=0, task={state['state']}", flush=True)
            api(route + "/interrupt", {})
            return 1 if failed else result.returncode
    finally:
        subprocess.run(["systemctl", "stop", unit], stdout=subprocess.DEVNULL, check=False)
        daemon.wait(timeout=25)
        for record in (data / "quota").glob("[0-9]*"):
            allocation = json.loads(record.read_text())
            if not record.name.isdecimal() or not Path(allocation["Path"]).is_relative_to(data / "tasks"):
                raise RuntimeError("unrecognized qualification quota record")
            mount = subprocess.check_output(["findmnt", "-n", "-o", "TARGET", "-T", data], text=True).strip()
            subprocess.run(["xfs_quota", "-x", "-c", f"limit -p bhard=0 ihard=0 {record.name}", mount], check=True)


def main():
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
                return exercise(Path(d), runtime, server)
            finally:
                server.shutdown()


if __name__ == "__main__":
    sys.exit(main())
