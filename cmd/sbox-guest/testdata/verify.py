#!/usr/bin/env python3
import array
import concurrent.futures
from contextlib import contextmanager
import json
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import time


HERE = Path(__file__).resolve().parent


def connect(transport):
    if isinstance(transport, socket.socket):
        conn, peer = socket.socketpair()
        with peer:
            transport.sendmsg([b"1"], [(socket.SOL_SOCKET, socket.SCM_RIGHTS, array.array("i", [peer.fileno()]))])
    else:
        conn = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        conn.connect(str(transport))
    conn.settimeout(5)
    return conn


def request(transport, **message):
    with connect(transport) as conn:
        conn.sendall(json.dumps(message, ensure_ascii=True).encode() + b"\n")
        with conn.makefile("rb") as wire:
            return json.loads(wire.readline())


def ready(socket_path, process):
    for _ in range(250):
        if process.poll() is not None:
            raise RuntimeError(process.stderr.read().decode())
        try:
            if request(socket_path, op="ping")["ok"]:
                return
        except (FileNotFoundError, ConnectionRefusedError):
            pass
        time.sleep(0.01)
    raise RuntimeError("guest ping timed out")


def check_terminal(socket_path):
    with connect(socket_path) as conn:
        conn.sendall(b'{"op":"term","id":"terminal"}\n')
        with conn.makefile("rb") as wire:
            assert json.loads(wire.readline()) == {"ok": True}
            assert wire.readline().strip() == b"isolated PTY"
            conn.sendall(b"terminal fixture\n")
            assert b"received terminal fixture" in wire.read()
    print("PASS binary PTY input and output")


@contextmanager
def guest_fixture(root, force_channel=False):
    for directory in ["dev/pts", "bin", "run", "workspace"]:
        (root / directory).mkdir(parents=True)
    (root / "dev/null").touch()
    (root / "dev/ptmx").symlink_to("pts/ptmx")
    guest = root / "guest"
    fixture = root / "bin/fixture"
    # The test namespace can map the calling host identity only. Its fixture
    # build uses that one identity inside a private chroot and PID namespace.
    subprocess.run(["cc", "-std=c11", "-DEXEC_UID=0", "-DSBOX_TEST_CHANNEL", "-O2", "-Wall", "-Wextra", "-Werror", "-static",
                    "-pthread", "-o", guest, HERE.parent / "main.c"], check=True)
    subprocess.run(["cc", "-O2", "-static", "-o", fixture, HERE / "fixture.c"], check=True)
    shutil.copy(fixture, root / "bin/sh")
    startup = '''set -eu
mount --bind /dev/null "$1/dev/null"
mount -t devpts devpts "$1/dev/pts" -o newinstance,ptmxmode=0666,mode=0620
root=$1
shift
exec chroot "$root" /guest "$@"
'''
    inside = None
    try:
        if force_channel:
            raise PermissionError("fixture requested inherited transport")
        probe = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        probe.close()
        socket_path = root / "run/guest.sock"
        args = ["--unix", "/run/guest.sock"]
        inherited = ()
        framing = "Unix listener"
    except PermissionError:
        socket_path, inside = socket.socketpair()
        args = ["--test-channel", str(inside.fileno())]
        inherited = (inside.fileno(),)
        framing = "inherited Unix socket pairs (socket() restricted)"
    process = subprocess.Popen(["unshare", "--user", "--map-root-user", "--mount", "--net", "--pid", "--fork",
                                "--kill-child", "sh", "-c", startup, "guest-fixture", root, *args],
                                stderr=subprocess.PIPE, pass_fds=inherited)
    if inside is not None:
        inside.close()
    try:
        ready(socket_path, process)
        yield socket_path, framing
    finally:
        if isinstance(socket_path, socket.socket):
            socket_path.close()
        process.terminate()
        try:
            process.wait(2)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(2)
        process.stderr.close()


def run(root):
    with guest_fixture(root) as (socket_path, framing):
        deadline = request(socket_path, op="exec", id="unicode", argv=["fixture", "α\U0001F642\u2028"], timeout_ms=500)
        assert deadline["ok"] and deadline["head"] == "α\U0001F642\u2028\n", deadline
        print(f"PASS {framing} framing and Unicode arguments")
        large = request(socket_path, op="exec", id="large", argv=["fixture", "large"], timeout_ms=1000)
        data = (root / "workspace/.sbox/logs/large.log").read_bytes()
        assert large["ok"] and large["truncated"] and large["exit_code"] == 7, large
        assert large["bytes"] == len(data) == 130000
        assert large["head"].encode() == data[:8192]
        assert large["tail"].encode() == data[-24576:]
        assert large["tail_offset"] == len(data) - 24576
        print("PASS 130000-byte full log and 8192/24576-byte preview")
        timed = request(socket_path, op="exec", id="timed", argv=["fixture", "descendant"], timeout_ms=60)
        assert timed["ok"] and timed["timed_out"] and timed["exit_code"] == 137, timed
        cancelled = []
        with concurrent.futures.ThreadPoolExecutor(max_workers=1) as executor:
            for generation in range(24):
                execution_id = f"cancel-{generation}"
                pending = executor.submit(request, socket_path, op="exec", id=execution_id, argv=["fixture", "descendant"], timeout_ms=1000)
                logfile = root / f"workspace/.sbox/logs/{execution_id}.log"
                for _ in range(400):
                    if logfile.exists() and b"group changes denied" in logfile.read_bytes():
                        break
                    time.sleep(0.002)
                else:
                    raise RuntimeError("fixture descendant did not start")
                started = time.monotonic()
                assert request(socket_path, op="cancel", id=execution_id)["ok"]
                cancelled.append((time.monotonic() - started) * 1000)
                result = pending.result()
                assert result["ok"] and result["cancelled"] and result["exit_code"] == 137, result
        cancelled.sort()
        print(f"PASS timeout and descendant cancellation, guest-only p95 {cancelled[22]:.2f} ms (24 samples)")
        assert request(socket_path, op="cancel", id="early")["ok"]
        assert not request(socket_path, op="exec", id="early", argv=["fixture", "unused"])["ok"]
        print("PASS cancel-before-exec race")
        check_terminal(socket_path)
        outside = root / "outside"
        outside.mkdir()
        destination = root / "workspace/.sbox/logs"
        renamed = destination.with_name("moved")
        destination.rename(renamed)
        destination.symlink_to("/outside", target_is_directory=True)
        assert not request(socket_path, op="exec", id="blocked", argv=["fixture", "unused"])["ok"]
        assert not list(outside.iterdir())
        print("PASS symlink target stayed outside the log sink")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="sbox-guest-") as stage:
        run(Path(stage))
