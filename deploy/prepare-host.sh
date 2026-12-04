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
for name in sboxd sbx sbox-guest sbox-mcp; do [[ -x $bin_dir/$name ]]; done
for root in /opt/sbox/rootfs /opt/sbox/agent-rootfs; do
    opts=$(findmnt -n -o OPTIONS -T "$root")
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
