#!/usr/bin/env bash
set -euo pipefail

if [[ ${GITHUB_ACTIONS:-} != true || ${RUNNER_ENVIRONMENT:-} != github-hosted || ${RUNNER_OS:-} != Linux || ! -d ${RUNNER_TEMP:-} ]]; then
    printf 'UNAVAILABLE this verifier requires a disposable GitHub-hosted Ubuntu runner\n' >&2
    exit 2
fi
if [[ $(uname -m) != x86_64 ]]; then
    printf 'UNAVAILABLE host must be x86-64\n' >&2
    exit 2
fi
repo=$(cd -- "$(dirname -- "$0")/.." && pwd)
runner_temp=$(realpath -- "$RUNNER_TEMP")
evidence=$(realpath -m -- "${SBOX_QUALIFY_EVIDENCE:-$runner_temp/sbox-qualification-evidence}")
[[ $evidence == "$runner_temp/"* ]] || { printf 'Evidence directory must be inside RUNNER_TEMP\n' >&2; exit 1; }

preflight() {
    local base=true kvm=false vsock=false loop probe cpu fs
    printf 'Runner architecture: %s\nKernel: %s\n' "$(uname -m)" "$(uname -sr)"
    sed -n '/^PRETTY_NAME=/p' /etc/os-release
    printf 'Logical CPUs: %s\n' "$(nproc)"
    df -h -- "$runner_temp"
    if ! sudo -n true; then
        printf 'UNAVAILABLE passwordless sudo\n'
        base=false
    fi
    if [[ $(stat -f -c %T /sys/fs/cgroup 2>/dev/null || true) == cgroup2fs ]] &&
        grep -qw cpu /sys/fs/cgroup/cgroup.controllers &&
        grep -qw memory /sys/fs/cgroup/cgroup.controllers &&
        grep -qw pids /sys/fs/cgroup/cgroup.controllers; then
        printf 'AVAILABLE cgroups v2 CPU, memory and PID controllers\n'
    else
        printf 'UNAVAILABLE cgroups v2 CPU, memory and PID controllers\n'
        base=false
    fi
    if sudo -n unshare --mount --net true; then
        printf 'AVAILABLE mount and network namespaces\n'
    else
        printf 'UNAVAILABLE mount or network namespace creation\n'
        base=false
    fi
    for fs in xfs erofs; do
        if ! grep -qw "$fs" /proc/filesystems; then sudo -n modprobe "$fs" || true; fi
        if grep -qw "$fs" /proc/filesystems; then
            printf 'AVAILABLE %s filesystem driver\n' "$fs"
        else
            printf 'UNAVAILABLE %s filesystem driver\n' "$fs"
            base=false
        fi
    done
    if [[ ! -c /dev/loop-control ]]; then sudo -n modprobe loop || true; fi
    probe=$(mktemp --tmpdir="$runner_temp" sbox-loop-probe.XXXXXXXX)
    truncate -s 4M "$probe"
    if loop=$(sudo -n losetup --find --show -- "$probe"); then
        if sudo -n losetup --detach -- "$loop"; then
            printf 'AVAILABLE temporary loop backing file (%s)\n' "$loop"
            rm -f -- "$probe"
        else
            printf 'UNAVAILABLE temporary loop detachment (%s)\n' "$loop"
            base=false
        fi
    else
        printf 'UNAVAILABLE temporary loop setup\n'
        rm -f -- "$probe"
        base=false
    fi
    if [[ ! -c /dev/kvm ]]; then
        cpu=$(awk '/^vendor_id:/ {print $3; exit}' /proc/cpuinfo)
        case $cpu in
            GenuineIntel) sudo -n modprobe kvm_intel || true ;;
            AuthenticAMD) sudo -n modprobe kvm_amd || true ;;
        esac
    fi
    if sudo -n python3 - <<'PY'
import fcntl
import os

try:
    cap = os.open('/dev/kvm', os.O_RDWR | os.O_CLOEXEC)
    try:
        version = fcntl.ioctl(cap, 0xAE00, 0)
        if version != 12:
            raise RuntimeError(f'unexpected KVM API version {version}')
        vm = fcntl.ioctl(cap, 0xAE01, 0)
        os.close(vm)
    finally:
        os.close(cap)
except (OSError, RuntimeError) as exc:
    raise SystemExit(f'UNAVAILABLE KVM: {exc}') from None
print(f'AVAILABLE KVM API {version}; empty VM created and closed')
PY
    then kvm=true; fi
    if [[ ! -c /dev/vhost-vsock ]]; then sudo -n modprobe vhost_vsock || true; fi
    if sudo -n python3 - <<'PY'
import os

try:
    os.close(os.open('/dev/vhost-vsock', os.O_RDWR | os.O_CLOEXEC))
except OSError as exc:
    raise SystemExit(f'UNAVAILABLE vhost-vsock: {exc}') from None
print('AVAILABLE vhost-vsock character device')
PY
    then vsock=true; fi
    if [[ $base != true ]]; then
        printf 'UNAVAILABLE physical suite prerequisites; full provisioning skipped\n'
    fi
    if [[ $kvm != true ]]; then
        printf 'UNAVAILABLE L2 and L3 hardware virtualization\n'
    elif [[ $vsock != true ]]; then
        printf 'UNAVAILABLE L3 hardware guest transport\n'
    fi
    printf 'base=%s\nkvm=%s\nvsock=%s\n' "$base" "$kvm" "$vsock" > "$evidence/preflight-status.txt"
    if [[ -n ${GITHUB_OUTPUT:-} ]]; then cat "$evidence/preflight-status.txt" >> "$GITHUB_OUTPUT"; fi
}

mkdir -p -- "$evidence"
case ${1:-} in
    --preflight) preflight ;;
    *) printf 'Usage: %s --preflight\n' "$0" >&2; exit 2 ;;
esac
