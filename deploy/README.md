# SBOX host deployment

Use a dedicated Linux x86-64 host with cgroups v2, user and network namespaces, and a writable XFS filesystem mounted with `prjquota` and reflink support. Put the daemon data directory and snapshot destination on the same XFS filesystem. The runtime verifies project quota enforcement and installs a 4 GiB limit plus a 250,000-inode limit per task. XFS can report `EDQUOT` when a project reaches its quota.

L1 and the Agent Box require crun, read-only root filesystems and libseccomp support. L2 requires hardware KVM, Cloud Hypervisor, and the Rust virtiofsd with namespace and UID mapping support. L3 requires KVM, QEMU and `/dev/vhost-vsock`. Use a guest kernel containing the built-in options in `kernel.config`. Cloud Hypervisor uses the kernel's `vmlinux`, while QEMU uses `arch/x86/boot/bzImage`. The base image boots `/sbin/sbox-guest` as PID 1 and mounts the writable workspace over virtio-fs. The optional EROFS runtime image mounts at `/opt/runtimes` over a separate pmem device.

## Prepare the images and host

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

Make both image mounts persistent for service restarts. Keep the static guest file installed in `/opt/sbox/bin` synchronized with the embedded guest in the base image. The service uses `/var/lib/sbox` by default. Set the corresponding `-data` flag and mount dependency in a systemd override when relocating it. Rootfs assets and runtime binaries are trusted deployment inputs.

Asset and tool paths can be supplied as environment variables in `/etc/sbox/runtime.env`. `SBOX_ROOTFS`, `SBOX_AGENT_ROOTFS`, `SBOX_GUEST`, `SBOX_SBX`, `SBOX_BASE_IMAGE`, `SBOX_KERNEL`, `SBOX_L3_KERNEL`, `SBOX_RUNTIMES_DIR`, and `SBOX_RUNTIMES_IMAGE` select filesystem and kernel assets. `SBOX_CRUN`, `SBOX_CLOUD_HYPERVISOR`, `SBOX_QEMU`, `SBOX_VIRTIOFSD`, and `SBOX_XFS_QUOTA` select locally installed tools. `SBOX_L3_GDB=1` enables a QEMU GDB Unix socket in the privileged node state directory. The L3 QMP socket follows the same restriction.

`prepare-host.sh` assigns SBOX control and compute slices disjoint CPU sets. The control slice also gives the daemon and Agent Boxes separate memory scheduling from compute. Other host services may still use those CPUs. On a dedicated benchmark system, account for any unrelated service activity in the measurements.

## Verification

```bash
sudo env SBOX_HARDWARE_DIR=/var/lib/sbox \
  SBOX_HARDWARE_DAX_FILE=/opt/runtimes/benchmark-1g.bin deploy/verify-physical.sh
```

The verifier calls the runtime start, exec, cancel, snapshot, restore, and quota paths. It uses transient task IDs, isolated workspaces, bounded commands and explicit cleanup. The optional DAX run requires an operator-prepared 1 GiB file inside the runtime EROFS image. Use a dedicated host when measuring `MemAvailable`. The verifier exits with code 2 when prerequisites block a gate. The workbench acceptance script covers the HTTP, agent and browser layers.

Upstream references

- [Cloud Hypervisor API and VSOCK](https://github.com/cloud-hypervisor/cloud-hypervisor/tree/main/docs)
- [Cloud Hypervisor snapshot and restore](https://github.com/cloud-hypervisor/cloud-hypervisor/blob/main/docs/snapshot_restore.md)
- [QEMU invocation](https://www.qemu.org/docs/master/system/invocation.html)
- [virtiofsd namespace and UID mapping options](https://gitlab.com/virtio-fs/virtiofsd)
