# Runtime verification

The executor runs as UID 1000 on ext4. `/dev/kvm`, `/dev/vhost-vsock`, `/sys/fs/cgroup`, crun, Cloud Hypervisor, QEMU, virtiofsd and `xfs_quota` were unavailable. The executor denies `socket(AF_UNIX, SOCK_STREAM, 0)` with `EPERM`. The Rust qualification build handles inherited Unix socket pairs inside a private user, mount, PID and network namespace, with `/workspace` inside a chroot. The production build uses Unix and vsock listeners.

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

$ rustc --version
rustc 1.100.1 (20ddd0171 2026-11-25)
$ make guest
cargo build --locked --release --manifest-path "cmd/sbox-guest/Cargo.toml" --target "x86_64-unknown-linux-musl" --target-dir "/workspace/scratch/a79210f47ccd/sbox/cmd/sbox-guest/target/production"
   Compiling sbox-guest v0.1.0 (/workspace/scratch/a79210f47ccd/sbox/cmd/sbox-guest)
    Finished `release` profile [optimized] target(s) in 5.21s
install -D -m 0755 "/workspace/scratch/a79210f47ccd/sbox/cmd/sbox-guest/target/production/x86_64-unknown-linux-musl/release/sbox-guest" bin/sbox-guest
$ stat -c 'Guest size: %s bytes' bin/sbox-guest
Guest size: 582440 bytes
$ ldd bin/sbox-guest
	statically linked
$ bin/sbox-guest --capabilities
static-ipv4

$ cargo test --locked --release --manifest-path cmd/sbox-guest/Cargo.toml --target x86_64-unknown-linux-musl
running 1 test
test socket::tests::vm_address_is_a_lab_peer ... ok

test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.00s

$ python3 cmd/sbox-guest/testdata/verify.py
PASS inherited Unix socket pairs (socket() restricted) framing, malformed frames and Unicode arguments
PASS command environment allowlist and configured proxy URL
PASS 130000-byte full log and 8192/24576-byte preview, including binary receipts
PASS timeout and descendant cancellation, guest-only p95 0.55 ms (24 samples)
PASS cancel-before-exec race and L1 workspace transition rules
PASS binary PTY input and output
PASS terminal cancellation with unread output
PASS symlink target stayed outside the log sink

$ scripts/verify-cloud.py
=== RUN   TestCloudCascade
    cloud_test.go:217: real Pi + REST + Supervisor + guest namespace: n=24 interrupt P95=3.963582ms; budget 429 -> PAUSED and descendant reaped; TLS fixture calls=25
--- PASS: TestCloudCascade (1.14s)
PASS

$ ./deploy/verify-physical.sh
UNAVAILABLE physical gates require host root and SBOX_HARDWARE_DIR on XFS with project quota and reflink
```

ELF inspection confirmed no `PT_INTERP` or `DT_NEEDED` entries. The interrupt sample measures descendant reaping over inherited Unix socket pairs. The cascade sample also exercises the HTTP API, Pi abort and Supervisor state transition. The IPv4 unit test checks the address allowlist. Configuring a VM interface and reaching vsock readiness require the physical gate.

## Physical host gates

| Gate | Status in this executor | Verification path |
|---|---|---|
| L1 cold P95 ≤ 60 ms | Unavailable | Real crun, user namespaces, cgroups v2, XFS |
| L2 heartbeat P95 ≤ 200 ms | Unavailable | CHV and KVM guest startup |
| L2 restore P95 ≤ 80 ms | Unavailable | Live CHV pause/snapshot/restore, XFS reflink and virtio-fs recreation. Agent session rewind adds control-plane work. |
| Idle CHV and virtiofsd PSS ≤ 45 MB | Unavailable | Sum PSS from every process in the compute cgroup |
| Five concurrent 1 GiB DAX reads ≤ 250 MB | Unavailable | Real shared pmem on L2, optional prepared EROFS benchmark file |
| Interrupt P95 ≤ 50 ms | Guest handler P95 0.55 ms. REST through Pi and a namespaced Guest P95 3.964 ms over inherited socket pairs. Platform gate unavailable. | Production L1 transport test and application cascade require host setup |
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
