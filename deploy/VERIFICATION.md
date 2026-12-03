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

## Hosted KVM boot evidence

The hosted qualification used disposable Ubuntu runners with a working KVM device, Cloud Hypervisor, an EROFS image containing the identical locally built Rust guest, and a temporary XFS filesystem. Each comparison alternated gzip and LZ4 on one runner, with 20 new VMs per compressor. The cold gate uses 200 ms P95 and the immediate idle-memory gate uses 45,000,000 bytes.

| Run | Gzip cold P95 | LZ4 cold P95 | Peak immediate PSS, gzip / LZ4 | Evidence |
|---|---:|---:|---:|---|
| `98dfddc` | 360.763 ms | 326.452 ms | 44,477,440 / 46,599,168 bytes | [Hosted job](https://github.com/AI4Tuffy/sbox/actions/runs/47188383241/job/144546683248) |
| `204b917` | 299.076 ms | 273.968 ms | 44,476,416 / 46,656,512 bytes | [Hosted job](https://github.com/AI4Tuffy/sbox/actions/runs/47190802572/job/144555449895) |
| `dc288bc` | 363.100 ms | 336.511 ms | 44,465,152 / 46,582,784 bytes | [Hosted job](https://github.com/AI4Tuffy/sbox/actions/runs/47191825585/job/144559111094) |
| `02737390` | 348.967 ms | 319.831 ms | 44,533,760 / 46,585,856 bytes | [Hosted job](https://github.com/AI4Tuffy/sbox/actions/runs/47198316596/job/144582569490) |
| `707c1395` | 223.630 ms | 196.518 ms | 44,581,888 / 46,711,808 bytes | [Hosted job](https://github.com/AI4Tuffy/sbox/actions/runs/47199432491/job/144586603081) |

In `204b917`, ordinary guest execution reported KASLR enabled on both compressed kernels and disabled on the legacy PVH ELF. The default gzip image measured 236.356 ms P95 outside the paired comparison. The guest reported `Vulnerable: Safe RET, no microcode` on this runner. Safe RET was active, and the guest reported that IBPB-extending microcode was missing. [Hosted job](https://github.com/AI4Tuffy/sbox/actions/runs/47190802572/job/144555449895)

The early Rust trace failed with PID 1 SIGSEGV after the EROFS mount. The `dc288bc` runner completed the kernel-initcall-only diagnostic and isolated the failure to the Guest diagnostic path. The boot report now runs a separate collector process on a host request after an ordinary Guest heartbeat. The current x86-64 guest passed the local static ELF and inherited-socket checks at 619,304 bytes. [Hosted diagnostic split](https://github.com/AI4Tuffy/sbox/actions/runs/47191825585/job/144559111094)

In `02737390`, the post-heartbeat reports completed on real KVM for the protected gzip and LZ4 images and the legacy ELF. Each combined report returned eight named initcalls and the actual KASLR state. The separately sampled steady PSS after 2.5 s was 44,431,360 bytes for gzip and 46,630,912 bytes for LZ4. The ordinary default gzip image reached 273.386 ms cold P95. [Hosted diagnostic and idle-memory measurements](https://github.com/AI4Tuffy/sbox/actions/runs/47198316596/job/144582569490)

In `707c1395`, the protected compressed kernels again completed the reports. The default gzip image measured 235.381 ms cold P95. With free-page reporting enabled, steady PSS after 2.5 s was 37,511,168 bytes for gzip and 37,528,576 bytes for LZ4. The immediate LZ4 peak exceeded 45,000,000 bytes. The native runtime restore measured 79.764 ms P95 with post-restore cgroup PSS at 40,033,280 bytes. [Hosted boot, memory and runtime-restore measurements](https://github.com/AI4Tuffy/sbox/actions/runs/47199432491/job/144586603081)

The size-optimized comparison in `793f5b4b` retained KASLR on both compressed images. The paired gzip and LZ4 images measured 346.741 and 322.746 ms cold P95, with peak immediate PSS of 40,172,544 and 41,864,192 bytes respectively. Both stayed within the memory limit and exceeded the cold-start time limit. [Hosted size-optimized comparison](https://github.com/AI4Tuffy/sbox/actions/runs/47200407649/job/144590144448)

## Restore failure and cleanup regression checks

`go test -race -v ./internal/runtime` exercised these failure cases without privileged host dependencies.

- A partial file installation restores the original workspace tree.
- An invalid stored workspace is rejected before contacting any virtual machine.
- A dropped Cloud Hypervisor pause acknowledgement triggers a resume attempt.
- A dropped guest unmount acknowledgement triggers an idempotent remount.
- Rollback quiesces every modified VM before replacing the workspace tree.
- A policy change on a retired network link returns an availability error.

The physical L2 suite also injects a rejected session commit after workspace reattachment. It checks guest workspace availability at the commit callback and original file contents after rollback. That test requires a real CHV guest and remains unavailable in this executor. If physical cleanup cannot remove a sandbox bundle, the verifier retains its runtime state, XFS quota and workspace for recovery.

In hosted KVM run `6a793118`, `MixedDiskRestore` reattached both legacy unplugged/anonymous and native protocol/file-backed checkpoints in both directions. For each direction, a rejected callback preserved the prior workspace and random tmpfs pages, and the committed branch supported guest-to-host and host-to-guest workspace I/O and a renewed checkpoint. `NativeParkedGroup` resumed the same two original VMs after rejection, preserving both RAM payloads and their distinct read-only and writable source policies. A later commit restored both nodes. [Hosted mixed-format and parked-group results](https://github.com/AI4Tuffy/sbox/actions/runs/47201020923/job/144592364771)

The same runner verified that L3 GDB is disabled by default. With debugging enabled, GDB 15 attached to the private Unix socket and detached in batch mode, after which the Guest answered its heartbeat. The exercised workspace could not see the socket. The runner also completed 20 L3 boots using the runtime EROFS image, and five concurrent L2 readers of its 1 GiB fixture reduced host `MemAvailable` by 17,723,392 bytes at peak. [Hosted L3 debug and shared image results](https://github.com/AI4Tuffy/sbox/actions/runs/47201020923/job/144592364771)

Final listener build on this revision: x86-64 musl Guest 643,880 bytes, AArch64 musl Guest 570,208 bytes. The x86-64 ELF has neither INTERP nor NEEDED; the AArch64 release was cross-built and identified as a stripped statically linked ELF. See [the current verification report](../verification/STAGE-3.md) for later runtime and browser measurements.
