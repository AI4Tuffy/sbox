#!/usr/bin/env python3
"""Qualify real Pi, CHV RAM, workspace and SQLite restore via production REST."""
from contextlib import contextmanager
from dataclasses import dataclass
import http.server
import json
import math
import os
from pathlib import Path
import pwd
import re
import secrets
import ssl
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

REPO = Path(__file__).resolve().parents[1]
SAMPLES = 20
SEED = "sbox-qualification-original-context"
MUTATION = "sbox-qualification-discarded-context"
PROBE = "sbox-qualification-read-restored-state"
ROLLBACK = "sbox-qualification-read-live-state-after-rejected-restore"
MODEL_KEY = "private-local-test-fixture"
AGENT_MOUNTS = "grep -qF '# SBOX task' /workspace/AGENTS.md && grep -qF '# SBOX task' /workspace/CLAUDE.md && test -d /workspace/.sbox/sessions && "


@dataclass(frozen=True)
class Turn:
    prompt: str
    command: str
    result: str
    require_seed: bool = True
    reject_mutation: bool = False
    require_mutation: bool = False


def fixture_turn(prompt, value, require_seed=True):
    if value == "original":
        command = "sbx exec worker -- sh -ec 'printf original > out/qualification.txt; printf ram-original > /tmp/sbox-qualification-ram; printf original:ram-original'"
    else:
        command = "sbx exec worker -- sh -ec 'printf changed > out/qualification.txt; printf ram-changed > /tmp/sbox-qualification-ram; printf changed:ram-changed'"
    return Turn(prompt, AGENT_MOUNTS + command, f"{value}:ram-{value}", require_seed)


SEED_TURN = fixture_turn(SEED, "original", False)
MUTATION_TURN = fixture_turn(MUTATION, "changed")
READ_GUEST_STATE = AGENT_MOUNTS + "sbx exec worker -- sh -ec 'cat out/qualification.txt; printf :; cat /tmp/sbox-qualification-ram'"
PROBE_TURN = Turn(PROBE, READ_GUEST_STATE, "original:ram-original", reject_mutation=True)
ROLLBACK_TURN = Turn(ROLLBACK, READ_GUEST_STATE, "changed:ram-changed", require_mutation=True)


class Fixture(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_):
        return

    def do_POST(self):
        try:
            if urllib.parse.urlsplit(self.path).path != "/v1/messages" or self.headers.get("x-api-key") != MODEL_KEY:
                raise RuntimeError("fixture credentials or route were not set by the production proxy")
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            with self.server.lock:
                turn = self.server.turn
                messages = body["messages"]
                transcript = json.dumps(messages)
                if turn.prompt not in transcript or (turn.require_seed and SEED not in transcript):
                    raise RuntimeError("real Pi did not send the expected original conversation branch")
                if turn.reject_mutation and MUTATION in transcript:
                    raise RuntimeError("abandoned Pi branch remained in the provider request")
                if turn.require_mutation and MUTATION not in transcript:
                    raise RuntimeError("rejected restore discarded the live Pi conversation")
                last = messages[-1]["content"]
                tool_result = [part for part in last if part.get("type") == "tool_result"] if isinstance(last, list) else []
                if tool_result:
                    if tool_result[0].get("is_error") or turn.result not in json.dumps(tool_result):
                        raise RuntimeError(f"real sbx tool result did not confirm {turn.result}: {tool_result[:1]}")
                    self.server.confirmed += 1
                    result = ("text", "completed " + turn.prompt)
                else:
                    if turn.prompt not in json.dumps(last):
                        raise RuntimeError("fixture expected a fresh user prompt or its tool result")
                    if not any(tool["name"] == "bash" for tool in body.get("tools", [])):
                        raise RuntimeError("Pi did not advertise its native bash tool")
                    result = ("tool", turn.command)
            self.respond(body["model"], *result)
        except (ValueError, KeyError, RuntimeError) as problem:
            with self.server.lock:
                self.server.error = str(problem)
            self.send_error(400, "checkpoint fixture rejected the request")

    def respond(self, model, kind, content):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()

        def send(event_type, **event):
            data = json.dumps({"type": event_type, **event})
            self.wfile.write(f"event: {event_type}\ndata: {data}\n\n".encode())

        send("message_start", message={"id": "msg_" + secrets.token_hex(5), "type": "message", "role": "assistant", "model": model,
                                       "content": [], "usage": {"input_tokens": 23, "output_tokens": 0}})
        if kind == "tool":
            send("content_block_start", index=0, content_block={"type": "tool_use", "id": "toolu_" + secrets.token_hex(5), "name": "bash", "input": {}})
            send("content_block_delta", index=0, delta={"type": "input_json_delta", "partial_json": json.dumps({"command": content})})
        else:
            send("content_block_start", index=0, content_block={"type": "text", "text": ""})
            send("content_block_delta", index=0, delta={"type": "text_delta", "text": content})
        send("content_block_stop", index=0)
        send("message_delta", delta={"stop_reason": "tool_use" if kind == "tool" else "end_turn", "stop_sequence": None}, usage={"output_tokens": 11})
        send("message_stop")


@contextmanager
def daemon(data, work, env, crash_at_exit=False):
    token = env["SBOX_ADMIN_TOKEN"]
    binary = Path(os.environ.get("SBOX_DAEMON_BIN", REPO / "bin/sboxd")).resolve()
    slice_name = env.get("SBOX_QUALIFY_CONTROL_SLICE", Path(env.get("SBOX_AGENT_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-control.slice")).name)
    unit = "sbox-checkpoint-" + secrets.token_hex(5) + ".scope"
    with tempfile.TemporaryFile(dir=work) as log:
        proc = subprocess.Popen(["systemd-run", "--scope", "--quiet", "--slice=" + slice_name, "--unit", unit,
                                 binary, "-listen", "127.0.0.1:0", "-data", data], env=env, stdout=log, stderr=log, umask=0o077)
        completed = False
        profile_requested = False
        try:
            deadline = time.monotonic() + 30
            while True:
                opening = os.pread(log.fileno(), 65536, 0).decode(errors="replace")
                ready = re.search(r"workbench (http://127\.0\.0\.1:\d+)", opening)
                if ready:
                    break
                if proc.poll() is not None or time.monotonic() >= deadline:
                    raise RuntimeError("qualification daemon startup: " + opening)
                time.sleep(.02)
            base = ready[1]

            def request(route, body=None, raw=False, profile=False):
                nonlocal profile_requested
                headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json"}
                if profile:
                    profile_requested = True
                    headers["X-Sbox-Restore-Profile"] = "1"
                req = urllib.request.Request(base + "/api/v1/tasks" + route,
                                             headers=headers,
                                             data=None if body is None else json.dumps(body).encode())
                try:
                    with urllib.request.urlopen(req, timeout=180) as response:
                        payload = response.read()
                except urllib.error.HTTPError as error:
                    detail = error.read(8192).decode(errors="replace").strip()
                    raise RuntimeError(f"{req.get_method()} {route}: HTTP {error.code} {detail}") from error
                return payload if raw else json.loads(payload) if payload else None

            yield request, base
            transcript = os.pread(log.fileno(), 65536, 0).decode(errors="replace")
            trace = [line for line in transcript.splitlines() if "SBOX REST restore phase " in line]
            for line in trace:
                print(line, flush=True)
            if profile_requested:
                required = ("agent frozen", "XFS reflink ready", "durable workspace placed", "workspace remounted",
                            "Pi archive branch indexed", "Pi canonical file synced", "Pi canonical fork published and synced",
                            "Pi commit callback entered", "Pi canonical fork reopened", "SQLite restore committed",
                            "Pi restore journal finalized", "HTTP response written")
                phases = [line.split("SBOX REST restore phase ", 1)[1].split(" ", 1)[1] for line in trace]
                resumed = any("vCPUs resumed" in phase for phase in phases)
                retired = any(phase.startswith(("previous VM removed", "previous VM retired")) for phase in phases)
                if any(phase not in phases for phase in required) or not resumed or not retired or phases.count("HTTP response written") != 1:
                    raise RuntimeError(f"expected one complete REST restore profile, got {phases}")
                if phases.index("Pi canonical fork published and synced") >= phases.index("Pi commit callback entered"):
                    raise RuntimeError(f"Pi commit started before its durable fork was prepared: {phases}")
            completed = True
        except BaseException:
            transcript = os.pread(log.fileno(), 65536, 0).decode(errors="replace")
            if transcript:
                print(transcript, file=sys.stderr, flush=True)
            raise
        finally:
            try:
                if proc.poll() is None:
                    if crash_at_exit and completed:
                        group = subprocess.check_output(["systemctl", "show", "-p", "ControlGroup", "--value", unit], text=True).strip()
                        if not group.startswith("/") or Path(group).name != unit:
                            raise RuntimeError(f"unexpected checkpoint scope {group!r}")
                        directory = Path("/sys/fs/cgroup") / group.lstrip("/")
                        pids = (directory / "cgroup.procs").read_text().split()
                        if not any(os.path.realpath(f"/proc/{pid}/exe") == str(binary) for pid in pids):
                            raise RuntimeError("qualified daemon is absent from its checkpoint scope")
                        (directory / "cgroup.kill").write_text("1")
                        if proc.wait(timeout=30) not in (-9, 137):
                            raise RuntimeError(f"expected SIGKILL exit, got {proc.returncode}")
                    else:
                        subprocess.run(["systemctl", "stop", unit], stdout=subprocess.DEVNULL, check=True, timeout=30)
                proc.wait(timeout=30)
            finally:
                if proc.poll() is None:
                    subprocess.run(["systemctl", "kill", "--signal=SIGKILL", unit], stdout=subprocess.DEVNULL, check=False, timeout=5)
                    proc.kill()
                    proc.wait(timeout=10)


def run_turn(api, route, server, turn):
    before = {point["id"] for point in api(route + "/snapshots")}
    with server.lock:
        expected = server.confirmed + 1
        server.turn = turn
        server.error = None
    api(route + "/prompt", {"text": turn.prompt})
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        task = api(route)
        with server.lock:
            if server.error:
                raise RuntimeError(server.error)
            verified = server.confirmed == expected
        if task["state"] == "IDLE" and verified:
            points = [point for point in api(route + "/snapshots") if point["id"] not in before]
            if len(points) != 1 or not points[0].get("session_node_id"):
                raise RuntimeError(f"expected one automatic Pi/L2 checkpoint for {turn.prompt}: {points}")
            return points[0]
        if task["state"] in {"FAILED", "PAUSED"}:
            break
        time.sleep(.03)
    relevant = []
    cursor = 0
    for _ in range(256):
        events = api(route + f"/events?since_seq={cursor}")
        if not events:
            break
        cursor = events[-1]["seq"]
        relevant.extend((ev["kind"], ev["data"].get("text", "")) for ev in events if ev["kind"] in {"runtime.error", "snapshot.error"})
    raise RuntimeError(f"real Pi turn did not complete: {turn.prompt}; {task['state']}; {relevant}")


def check_tree(api, route, checkpoint):
    query = ""
    for _ in range(256):
        page = api(route + "/session-tree" + query)
        for entry in page["entries"]:
            if entry["id"] == checkpoint["session_node_id"] and SEED in entry["label"]:
                return
        if not page.get("next"):
            break
        query = "?" + page["next"]
    raise RuntimeError("automatic checkpoint did not bind to the original Pi assistant leaf")


def expect_file(api, route, expected):
    result = api(route + "/artifacts/out/qualification.txt", raw=True)
    if result != expected.encode():
        raise RuntimeError(f"expected workspace witness {expected}, got {result!r}")


def restore(api, route, point, profile=False):
    start = time.perf_counter_ns()
    api(route + "/snapshots/" + urllib.parse.quote(point["id"], safe="") + "/restore", {}, profile=profile)
    elapsed = (time.perf_counter_ns() - start) / 1e6
    task = api(route)
    if task["state"] != "IDLE" or task.get("snapshot_id") != point["id"]:
        raise RuntimeError("restored workspace and Pi branch did not reach IDLE at the selected checkpoint")
    return elapsed


def archived_pi_file(data, task_id, point):
    name = Path(point["session_path"]).name
    if not re.fullmatch(r"[a-zA-Z0-9_.-]+\.jsonl", name):
        raise RuntimeError("unexpected archived Pi session name")
    return data / "snapshots" / task_id / point["id"] / "sessions" / name


def reject_restore_without_archive(data, api, route, task_id, point):
    archive = archived_pi_file(data, task_id, point)
    withheld = archive.with_suffix(".withheld")
    archive.rename(withheld)
    try:
        try:
            restore(api, route, point)
        except RuntimeError as error:
            if "HTTP 404" not in str(error) or archive.name not in str(error):
                raise
        else:
            raise RuntimeError("restore unexpectedly committed without the archived Pi conversation")
    finally:
        withheld.rename(archive)


def verify_browser_restore(api, base, route, server, env, point):
    chrome = os.environ.get("SBOX_QUALIFY_PI_BROWSER")
    if not chrome:
        return
    if chrome == "unavailable":
        print("UNAVAILABLE real Pi/L2 browser smoke needs the runner's preinstalled Chromium", flush=True)
        return
    browser_user = os.environ.get("SBOX_QUALIFY_BROWSER_USER")
    owner = pwd.getpwnam(browser_user) if browser_user else pwd.getpwuid(REPO.stat().st_uid)
    if owner.pw_uid == 0 or not Path(chrome).is_absolute() or not os.access(chrome, os.X_OK):
        raise RuntimeError("the real Pi browser check requires an unprivileged browser user and an executable Chromium path")
    run_turn(api, route, server, MUTATION_TURN)
    expect_file(api, route, "changed")
    used = api(route)["used_tokens"]
    settings = {"task": route[1:], "snapshot": point["id"], "tag": point["tag"]}
    browser_env = {"HOME": owner.pw_dir, "LANG": "C.UTF-8", "PATH": os.environ["PATH"], "SBOX_CHROMIUM": chrome,
                   "SBOX_URL": base, "SBOX_TOKEN": env["SBOX_ADMIN_TOKEN"], "SBOX_PI_BROWSER_CHECKPOINT": json.dumps(settings),
                   "SBOX_EVIDENCE_DIR": os.environ.get("SBOX_QUALIFY_BROWSER_EVIDENCE", "")}
    subprocess.run([os.environ.get("SBOX_QUALIFY_NODE", "node"), REPO / "web/scripts/daemon-smoke.mjs"], cwd=REPO,
                   env=browser_env, user=owner.pw_uid, group=owner.pw_gid, extra_groups=[], check=True, timeout=60)
    restored = api(route)
    if restored["state"] != "IDLE" or restored.get("snapshot_id") != point["id"] or restored["used_tokens"] != used:
        raise RuntimeError("the browser did not durably restore the selected checkpoint and preserve usage")
    expect_file(api, route, "original")
    run_turn(api, route, server, PROBE_TURN)
    print("PASS after the untimed Chromium restore: real Pi provider context, L2 tmpfs and workspace selected the original branch; confirmed usage was preserved", flush=True)


def exercise(data, work, server):
    env = dict(os.environ, SBOX_RUNTIME_STATE=str(work / "run"), SBOX_ADMIN_TOKEN=secrets.token_hex(32),
               SBOX_QUOTA_REGISTRY=str(data / "quota"), SBOX_MODEL_ORIGIN=f"https://127.0.0.1:{server.server_port}",
               SBOX_MODEL_KEY=MODEL_KEY, SBOX_MODEL="checkpoint-fixture", SBOX_MODEL_API="anthropic-messages",
               SBOX_MODEL_INPUT_LIMIT="32768", SSL_CERT_FILE=str(work / "cert.pem"),
               SBOX_INPUT_NUSD="0", SBOX_CACHED_NUSD="0", SBOX_CACHE_WRITE_NUSD="0", SBOX_OUTPUT_NUSD="0",
               SBOX_QUALIFY_RESTORE_PROFILE="1")
    with daemon(data, work, env, crash_at_exit=True) as (api, _):
        task = api("", {"name": "Pi L2 checkpoint qualification", "nodes": [{"name": "worker", "level": "L2"}]})
        route = "/" + task["id"]
        original = run_turn(api, route, server, SEED_TURN)
        check_tree(api, route, original)
        expect_file(api, route, "original")
        print(f"PASS real Pi automatically captured original leaf {original['session_node_id']} with an L2 workspace and RAM marker", flush=True)
        warm = []
        for _ in range(SAMPLES):
            run_turn(api, route, server, MUTATION_TURN)
            expect_file(api, route, "changed")
            before = api(route)["used_tokens"]
            warm.append(restore(api, route, original))
            expect_file(api, route, "original")
            if api(route)["used_tokens"] != before:
                raise RuntimeError("warm restore altered confirmed model usage")
            run_turn(api, route, server, PROBE_TURN)
        p95 = sorted(warm)[math.ceil(.95 * SAMPLES) - 1]
        print("MEASURE real Pi + L2 full REST warm restore samples (ms): " + ", ".join(f"{ms:.3f}" for ms in warm), flush=True)
        print(f"MEASURE real Pi + L2 full REST warm restore n={SAMPLES} P95={p95:.3f} ms (gate <=80 ms)", flush=True)
        run_turn(api, route, server, MUTATION_TURN)
        profile_ms = restore(api, route, original, profile=True)
        expect_file(api, route, "original")
        profiled_branch = run_turn(api, route, server, PROBE_TURN)
        archived = archived_pi_file(data, task["id"], profiled_branch)
        if list(archived.parent.iterdir()) != [archived] or not archived.is_file():
            raise RuntimeError("checkpoint did not archive the exact active Pi transcript")
        print(f"MEASURE separate profiled REST restore: {profile_ms:.3f} ms", flush=True)
        print("PASS checkpoint reflinked the selected native transcript as the task's branch count grew", flush=True)
        run_turn(api, route, server, MUTATION_TURN)
        expect_file(api, route, "changed")
        before = api(route)["used_tokens"]
        reject_restore_without_archive(data, api, route, task["id"], original)
        expect_file(api, route, "changed")
        if api(route)["used_tokens"] != before:
            raise RuntimeError("rejected restore altered confirmed model usage")
        run_turn(api, route, server, ROLLBACK_TURN)
        print("PASS rejected real Pi restore preserved live workspace, RAM, instructions, conversation and confirmed usage", flush=True)
        used = api(route)["used_tokens"]
    with daemon(data, work, env) as (api, base):
        restarted = api(route)
        if restarted["state"] != "FAILED" or restarted["used_tokens"] != used or any(node["state"] != "STOPPED" for node in restarted["nodes"]):
            raise RuntimeError("restarted daemon did not reap the previous execution domains")
        expect_file(api, route, "changed")
        check_tree(api, route, original)
        restart_ms = restore(api, route, original)
        expect_file(api, route, "original")
        if api(route)["used_tokens"] != used:
            raise RuntimeError("cold restore altered confirmed model usage")
        run_turn(api, route, server, PROBE_TURN)
        print(f"PASS after SIGKILL and real daemon restart: original workspace, original guest tmpfs, original Pi provider context and unchanged usage; cold REST restore={restart_ms:.3f} ms", flush=True)
        verify_browser_restore(api, base, route, server, env, original)
    return int(p95 > 80)


def cleanup_quotas(data):
    mount = subprocess.check_output(["findmnt", "-n", "-o", "TARGET", "-T", data], text=True).strip()
    for record in (data / "quota").glob("[0-9]*"):
        quota = json.loads(record.read_text())
        path = Path(quota["Path"])
        if not record.name.isdecimal() or not any(path.is_relative_to(data / name) for name in ("tasks", "snapshots")):
            raise RuntimeError("refusing to reset an unrecognized quota project")
        subprocess.run(["xfs_quota", "-x", "-c", f"limit -p bhard=0 ihard=0 {record.name}", mount], check=True, timeout=15)


def main():
    hardware = os.environ.get("SBOX_HARDWARE_DIR")
    if os.geteuid() or not hardware or not os.access("/dev/kvm", os.R_OK | os.W_OK):
        print("UNAVAILABLE real Pi checkpoint qualification requires the privileged XFS and KVM host", flush=True)
        return 2
    with tempfile.TemporaryDirectory(dir=hardware, prefix=".sbox-pi-restore-") as directory, tempfile.TemporaryDirectory(dir="/run", prefix="sbox-pr-") as runtime:
        data, work = Path(directory), Path(runtime)
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=localhost",
                        "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", work / "key.pem", "-out", work / "cert.pem"],
                       check=True, stderr=subprocess.DEVNULL, timeout=15)
        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server:
            tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            tls.load_cert_chain(work / "cert.pem", work / "key.pem")
            server.socket = tls.wrap_socket(server.socket, server_side=True)
            server.lock = threading.Lock()
            server.error = None
            server.confirmed = 0
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                return exercise(data, work, server)
            finally:
                server.shutdown()
                thread.join()
                cleanup_quotas(data)


if __name__ == "__main__":
    sys.exit(main())
