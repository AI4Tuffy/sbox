#!/usr/bin/env bash
set -euo pipefail

[[ $EUID == 0 ]] || { printf 'SBOX host preparation requires root\n' >&2; exit 1; }
[[ $# = 2 ]] || { printf 'Usage: %s BIN_DIR DATA_DIR\n' "$0" >&2; exit 2; }
repo_dir=$(cd -- "$(dirname -- "$0")" && pwd)
bin_dir=$(realpath "$1")
data_dir=$(realpath "$2")
[[ $(findmnt -n -o FSTYPE -T "$data_dir") == xfs ]] || { printf 'DATA_DIR must be on XFS\n' >&2; exit 1; }
mount_opts=$(findmnt -n -o OPTIONS -T "$data_dir")
[[ ,$mount_opts, == *,prjquota,* || ,$mount_opts, == *,pquota,* ]] || { printf 'XFS requires prjquota\n' >&2; exit 1; }
[[ $(stat -f -c %T /sys/fs/cgroup) == cgroup2fs ]] || { printf 'Host requires cgroups v2\n' >&2; exit 1; }
for name in crun xfs_quota systemctl; do command -v "$name" >/dev/null; done
for name in sboxd sbx sbox-guest; do [[ -x $bin_dir/$name ]]; done
for root in /opt/sbox/rootfs /opt/sbox/agent-rootfs; do
    opts=$(findmnt -n -o OPTIONS -T "$root")
    [[ ,$opts, == *,ro,* ]] || { printf '%s requires a dedicated read-only mount\n' "$root" >&2; exit 1; }
done

probe=$(mktemp -d --tmpdir="$data_dir" .sbox-probe.XXXXXXXX)
trap 'rm -rf -- "$probe"' EXIT
printf 'probe\n' > "$probe/source"
cp --reflink=always "$probe/source" "$probe/copy"
first_cpu=$(awk '/^Cpus_allowed_list:/ {split($2,a,/[,-]/);print a[1]}' /proc/self/status)
all_cpus=$(awk '/^Cpus_allowed_list:/ {print $2}' /proc/self/status)
compute_cpus=$(python3 - "$all_cpus" "$first_cpu" <<'PY'
import sys
first = int(sys.argv[2])
for item in sys.argv[1].split(','):
    limits = [int(n) for n in item.split('-')]
    for n in range(limits[0], limits[-1] + 1):
        if n != first:
            print(n, end=' ')
PY
)
[[ -n $compute_cpus ]] || { printf 'At least two eligible CPUs are required to separate control and compute\n' >&2; exit 1; }

install -d -m 0700 /etc/sbox /opt/sbox/bin "$data_dir/project-ids"
for name in sboxd sbx sbox-guest; do install -m 0755 "$bin_dir/$name" "/opt/sbox/bin/$name"; done
for unit in sbox-control.slice sbox-targets.slice sboxd.service; do install -m 0644 "$repo_dir/$unit" "/etc/systemd/system/$unit"; done
install -d /etc/systemd/system/sbox-control.slice.d /etc/systemd/system/sbox-targets.slice.d
printf '[Slice]\nAllowedCPUs=%s\n' "$first_cpu" > /etc/systemd/system/sbox-control.slice.d/cpus.conf
printf '[Slice]\nAllowedCPUs=%s\n' "$compute_cpus" > /etc/systemd/system/sbox-targets.slice.d/cpus.conf
if [[ ! -e /etc/sbox/runtime.env ]]; then
    if [[ $data_dir != /var/lib/sbox ]]; then
        printf 'Use /var/lib/sbox as the DATA_DIR mountpoint or supply /etc/sbox/runtime.env before starting\n' >&2
    fi
    printf 'SBOX_QUOTA_REGISTRY=%s/project-ids\n' "$data_dir" > /etc/sbox/runtime.env
    chmod 0600 /etc/sbox/runtime.env
fi
systemctl daemon-reload
systemctl start sbox-control.slice sbox-targets.slice
for unit in sbox-control.slice sbox-targets.slice; do
    group=$(systemctl show --property=ControlGroup --value "$unit")
    [[ $group == /sbox.slice/"$unit" ]] || { printf 'Unexpected systemd cgroup %s\n' "$group" >&2; exit 1; }
    printf '+cpu +memory +pids\n' > "/sys/fs/cgroup$group/cgroup.subtree_control"
done
printf 'SBOX host slices prepared on CPU %s and CPUs %s\n' "$first_cpu" "$compute_cpus"
