# Runtime verification

The executor runs as UID 1000 on ext4. `/dev/kvm`, `/dev/vhost-vsock`, `/sys/fs/cgroup`, crun, Cloud Hypervisor, QEMU, virtiofsd and `xfs_quota` were unavailable. The executor denies `socket(AF_UNIX, SOCK_STREAM, 0)` with `EPERM`. A fixture-only C build handles inherited Unix socket pairs inside a private user, mount, PID and network namespace, with `/workspace` inside a chroot. The production build uses real Unix and vsock listeners.

## Observed command results

```text
$ go test -race -v ./internal/runtime
=== RUN   TestMissingCrunNeverStartsHostCommand
--- PASS: TestMissingCrunNeverStartsHostCommand (0.00s)
=== RUN   TestExecutionResponse
--- PASS: TestExecutionResponse (0.00s)
=== RUN   TestTerminalPreservesBytesAfterAcknowledgement
--- PASS: TestTerminalPreservesBytesAfterAcknowledgement (0.00s)
=== RUN   TestSerialBoundedReplay
--- PASS: TestSerialBoundedReplay (0.00s)
PASS
ok  	sbox/internal/runtime	1.022s

$ make guest
mkdir -p bin
cc -std=gnu11 -O2 -Wall -Wextra -Werror -pthread -static -s cmd/sbox-guest/main.c -o bin/sbox-guest
$ stat -c 'Guest size: %s bytes' bin/sbox-guest
Guest size: 823800 bytes
$ ldd bin/sbox-guest
	not a dynamic executable

$ python3 cmd/sbox-guest/testdata/verify.py
PASS inherited Unix socket pairs (socket() restricted) framing and Unicode arguments
PASS 130000-byte full log and 8192/24576-byte preview
PASS timeout and descendant cancellation, guest-only p95 0.68 ms (24 samples)
PASS cancel-before-exec race
PASS binary PTY input and output
PASS symlink target stayed outside the log sink

$ ./deploy/verify-physical.sh
UNAVAILABLE physical gates require host root and SBOX_HARDWARE_DIR on XFS with project quota and reflink
```

The static guest passes the 2.5 MB limit. The cancellation sample measures the guest handler and descendant reaping over inherited Unix socket pairs. End-to-end cascade timing also includes the API, agent abort, real transport and Supervisor state transition.

## Physical host gates

| Gate | Status in this executor | Verification path |
|---|---|---|
| L1 cold P95 ≤ 60 ms | Unavailable | Real crun, user namespaces, cgroups v2, XFS |
| L2 heartbeat P95 ≤ 200 ms | Unavailable | CHV and KVM guest startup |
| L2 restore P95 ≤ 80 ms | Unavailable | Live CHV pause/snapshot/restore, XFS reflink and virtio-fs recreation. Agent session rewind adds control-plane work. |
| Idle CHV and virtiofsd PSS ≤ 45 MB | Unavailable | Sum PSS from every process in the compute cgroup |
| Five concurrent 1 GiB DAX reads ≤ 250 MB | Unavailable | Real shared pmem on L2, optional prepared EROFS benchmark file |
| Interrupt P95 ≤ 50 ms | Release guest-only P95 0.60 ms. REST through Pi and a namespaced Guest P95 4.466 ms over inherited socket pairs. Platform gate unavailable. | Production L1 transport test and application cascade require host setup |
| XFS hard storage limit | Unavailable | Real `fallocate` inside crun crosses 4 GiB project hard limit |
| Confined symlink reads | Guest log sink passed. Production mount gate unavailable. | Real L1 workspace symlink points to a host-only sentinel |
| Offline, mesh, pull-only and audited network policy | Unavailable | Dedicated network namespace, host kernel rules and a prepared network host |
| Target load, control API P99 and control-domain disturbance | Unavailable | Dedicated host required for reproducible end-to-end measurement |

The physical verifier includes real runtime entry points. Its missing-prerequisite exit code is 2. Restore also makes a temporary rollback checkpoint before swapping workspace state. A successful runtime timing does not include external session switching. Workspaces and staged rollback data require shared XFS capacity. See [host deployment](README.md) for the full command and assets.

## Restore failure and cleanup regression checks

`go test -race -v ./internal/runtime` exercised these failure cases without privileged host dependencies.

- A partial file installation restores the original workspace tree.
- An invalid stored workspace is rejected before contacting any virtual machine.
- A dropped Cloud Hypervisor pause acknowledgement triggers a resume attempt.
- A dropped guest unmount acknowledgement triggers an idempotent remount.
- Rollback quiesces every modified VM before replacing the workspace tree.
- A policy change on a retired network link returns an availability error.

The physical L2 suite also injects a rejected session commit after workspace reattachment. It checks guest workspace availability at the commit callback and original file contents after rollback. That test requires a real CHV guest and remains unavailable in this executor. If physical cleanup cannot remove a sandbox bundle, the verifier retains its runtime state, XFS quota and workspace for recovery.
