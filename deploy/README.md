# SBOX host deployment

Use a dedicated Linux x86-64 host with cgroups v2, user and network namespaces, and a writable XFS filesystem mounted with `prjquota` and reflink support. Put the daemon data directory and snapshot destination on the same XFS filesystem. The runtime verifies project quota enforcement and installs a 4 GiB limit plus a 250,000-inode limit per task. XFS can report `EDQUOT` when a project reaches its quota.

L1 and the Agent Box require crun, read-only root filesystems and libseccomp support. L2 requires hardware KVM, Cloud Hypervisor, and Rust virtiofsd 1.15 or a compatible release with namespace and UID translation support. L3 requires KVM, QEMU and `/dev/vhost-vsock`. Use a guest kernel containing the built-in options in `kernel.config`. Cloud Hypervisor uses a compressed L2 kernel at `/opt/sbox/l2-bzImage`, and QEMU uses the general-purpose kernel at `/opt/sbox/bzImage`. The compressed Linux boot path enables kernel address randomization. An explicit `SBOX_KERNEL` path still supports PVH ELF images for compatibility and timed comparison. The base image boots `/sbin/sbox-guest` as PID 1 and mounts the writable workspace over virtio-fs. The optional EROFS runtime image mounts at `/opt/runtimes` over a separate pmem device.

The x86-64 guest profile is `guest-x86_64.defconfig` for upstream Linux 6.8.12. Copy it to `.config` in that kernel tree, run `make olddefconfig`, then `make -j7 CFLAGS_security.o=-Wno-error=missing-prototypes CFLAGS_cpufreq.o=-Wno-error=address bzImage`. Install the resulting `arch/x86/boot/bzImage` as `/opt/sbox/bzImage` for L3. For L2, run `deploy/build-l2-kernel.sh /path/to/linux-source /path/to/new-output` and install that output tree’s `arch/x86/boot/bzImage` as `/opt/sbox/l2-bzImage`. The exception flags apply to two compiler warnings in these kernel sources.

Both x86-64 profiles compile the AMD SRSO mitigation. On an affected CPU, inspect `/sys/devices/system/cpu/vulnerabilities/spec_rstack_overflow` in the host and guest for their current mitigation status. The exact status `Vulnerable: Safe RET, no microcode` means Safe RET protects the kernel, the IBPB-extending microcode is absent, and user-space tasks may remain vulnerable. [Linux SRSO status definitions](https://docs.kernel.org/admin-guide/hw-vuln/srso.html#system-information-and-options)

## Prepare the images and host

Install Rust and Cargo 1.85 or later with the `x86_64-unknown-linux-musl` Rust target before building. `make guest` places the static production executable in `bin/sbox-guest`. The private-namespace fixture uses a separate qualification build with its own launch modes and a single mapped identity.

Operator-supplied rootfs trees must include a shell and the intended toolchain. Place Pi and Claude executables and their dependencies inside the Agent Box rootfs at the paths used by the drivers. The guest receives dedicated UID 1000 and maps only its privileged daemon identity and that task identity onto the host. Reserve host UID and GID 166000 for SBOX.

```bash
make build
sudo install -d /opt/sbox /opt/sbox/rootfs /opt/sbox/agent-rootfs
sudo deploy/build-image.sh base /path/to/base-rootfs /opt/sbox/base.erofs bin/sbox-guest
sudo deploy/build-image.sh agent /path/to/agent-rootfs /opt/sbox/agent.erofs bin/sbox-guest
sudo mount -t erofs -o ro,loop /opt/sbox/base.erofs /opt/sbox/rootfs
sudo mount -t erofs -o ro,loop /opt/sbox/agent.erofs /opt/sbox/agent-rootfs
sudo deploy/prepare-host.sh bin /var/lib/sbox
sudo systemctl start sboxd.service
```

Make both image mounts persistent for service restarts. Keep the static guest file installed in `/opt/sbox/bin` synchronized with the embedded guest in the base image. The service uses `/var/lib/sbox` by default. To use another private, root-owned XFS directory, pass its path as the second argument to `prepare-host.sh`. The installer configures the service mount dependency, daemon data argument and default quota registry for that path. An explicit `SBOX_QUOTA_REGISTRY` in `/etc/sbox/runtime.env` takes precedence. The four host executables, including the stdio MCP server, are installed in `/opt/sbox/bin`. Rootfs assets and runtime binaries are trusted deployment inputs.

To share a versioned runtime tree, arrange its files relative to `/opt/runtimes`, then build and mount its uncompressed EROFS image.

```bash
sudo install -d /opt/sbox/runtimes
sudo deploy/build-image.sh runtimes /path/to/runtimes /opt/sbox/runtimes.erofs
sudo mount -t erofs -o ro,loop /opt/sbox/runtimes.erofs /opt/sbox/runtimes
```

Set `SBOX_RUNTIMES_DIR=/opt/sbox/runtimes` to bind the host's read-only mount into L1. Set `SBOX_RUNTIMES_IMAGE=/opt/sbox/runtimes.erofs` to attach the same bytes as read-only `virtio-pmem` storage to L2 and L3.

Asset and tool paths can be supplied as environment variables in `/etc/sbox/runtime.env`. `SBOX_ROOTFS`, `SBOX_AGENT_ROOTFS`, `SBOX_GUEST`, `SBOX_SBX`, `SBOX_BASE_IMAGE`, `SBOX_KERNEL`, `SBOX_L3_KERNEL`, `SBOX_RUNTIMES_DIR`, and `SBOX_RUNTIMES_IMAGE` select filesystem and kernel assets. `SBOX_CRUN`, `SBOX_CLOUD_HYPERVISOR`, `SBOX_QEMU`, `SBOX_VIRTIOFSD`, and `SBOX_XFS_QUOTA` select locally installed tools. `SBOX_L3_GDB=1` enables a QEMU GDB Unix socket in the privileged node state directory. From the host, use GDB's `target remote /path/to/node/gdb.sock` to attach and `detach` to resume the running guest. The L3 QMP socket follows the same private-path restriction. The physical verifier uses a standard `gdb` binary to check the attach/detach sequence and the following guest heartbeat. [QEMU GDB over a Unix socket](https://www.qemu.org/docs/master/system/gdb.html#using-unix-sockets)

For a volatile provider key, add `LoadCredential=sbox-model-key:/run/sbox-secrets/provider-key` to the service's `[Service]` drop-in. Provision the source from an owner-only tmpfs file or a trusted Unix stream socket under `/run`. systemd hands the credential to the service on startup and again after restart. The daemon prefers this credential and still accepts `SBOX_MODEL_KEY` from existing process managers. Put asset paths and model names in `runtime.env`. Keep the provider key with the volatile credential source. [systemd credentials](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html#Credentials)

`prepare-host.sh` assigns SBOX control and compute slices disjoint CPU sets. The control slice also gives the daemon and Agent Boxes separate memory scheduling from compute. Other host services may still use those CPUs. On a dedicated benchmark system, account for any unrelated service activity in the measurements.

## Verification

```bash
sudo env SBOX_HARDWARE_DIR=/var/lib/sbox SBOX_NETWORK_ENABLED=1 \
  SBOX_HARDWARE_DAX_IMAGE=/opt/sbox/runtimes.erofs \
  SBOX_HARDWARE_DAX_FILE=/opt/runtimes/benchmark-1g.bin deploy/verify-physical.sh
```

The verifier calls the runtime start, exec, cancel, snapshot, restore, and quota paths. It uses transient task IDs, isolated workspaces, bounded commands and explicit cleanup. The optional DAX run requires an operator-prepared 1 GiB file inside the runtime EROFS image. Use a dedicated host when measuring `MemAvailable`. The verifier exits with code 2 when prerequisites block a gate. The workbench acceptance script covers the HTTP, agent and browser layers.

The physical verifier checks the live guest’s KASLR flag during ordinary boot and during the separately traced boot. To time a matching legacy PVH ELF alongside the production bzImage, pass its path with `SBOX_HARDWARE_L2_PVH_ELF`. When qualifying a legacy PVH ELF as the primary kernel, `SBOX_HARDWARE_EXPECT_KASLR=false` explicitly grades its disabled state. `SBOX_HARDWARE_L2_LZ4` supplies an LZ4 bzImage compiled from the same kernel profile for an alternating timing and idle-memory comparison with the default gzip image. The comparison requires KASLR on both compressed images.

Upstream references

- [Cloud Hypervisor API and VSOCK](https://github.com/cloud-hypervisor/cloud-hypervisor/tree/main/docs)
- [Cloud Hypervisor snapshot and restore](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/main/docs/snapshot_restore.md)
- [QEMU invocation](https://www.qemu.org/docs/master/system/invocation.html)
- [virtiofsd namespace and UID mapping options](https://gitlab.com/virtio-fs/virtiofsd)

## Network and failure measurements

On a dedicated host, set `SBOX_QUALIFY_TASK_WORKLOADS=1` when running `scripts/verify_acceptance.sh --all` to provision two disposable L1 nodes, a real Pi session and a local TLS model fixture. The check requires systemd, OpenSSL and iperf 2. It measures REST interrupt latency, CPU and packet load, PID-limit isolation, and target OOM recovery. It reports the actual packet rate observed at the bridge. The DAX image override above applies only to the five-reader test.

Use `SBOX_NETWORK_ENABLED=1` for the network physical tests. The guest qualification image needs Python 3, curl, ping, dd, fallocate, sh and the usual filesystem utilities. A canary test supplies a throwaway model key to the host environment, sends its digest to the guest auditors and scans readable regular files, process environments and command lines. Mounted virtual kernel state and live device nodes are excluded. Capture matches return failure without echoing file contents or the key.

For a loaded API run, point `SBOX_LOAD_NETNS`, `SBOX_LOAD_IFACE` and `SBOX_LOAD_CGROUP` at the actual task network and compute cgroup. Set `SBOX_URL` and `SBOX_ADMIN_TOKEN` for the running service, then run `scripts/verify-loaded-api.py` while the designated CPU and RX packet workload runs. It validates measured CPU usage and PPS before grading latency.

For a target limit event, set `SBOX_OBSERVE_TARGET`, `SBOX_OBSERVE_AGENT` and `SBOX_OBSERVE_CONTROL` to their cgroup paths. Run `scripts/verify-isolation-window.py` during a bounded, operator-controlled exercise. It reads `memory.events`, `pids.events`, `cpu.stat` and `memory.current`, verifies control process survival, and reports a missing event as unavailable. Device-accurate traffic generation, external-interface packet capture and vendor invoicing are separate host operations.

## Run the full qualification on an installed host

Build the optional iperf3 qualification binary once as the checkout owner with `deploy/build-qualification-iperf.sh`. Install ethtool on the host. The load test uses 32 fixed pairs of task-local endpoints, a bounded 17-second workload, and independent Linux receiver and nftables counters. It validates the bridge and namespaces, records capture on every default uplink, and charges every sender and receiver to its node cgroup. A packaged iperf2 also works.

Use the same resolved runtime paths and systemd slices as the running daemon. Supply only the environment variables required by the deployment. The XFS quota, CPU, network and memory thresholds are enforced by the verifier.

```sh
set -a
. /etc/sbox/runtime.env
set +a
export SBOX_HARDWARE_DIR=/var/lib/sbox SBOX_QUALIFY_TASK_WORKLOADS=1
export SBOX_HARDWARE_DAX_IMAGE=/opt/sbox/runtimes.erofs
export SBOX_HARDWARE_DAX_FILE=/opt/runtimes/benchmark-1g.bin
scripts/verify_acceptance.sh --all
```

## Host configuration and TLS

Set `SBOX_CONTROL_CPU` and `SBOX_TARGETS_MEMORY_MAX` in the installer's environment before running `prepare-host.sh`. The default control CPU is the first eligible nonzero CPU. Target memory defaults to 70%. The daemon defaults to `127.0.0.1:8173`. To serve a private network directly, pass `-listen 0.0.0.0:8173` to `sboxd` and open the VM's IPv4 address in the browser. The workbench uses the same access token on every interface. A Caddy site can terminate TLS and proxy HTTP and WebSocket upgrades using the same listener.

```caddyfile
sbox.example.org {
    reverse_proxy 127.0.0.1:8173
}
```

Put a task instruction template path in `SBOX_INSTRUCTIONS_TEMPLATE`. The host renders a Go text template against the task and binds the resulting file read-only at both instruction paths. A named L3 kernel uses a trusted absolute host path in `SBOX_L3_PROFILE_<name>` and a node's `kernel_profile`. Host debug access uses the existing private Unix socket. Configure `SBOX_SNAPSHOT_RETENTION_DAYS` for the desired retention period.

Additional model rates can be supplied as a JSON array in `SBOX_MODEL_TARIFFS`. Each entry uses `Model` and `MaxInput`. Supply all four rates `Input`, `Cached`, `CacheWrite` and `Output` for currency budgets. Omitted rates enable token-only accounting. An explicit zero records a known free rate.

For live provider qualification, set `SBOX_QUALIFY_PROVIDER_MODEL` to the authorized model and run `scripts/verify_acceptance.sh --all` on the service host. The verifier checks the active service model before sending a turn and reads the local admin token. It retains the qualification task and releases its compute nodes. The operator can inspect its receipt and checkpoint in the workbench.

For an upgrade, rebuild the base from the mounted compute image using `deploy/build-image.sh base /opt/sbox/rootfs /path/to/compute.erofs bin/sbox-guest`. The separate agent rootfs supplies the agent CLIs.
