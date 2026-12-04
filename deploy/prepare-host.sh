#!/usr/bin/env bash
set -euo pipefail

repo_dir=$(cd -- "$(dirname -- "$0")" && pwd)

usage() {
    cat >&2 <<EOF
Usage:
  $0 --check
  $0 BIN_DIR DATA_DIR
EOF
    exit 2
}

check_cmd() {
    local bin=$1
    if command -v "$bin" >/dev/null 2>&1; then
        command -v "$bin"
        return 0
    fi
    return 1
}

check_virtiofsd_translate() {
    local bin=$1
    "$bin" --help 2>&1 | grep -q -- '--translate-uid'
}

report_host_readiness() {
    local strict_core=${1:-1}
    local crun_bin=${SBOX_CRUN:-crun}
    local chv_bin=${SBOX_CLOUD_HYPERVISOR:-cloud-hypervisor}
    local vfsd_bin=${SBOX_VIRTIOFSD:-virtiofsd}
    local qemu_bin=${SBOX_QEMU:-qemu-system-x86_64}
    local xfs_bin=${SBOX_XFS_QUOTA:-xfs_quota}
    local rootfs=${SBOX_ROOTFS:-/opt/sbox/rootfs}
    local agent_rootfs=${SBOX_AGENT_ROOTFS:-/opt/sbox/agent-rootfs}
    local base_image=${SBOX_BASE_IMAGE:-/opt/sbox/base.erofs}
    local l2_kernel=${SBOX_KERNEL:-/opt/sbox/l2-bzImage}
    local l3_kernel=${SBOX_L3_KERNEL:-/opt/sbox/bzImage}

    local core_missing=0
    local l2_missing=0
    local l3_missing=0
    local net_missing=0
    local path

    printf '== Core & L1 / Agent Box ==\n'
    if [[ $(stat -f -c %T /sys/fs/cgroup 2>/dev/null || true) == cgroup2fs ]]; then
        printf '  [OK]   cgroups v2 (/sys/fs/cgroup)\n'
    else
        printf '  [MISS] cgroups v2 (/sys/fs/cgroup is not cgroup2fs)\n'
        core_missing=1
    fi

    for item in \
        "crun:$crun_bin:crun" \
        "xfs_quota:$xfs_bin:xfsprogs" \
        "mkfs.erofs:mkfs.erofs:erofs-utils" \
        "unshare:unshare:util-linux" \
        "findmnt:findmnt:util-linux" \
        "systemctl:systemctl:systemd" \
        "python3:python3:python3"; do
        IFS=: read -r label bin pkg <<<"$item"
        if path=$(check_cmd "$bin"); then
            printf '  [OK]   %-18s -> %s\n' "$label" "$path"
        else
            printf '  [MISS] %-18s (install package: %s)\n' "$label" "$pkg"
            core_missing=1
        fi
    done

    printf '== L2 (Cloud Hypervisor + virtiofsd) ==\n'
    if path=$(check_cmd "$chv_bin"); then
        printf '  [OK]   %-18s -> %s\n' "cloud-hypervisor" "$path"
    else
        printf '  [WARN] %-18s (missing; required for L2)\n' "$chv_bin"
        l2_missing=1
    fi
    if path=$(check_cmd "$vfsd_bin"); then
        if check_virtiofsd_translate "$path"; then
            printf '  [OK]   %-18s -> %s (--translate-uid supported)\n' "virtiofsd" "$path"
        else
            printf '  [WARN] %-18s -> %s (missing --translate-uid; need Rust virtiofsd >= 1.15)\n' "virtiofsd" "$path"
            l2_missing=1
            l3_missing=1
        fi
    else
        printf '  [WARN] %-18s (missing; need Rust virtiofsd >= 1.15 for L2/L3)\n' "$vfsd_bin"
        l2_missing=1
        l3_missing=1
    fi
    if [[ -c /dev/kvm ]]; then
        printf '  [OK]   %-18s -> /dev/kvm\n' "kvm"
    else
        printf '  [WARN] %-18s (/dev/kvm absent; load kvm module / enable hardware virtualization)\n' "kvm"
        l2_missing=1
        l3_missing=1
    fi

    printf '== L3 (QEMU + custom kernel + GDB) ==\n'
    if path=$(check_cmd "$qemu_bin"); then
        printf '  [OK]   %-18s -> %s\n' "qemu-system-x86_64" "$path"
    else
        printf '  [WARN] %-18s (missing; install package: qemu-system-x86)\n' "$qemu_bin"
        l3_missing=1
    fi
    if [[ -c /dev/vhost-vsock ]]; then
        printf '  [OK]   %-18s -> /dev/vhost-vsock\n' "vhost-vsock"
    else
        printf '  [WARN] %-18s (/dev/vhost-vsock absent; run: sudo modprobe vhost_vsock)\n' "vhost-vsock"
        l3_missing=1
    fi
    if path=$(check_cmd gdb); then
        printf '  [OK]   %-18s -> %s (optional, for SBOX_L3_GDB=1)\n' "gdb" "$path"
    else
        printf '  [INFO] %-18s (optional; install package gdb if using SBOX_L3_GDB=1)\n' "gdb"
    fi

    printf '== Task Networking (SBOX_NETWORK_ENABLED=1) ==\n'
    for item in \
        "ip:ip:iproute2" \
        "bridge:bridge:iproute2" \
        "tc:tc:iproute2" \
        "ss:ss:iproute2" \
        "nft:nft:nftables" \
        "socat:socat:socat"; do
        IFS=: read -r label bin pkg <<<"$item"
        if path=$(check_cmd "$bin"); then
            printf '  [OK]   %-18s -> %s\n' "$label" "$path"
        else
            printf '  [WARN] %-18s (install package: %s)\n' "$label" "$pkg"
            net_missing=1
        fi
    done

    printf '== Host Assets & L3 Profiles (informational) ==\n'
    for item in \
        "rootfs:$rootfs:dir" \
        "agent-rootfs:$agent_rootfs:dir" \
        "base-image:$base_image:file" \
        "l2-kernel:$l2_kernel:file" \
        "l3-kernel:$l3_kernel:file"; do
        IFS=: read -r label asset kind <<<"$item"
        if [[ $kind == dir && -d $asset ]]; then
            opts=$(findmnt -n -o OPTIONS -T "$asset" 2>/dev/null || true)
            if [[ ,$opts, == *,ro,* ]]; then
                printf '  [OK]   %-18s -> %s (ro)\n' "$label" "$asset"
            else
                printf '  [INFO] %-18s -> %s (not mounted read-only yet)\n' "$label" "$asset"
            fi
        elif [[ $kind == file && -f $asset ]]; then
            printf '  [OK]   %-18s -> %s\n' "$label" "$asset"
        else
            printf '  [INFO] %-18s -> %s (not present yet)\n' "$label" "$asset"
        fi
    done

    while IFS='=' read -r k v; do
        [[ $k == SBOX_L3_PROFILE_* ]] || continue
        if [[ $v == /* && -f $v ]]; then
            printf '  [OK]   %-18s -> %s\n' "$k" "$v"
        else
            printf '  [WARN] %-18s -> %s (must be an existing absolute file path)\n' "$k" "$v"
            l3_missing=1
        fi
    done < <(env)

    printf '== Summary ==\n'
    printf '  L1/Core: %s | L2: %s | L3: %s | Network: %s\n' \
        "$( ((core_missing == 0)) && echo ready || echo missing-deps )" \
        "$( ((core_missing == 0 && l2_missing == 0)) && echo ready || echo incomplete )" \
        "$( ((core_missing == 0 && l3_missing == 0)) && echo ready || echo incomplete )" \
        "$( ((net_missing == 0)) && echo ready || echo incomplete )"

    if (( strict_core && core_missing )); then
        return 1
    fi
    return 0
}

if [[ ${1:-} == --check ]]; then
    [[ $# == 1 ]] || usage
    report_host_readiness 1
    exit $?
fi
if [[ ${1:-} == -h || ${1:-} == --help ]]; then
    usage
fi

[[ $EUID == 0 ]] || { printf 'SBOX host preparation requires root\n' >&2; exit 1; }
[[ $# == 2 ]] || usage
bin_dir=$(realpath "$1")
data_dir=$(realpath "$2")

crun_bin=${SBOX_CRUN:-crun}
xfs_bin=${SBOX_XFS_QUOTA:-xfs_quota}
rootfs=${SBOX_ROOTFS:-/opt/sbox/rootfs}
agent_rootfs=${SBOX_AGENT_ROOTFS:-/opt/sbox/agent-rootfs}

[[ $(findmnt -n -o FSTYPE -T "$data_dir") == xfs ]] || { printf 'DATA_DIR must be on XFS\n' >&2; exit 1; }
mount_opts=$(findmnt -n -o OPTIONS -T "$data_dir")
[[ ,$mount_opts, == *,prjquota,* || ,$mount_opts, == *,pquota,* ]] || { printf 'XFS requires prjquota\n' >&2; exit 1; }
[[ $(stat -f -c %T /sys/fs/cgroup) == cgroup2fs ]] || { printf 'Host requires cgroups v2\n' >&2; exit 1; }

for name in "$crun_bin" "$xfs_bin" systemctl findmnt python3 unshare; do
    command -v "$name" >/dev/null 2>&1 || { printf 'Missing required host tool: %s\n' "$name" >&2; exit 1; }
done
for name in sboxd sbx sbox-guest sbox-mcp; do
    [[ -x $bin_dir/$name ]] || { printf 'Missing executable in BIN_DIR: %s/%s\n' "$bin_dir" "$name" >&2; exit 1; }
done
for root in "$rootfs" "$agent_rootfs"; do
    [[ -d $root ]] || { printf 'Missing rootfs mountpoint: %s\n' "$root" >&2; exit 1; }
    opts=$(findmnt -n -o OPTIONS -T "$root" 2>/dev/null || true)
    [[ ,$opts, == *,ro,* ]] || { printf '%s requires a dedicated read-only mount\n' "$root" >&2; exit 1; }
done

if [[ $data_dir != /var/lib/sbox ]]; then
    python3 - "$data_dir" <<'PRIVATE'
import os, sys
info = os.stat(sys.argv[1])
if info.st_uid != 0 or info.st_mode & 0o077:
    sys.exit("The selected daemon data directory must be root-owned and private (0700)")
PRIVATE
fi

probe=$(mktemp -d --tmpdir="$data_dir" .sbox-probe.XXXXXXXX)
trap 'rm -rf -- "$probe"' EXIT
printf 'probe\n' > "$probe/source"
cp --reflink=always "$probe/source" "$probe/copy"
control_cpu=$(python3 - "${SBOX_CONTROL_CPU:-}" <<'PY'
import os, sys
cpus = sorted(os.sched_getaffinity(0))
if len(cpus) < 2:
    sys.exit("At least two eligible CPUs are required")
chosen = int(sys.argv[1]) if sys.argv[1] else next(cpu for cpu in cpus if cpu != 0)
if chosen not in cpus:
    sys.exit("SBOX_CONTROL_CPU is outside the allowed CPU set")
print(chosen)
PY
)
compute_cpus=$(python3 - "$control_cpu" <<'PY'
import os, sys
print(" ".join(map(str, sorted(os.sched_getaffinity(0) - {int(sys.argv[1])}))))
PY
)
target_memory=${SBOX_TARGETS_MEMORY_MAX:-70%}
[[ $target_memory =~ ^([1-9][0-9]*[KMGT]?|[1-9][0-9]?%|100%|infinity)$ ]] || { echo "Invalid SBOX_TARGETS_MEMORY_MAX" >&2; exit 1; }

install -d -m 0700 /etc/sbox /opt/sbox/bin "$data_dir/project-ids"
for name in sboxd sbx sbox-guest sbox-mcp; do install -m 0755 "$bin_dir/$name" "/opt/sbox/bin/$name"; done
for unit in sbox-control.slice sbox-targets.slice sboxd.service; do install -m 0644 "$repo_dir/$unit" "/etc/systemd/system/$unit"; done
install -d /etc/systemd/system/sbox-control.slice.d /etc/systemd/system/sbox-targets.slice.d
printf '[Slice]\nAllowedCPUs=%s\n' "$control_cpu" > /etc/systemd/system/sbox-control.slice.d/cpus.conf
printf '[Slice]\nAllowedCPUs=%s\nMemoryMax=%s\n' "$compute_cpus" "$target_memory" > /etc/systemd/system/sbox-targets.slice.d/cpus.conf
# The daemon validates and locks the exact XFS directory the installer probed.
# Encode path words for the unit parser; ExecStart also expands dollars.
python3 - "$data_dir" > "$probe/data-path.conf" <<'UNIT'
import os, sys
data = sys.argv[1]
def word(value):
    chars = []
    for c in os.fsencode(value):
        if c == ord("%"):
            chars.append("%%")
        elif 33 <= c <= 126 and chr(c) not in ('"', chr(92)):
            chars.append(chr(c))
        else:
            chars.append("\\x%02x" % c)
    return '"' + "".join(chars) + '"'
print("[Unit]")
print("RequiresMountsFor=" + word(data))
print("[Service]")
print("Environment=" + word("SBOX_QUOTA_REGISTRY=" + data + "/project-ids"))
print("ExecStart=")
print("ExecStart=/opt/sbox/bin/sboxd -data " + word(data.replace("$", "$$")))
UNIT
install -d /etc/systemd/system/sboxd.service.d
install -m 0644 "$probe/data-path.conf" /etc/systemd/system/sboxd.service.d/20-sbox-data.conf
if [[ ! -e /etc/sbox/runtime.env ]]; then
    (umask 077; : > /etc/sbox/runtime.env)
fi
systemctl daemon-reload
systemctl start sbox-control.slice sbox-targets.slice
for unit in sbox-control.slice sbox-targets.slice; do
    group=$(systemctl show --property=ControlGroup --value "$unit")
    [[ $group == /sbox.slice/"$unit" ]] || { printf 'Unexpected systemd cgroup %s\n' "$group" >&2; exit 1; }
    printf '+cpu +memory +pids\n' > "/sys/fs/cgroup$group/cgroup.subtree_control"
done
printf 'SBOX host slices prepared on CPU %s and CPUs %s\n' "$control_cpu" "$compute_cpus"
report_host_readiness 0
