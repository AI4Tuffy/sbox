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
cache="$runner_temp/sbox-qualification-cache"
[[ $evidence == "$runner_temp/"* ]] || { printf 'Evidence directory must be inside RUNNER_TEMP\n' >&2; exit 1; }

loop_for() {
    sudo -n losetup --associated "$1" --list --noheadings --output NAME
}

detach_loop() {
    local backing=$1 expected=$2 current
    for _ in 1 2 3 4 5; do
        current=$(loop_for "$backing") || return 1
        [[ -n $current ]] || return 0
        if [[ $current != "$expected" ]]; then
            printf 'Refusing to detach unexpected loop association for %s: %s\n' "$backing" "$current" >&2
            return 1
        fi
        sudo -n losetup --detach "$expected" || true
        sudo -n udevadm settle --timeout=2 || true
        sleep .1
    done
    current=$(loop_for "$backing") && [[ -z $current ]]
}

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
    if loop=$(sudo -n losetup --find --show "$probe"); then
        if [[ $(loop_for "$probe") == "$loop" ]]; then
            printf 'AVAILABLE verified loop association (%s -> %s)\n' "$loop" "$probe"
        else
            printf 'UNAVAILABLE cannot verify temporary loop association (%s)\n' "$loop"
            base=false
        fi
        if detach_loop "$probe" "$loop"; then
            printf 'AVAILABLE detachment verified against the temporary backing file\n'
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

verified_download() {
    local url=$1 file=$2 digest=$3
    curl --fail --location --silent --show-error --retry 3 --connect-timeout 15 --max-time 300 "$url" -o "$file" &&
        printf '%s  %s\n' "$digest" "$file" | sha256sum --check --strict
}

make_slice() {
    local name=$1 cpus=$2 profile=$3 protections
    protections=$(sed -n '/^CPUWeight=/p; /^MemoryLow=/p' "$repo/deploy/$profile")
    sudo -n tee "/run/systemd/system/$name" >/dev/null <<EOF_SLICE
[Slice]
CPUAccounting=yes
MemoryAccounting=yes
TasksAccounting=yes
AllowedCPUs=$cpus
$protections
EOF_SLICE
    sudo -n systemctl daemon-reload
    sudo -n systemctl start "$name"
    local cgroup
    cgroup=$(sudo -n systemctl show -p ControlGroup --value "$name")
    [[ $cgroup == "/$name" ]] || { printf 'Unexpected cgroup for %s: %s\n' "$name" "$cgroup" >&2; return 1; }
    sudo -n systemctl show -p CPUWeight -p MemoryLow -p CPUQuotaPerSecUSec "$name"
    printf '+cpu +memory +pids\n' | sudo -n tee "/sys/fs/cgroup$cgroup/cgroup.subtree_control" >/dev/null
}

restore_vm_cache() {
    local work=$1 vsock=$2 file files=(virtiofsd vmlinux l2-bzImage l2-bzImage-lz4 l2-kernel.config l2-kernel-lz4.config)
    if [[ $vsock == true ]]; then files+=(bzImage l3-kernel.config); fi
    for file in "${files[@]}" SHA256SUMS; do
        [[ -f $cache/$file && ! -L $cache/$file ]] || return 1
    done
    (cd -- "$cache" && sha256sum -- "${files[@]}" | cmp -s - SHA256SUMS) || return 1
    install -m 0755 "$cache/virtiofsd" "$work/bin/virtiofsd" || return 1
    install -m 0644 "$cache/vmlinux" "$cache/l2-bzImage" "$cache/l2-bzImage-lz4" "$work/" || return 1
    install -m 0644 "$cache/l2-kernel.config" "$cache/l2-kernel-lz4.config" "$evidence/" || return 1
    if [[ $vsock == true ]]; then
        install -m 0644 "$cache/bzImage" "$work/bzImage" || return 1
        install -m 0644 "$cache/l3-kernel.config" "$evidence/l3-kernel.config" || return 1
    fi
    printf 'Restored verified kernel and virtiofsd assets\n'
    cp -- "$cache/SHA256SUMS" "$evidence/vm-assets.SHA256SUMS"
}

save_vm_cache() {
    local work=$1 vsock=$2 files=(virtiofsd vmlinux l2-bzImage l2-bzImage-lz4 l2-kernel.config l2-kernel-lz4.config)
    [[ -f $work/l2-bzImage-lz4 && -f $evidence/l2-kernel-lz4.config ]] || return 0
    if [[ $vsock == true && ! -f $work/bzImage ]]; then return 0; fi
    mkdir -p -- "$cache" || return 1
    install -m 0755 "$work/bin/virtiofsd" "$cache/virtiofsd" || return 1
    install -m 0644 "$work/vmlinux" "$work/l2-bzImage" "$work/l2-bzImage-lz4" \
        "$evidence/l2-kernel.config" "$evidence/l2-kernel-lz4.config" "$cache/" || return 1
    if [[ $vsock == true ]]; then
        files+=(bzImage l3-kernel.config)
        install -m 0644 "$work/bzImage" "$evidence/l3-kernel.config" "$cache/" || return 1
    fi
    (cd -- "$cache" && sha256sum -- "${files[@]}" > SHA256SUMS) || return 1
    cp -- "$cache/SHA256SUMS" "$evidence/vm-assets.SHA256SUMS" || return 1
    if [[ -n ${GITHUB_OUTPUT:-} ]]; then printf 'cache_ready=true\n' >> "$GITHUB_OUTPUT"; fi
}

build_qualification_image() {
    local kind=$1 work=$2 source=$3 image=$4 log="$2/$1-erofs.log" size digest
    local args=("$kind" "$source" "$image")
    if [[ $kind != runtimes ]]; then args+=("$repo/bin/sbox-guest"); fi
    if ! sudo -n env TMPDIR="$work/tmp" "$repo/deploy/build-image.sh" "${args[@]}" |& tee "$log" >/dev/null; then
        tail -c 16384 "$log" | tr '\r' '\n' | tail -n 24 >&2
        return 1
    fi
    size=$(stat -c %s "$image") || return 1
    digest=$(sha256sum "$image") || return 1
    printf 'EROFS %s size=%s bytes SHA256=%s\n' "$kind" "$size" "${digest%% *}"
}

prepare_vms() {
    local work=$1 vsock=$2
    local source="$work/linux-6.8.12" profile="$work/l2-kernel" baseline="$work/l3-kernel"
    local free
    verified_download 'https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v55.0/cloud-hypervisor-static' \
        "$work/bin/cloud-hypervisor" ce7133bf535ed5a4e2a63ea1f26025445a5b1241f73ddfb81ff2fbcb2e803a59 || return 1
    chmod 0755 "$work/bin/cloud-hypervisor" || return 1
    "$work/bin/cloud-hypervisor" --version || return 1
    if restore_vm_cache "$work" "$vsock"; then return 0; fi
    free=$(df --output=avail -B1 "$work" | tail -n 1) || return 1
    if (( free < 3 * 1024 * 1024 * 1024 )); then
        printf 'UNAVAILABLE less than 3 GiB free for the guest kernel build\n'
        return 2
    fi
    verified_download 'https://static.crates.io/crates/virtiofsd/virtiofsd-1.15.0.crate' \
        "$work/virtiofsd.crate" aeac41b813d490bb11941595b0ba09e49b8884dbe0d47f5df2fd891c8e0ecace || return 1
    tar -xzf "$work/virtiofsd.crate" -C "$work" || return 1
    cargo install --locked --features postcopy --path "$work/virtiofsd-1.15.0" --root "$work" --target-dir "$work/virtiofs-build" || return 1
    "$work/bin/virtiofsd" --version || return 1
    "$work/bin/virtiofsd" --help > "$work/virtiofs-help.txt" || return 1
    grep -Fq -- '--translate-uid' "$work/virtiofs-help.txt" || return 1
    rm -rf -- "$work/virtiofs-build" "$work/virtiofsd-1.15.0" "$work/virtiofsd.crate"
    verified_download 'https://www.kernel.org/pub/linux/kernel/v6.x/linux-6.8.12.tar.xz' \
        "$work/linux.tar.xz" 19b31956d229b5b9ca5671fa1c74320179682a3d8d00fc86794114b21da86039 || return 1
    tar -xJf "$work/linux.tar.xz" -C "$work" || return 1
    rm -f -- "$work/linux.tar.xz"
    printf 'Building Linux 6.8.12 L2 kernel; full output in l2-kernel.log\n'
    if ! SBOX_KERNEL_JOBS=$(nproc) "$repo/deploy/build-l2-kernel.sh" "$source" "$profile" > "$evidence/l2-kernel.log" 2>&1; then
        tail -n 30 "$evidence/l2-kernel.log" >&2
        return 1
    fi
    tail -n 4 "$evidence/l2-kernel.log"
    cp -- "$profile/vmlinux" "$work/vmlinux" || return 1
    cp -- "$profile/arch/x86/boot/bzImage" "$work/l2-bzImage" || return 1
    cp -- "$profile/.config" "$evidence/l2-kernel.config" || return 1
    printf 'Recompressing the same Linux 6.8.12 L2 kernel with LZ4; full output in l2-kernel-lz4.log\n'
    if ! prepare_l2_lz4 "$work" "$source" "$profile" > "$evidence/l2-kernel-lz4.log" 2>&1; then
        tail -n 30 "$evidence/l2-kernel-lz4.log" >&2
        rm -f -- "$work/l2-bzImage-lz4"
        record_status 'L2 gzip/LZ4 kernel comparison' 'FAIL (LZ4 kernel provisioning)'
        failed=true
    else
        tail -n 4 "$evidence/l2-kernel-lz4.log"
    fi
    rm -rf -- "$profile"
    if [[ $vsock == true ]] && ! prepare_l3_kernel "$work" "$source" "$baseline"; then
        record_status 'L3 kernel' 'FAIL (baseline kernel provisioning)'
        failed=true
    fi
    rm -rf -- "$source"
    if ! save_vm_cache "$work" "$vsock"; then
        printf 'Could not save the verification build cache\n' >&2
    fi
}

prepare_l2_lz4() {
    local work=$1 source=$2 profile=$3
    grep -qx CONFIG_KERNEL_GZIP=y "$evidence/l2-kernel.config" || return 1
    "$source/scripts/config" --file "$profile/.config" --disable KERNEL_GZIP --enable KERNEL_LZ4 || return 1
    make -C "$source" O="$profile" olddefconfig || return 1
    grep -qx CONFIG_KERNEL_LZ4=y "$profile/.config" || return 1
    diff -u <(sed -E '/^(# )?CONFIG_KERNEL_(GZIP|LZ4)(=| )/d' "$evidence/l2-kernel.config") \
        <(sed -E '/^(# )?CONFIG_KERNEL_(GZIP|LZ4)(=| )/d' "$profile/.config") || return 1
    make -C "$source" O="$profile" -j"$(nproc)" CFLAGS_security.o=-Wno-error=missing-prototypes \
        CFLAGS_cpufreq.o=-Wno-error=address bzImage || return 1
    cmp -- "$work/vmlinux" "$profile/vmlinux" || return 1
    cp -- "$profile/arch/x86/boot/bzImage" "$work/l2-bzImage-lz4" || return 1
    cp -- "$profile/.config" "$evidence/l2-kernel-lz4.config"
}

prepare_l3_kernel() {
    local work=$1 source=$2 baseline=$3
    mkdir -p "$baseline" || return 1
    cp -- "$repo/deploy/guest-x86_64.defconfig" "$baseline/.config" || return 1
    printf 'Building Linux 6.8.12 L3 kernel; full output in l3-kernel.log\n'
    if ! (make -C "$source" O="$baseline" olddefconfig && \
        grep -qx CONFIG_CPU_SRSO=y "$baseline/.config" && grep -qx CONFIG_DEBUG_BUGVERBOSE=y "$baseline/.config" && \
        make -C "$source" O="$baseline" -j"$(nproc)" CFLAGS_security.o=-Wno-error=missing-prototypes \
            CFLAGS_cpufreq.o=-Wno-error=address bzImage) > "$evidence/l3-kernel.log" 2>&1; then
        tail -n 30 "$evidence/l3-kernel.log" >&2
        return 1
    fi
    tail -n 4 "$evidence/l3-kernel.log"
    cp -- "$baseline/arch/x86/boot/bzImage" "$work/bzImage" || return 1
    cp -- "$baseline/.config" "$evidence/l3-kernel.config" || return 1
    rm -rf -- "$baseline"
}

build_dax_fixture() {
    local work=$1 free
    free=$(df --output=avail -B1 "$work" | tail -n 1) || return 1
    if (( free < 3 * 1024 * 1024 * 1024 )); then
        printf 'UNAVAILABLE less than 3 GiB free for a physically backed 1 GiB DAX fixture\n'
        return 2
    fi
    mkdir "$work/runtime-source" || return 1
    dd if=/dev/urandom of="$work/runtime-source/benchmark-1g.bin" bs=1M count=1024 status=progress || return 1
    build_qualification_image runtimes "$work" "$work/runtime-source" "$work/runtimes.erofs" || return 1
    rm -rf -- "$work/runtime-source"
}

record_status() {
    printf '%s: %s\n' "$1" "$2" | tee -a "$evidence/physical-status.txt"
    if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then printf -- '- %s: %s\n' "$1" "$2" >> "$GITHUB_STEP_SUMMARY"; fi
}

run_suite() {
    local label=$1 tests=$2; shift 2
    local logfile="$evidence/$label.log" status=0
    (
        cd -- "$repo/internal/runtime"
        sudo -n env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LANG=C.UTF-8 \
            "${runtime[@]}" "$@" "$stage/runtime.test" -test.v -test.count=1 -test.timeout=10m "-test.run=$tests"
    ) |& tee "$logfile" || status=$?
    if (( status != 0 )); then
        record_status "$label" "FAIL (test process status $status)"
        failed=true
    elif grep -Eq 'UNAVAILABLE|--- SKIP:' "$logfile"; then
        record_status "$label" 'UNAVAILABLE (one or more gates skipped; see raw output)'
        unavailable=true
    elif ! grep -q '^=== RUN' "$logfile"; then
        record_status "$label" 'FAIL (no matching hardware tests)'
        failed=true
    else
        record_status "$label" 'PASS'
    fi
}

prepare_pi() {
    local work=$1 source=$2 node
    node=$(command -v node) || return 2
    mkdir -p -- "$work/pi" || return 1
    npm --prefix "$work/pi" install --save-exact --no-audit --no-fund --ignore-scripts \
        @mariozechner/pi-coding-agent@0.73.1 || return 1
    cp -- "$work/pi/package-lock.json" "$evidence/pi-package-lock.json" || return 1
    sudo -n install -d -m 0755 "$source/usr/local/bin" "$source/opt/sbox-qualification-pi" || return 1
    sudo -n install -m 0755 "$node" "$source/usr/local/bin/node" || return 1
    sudo -n cp -a -- "$work/pi/node_modules" "$source/opt/sbox-qualification-pi/" || return 1
    sudo -n ln -s /opt/sbox-qualification-pi/node_modules/@mariozechner/pi-coding-agent/dist/cli.js "$source/usr/local/bin/pi" || return 1
    sudo -n chroot "$source" /usr/local/bin/node --version || return 1
    sudo -n chroot "$source" /usr/local/bin/pi --version || return 1
    rm -rf -- "$work/pi"
}

run_hosted_gate() {
    local label=$1; shift
    local result=0
    "$@" |& tee "$evidence/$label.log" || result=$?
    case $result in
        0) record_status "$label" PASS ;;
        2) record_status "$label" 'UNAVAILABLE (see measurement and readiness output)'; unavailable=true ;;
        *) record_status "$label" "FAIL (verifier status $result)"; failed=true ;;
    esac
}

prepare_iperf() {
    local work=$1 source="$1/iperf-2.2.2"
    verified_download 'https://downloads.sourceforge.net/project/iperf2/iperf-2.2.2.tar.gz' \
        "$work/iperf.tar.gz" 4008e1dc7cdeb68605747e11e954a5b25f4646ab6d71207d979acec5de7d385a || return 1
    tar -xzf "$work/iperf.tar.gz" -C "$work" || return 1
    (cd -- "$source" && ./configure --disable-dependency-tracking && make -j"$(nproc)") || return 1
    install -m 0755 "$source/src/iperf" "$work/bin/iperf" || return 1
    "$work/bin/iperf" --version || return 1
    local help
    help=$("$work/bin/iperf" --help 2>&1) || return 1
    [[ $help == *--sendmmsg* && $help == *--recvmmsg* ]] || return 1
    rm -rf -- "$source" "$work/iperf.tar.gz"
}

run_workloads() {
    local label traffic_tool=iperf gsro=0
    if ! make build |& tee "$evidence/sboxd-build.log"; then
        record_status 'Hosted sboxd build' FAIL
        failed=true
        if [[ $selected == full ]]; then record_status pi-checkpoints 'UNAVAILABLE (sboxd build failed)'; fi
        for label in daemon-api interrupt pid-limit oom-recovery loaded-api; do
            record_status "$label" 'UNAVAILABLE (sboxd build failed)'
        done
        return
    fi
    run_hosted_gate daemon-api python3 "$repo/scripts/verify-daemon.py" --api-only
    if [[ $selected == full ]]; then
        if [[ $vm_ready == true && $pi_status == 0 ]]; then
            # Separate tasks and daemons on the same runner. Include identical
            # REST, RAM, filesystem, Pi, rejection and crash checks in each run.
            local mode file_ram unplug browser chrome
            chrome=$(command -v google-chrome || command -v chromium || command -v chromium-browser || printf 'unavailable')
            for mode in anonymous xfs unplug; do
                file_ram=0
                unplug=0
                browser=''
                case $mode in
                    anonymous) label=pi-checkpoints ;;
                    xfs) label=pi-checkpoints-xfs; file_ram=1 ;;
                    unplug) label=pi-checkpoints-unplug; unplug=1; browser=$chrome ;;
                esac
                printf 'Measuring full Pi restore mode=%s, file RAM=%s, legacy unplug=%s\n' "$mode" "$file_ram" "$unplug"
                run_hosted_gate "$label" sudo -n env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LANG=C.UTF-8 \
                    "${runtime[@]}" "SBOX_QUALIFY_CONTROL_SLICE=$agent_slice" "SBOX_CHV_FILE_RAM=$file_ram" "SBOX_CHV_UNPLUG_FS=$unplug" \
                    "SBOX_QUALIFY_PI_BROWSER=$browser" "SBOX_QUALIFY_NODE=$(command -v node)" "SBOX_QUALIFY_BROWSER_EVIDENCE=$evidence" \
                    timeout --signal=INT --kill-after=30s 8m python3 "$repo/scripts/verify-pi-checkpoints.py"
            done
        else
            record_status pi-checkpoints 'UNAVAILABLE (requires both L2 and Pi image provisioning)'
            unavailable=true
        fi
    fi
    for label in interrupt pid-limit oom-recovery loaded-api; do
        if (( pi_status != 0 )); then
            record_status "$label" 'UNAVAILABLE (Pi Agent image provisioning failed)'
            unavailable=true
        else
            if [[ $label == loaded-api ]]; then
                if "$repo/deploy/build-qualification-iperf.sh" "$stage/bin/iperf3" |& tee "$evidence/iperf3-build.log"; then
                    traffic_tool="$stage/bin/iperf3"
                    gsro=1
                elif prepare_iperf "$stage" |& tee "$evidence/iperf-build.log"; then
                    traffic_tool="$stage/bin/iperf"
                else
                    printf 'Using distribution iperf2 after the pinned mmsg build was unavailable\n'
                fi
            fi
            run_hosted_gate "$label" sudo -n env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LANG=C.UTF-8 \
                "${runtime[@]}" "SBOX_QUALIFY_CONTROL_SLICE=$agent_slice" "SBOX_QUALIFY_NODE=$(command -v node)" \
                "SBOX_QUALIFY_IPERF=$traffic_tool" "SBOX_QUALIFY_GSRO=$gsro" \
                timeout --signal=INT --kill-after=30s 8m python3 "$repo/scripts/verify-task-workloads.py" --gate "$label"
        fi
    done
}

cleanup_full() {
    local status=$? path slice can_remove=true
    trap - EXIT TERM INT
    # The unique work paths remain available if errexit unwinds full.
    for slice in "$target_slice" "$agent_slice"; do
        if [[ -f /run/systemd/system/$slice ]]; then
            sudo -n systemctl stop "$slice" || status=1
            sudo -n rm -f -- "/run/systemd/system/$slice" || status=1
        fi
    done
    sudo -n systemctl daemon-reload || status=1
    if [[ $mounts == /run/sbox-qualification.* ]]; then
        for path in "$mounts/root" "$mounts/agent" "$mounts/data"; do
            if mountpoint -q "$path" && ! sudo -n umount "$path"; then
                printf 'FAIL could not unmount %s; preserving its backing files\n' "$path" >&2
                can_remove=false
                status=1
            fi
        done
    fi
    if [[ $can_remove == true && -n $loop ]] && ! detach_loop "$stage/xfs.img" "$loop"; then
        printf 'FAIL could not detach %s from its temporary backing file\n' "$loop" >&2
        can_remove=false
        status=1
    fi
    if [[ $can_remove == true ]]; then
        sudo -n rm -rf --one-file-system -- "$stage" || status=1
        if [[ $mounts == /run/sbox-qualification.* ]]; then sudo -n rm -rf -- "$mounts" || status=1; fi
    fi
    exit "$status"
}

full() {
    local kvm=$1 vsock=$2 selected=$3
    if [[ ${GITHUB_REF:-} != "refs/heads/qualification-$selected" || ! ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ ||
        ! ${GITHUB_RUN_ATTEMPT:-} =~ ^[0-9]+$ ]]; then
        printf 'UNAVAILABLE provisioning requires its designated hosted qualification branch\n' >&2
        return 2
    fi
    local failed=false unavailable=false cpus pi_status=0 vm_ready=false
    loop=''
    mounts=''
    local terminal_ret=0
    target_slice="sboxqualification${GITHUB_RUN_ID}_${GITHUB_RUN_ATTEMPT}targets.slice"
    agent_slice="sboxqualification${GITHUB_RUN_ID}_${GITHUB_RUN_ATTEMPT}agent.slice"
    local runtime=() packages=(crun debootstrap erofs-utils xfsprogs iproute2 nftables tcpdump socat openssl ethtool iperf)
    stage=$(mktemp -d --tmpdir="$runner_temp" sbox-physical.XXXXXXXX)
    trap cleanup_full EXIT
    trap 'exit 143' TERM
    trap 'exit 130' INT
    printf 'Qualification commit: %s\n' "$(git -C "$repo" rev-parse HEAD)"
    if [[ $selected == workloads ]]; then
        printf 'Selected scope: XFS-backed L1, daemon API, real Pi, interrupt, PID limit, OOM recovery and aggregate bridge load\n'
    fi
    if [[ $kvm == true ]]; then
        packages+=(bc bison flex libelf-dev libssl-dev libseccomp-dev libcap-ng-dev lz4 pkg-config)
        if [[ $vsock == true ]]; then packages+=(gdb qemu-system-x86); fi
    fi
    sudo -n apt-get update
    sudo -n env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${packages[@]}"
    rustup toolchain install "$RUSTUP_TOOLCHAIN" --profile minimal --target x86_64-unknown-linux-musl
    rustc --version
    go version
    mkdir -p "$stage/bin" "$stage/tmp"
    mounts=$(sudo -n mktemp --directory --tmpdir=/run sbox-qualification.XXXXXXXX)
    sudo -n chmod 0755 "$mounts"
    sudo -n install -d -m 0755 "$mounts/root" "$mounts/agent" "$mounts/data"
    cd -- "$repo"
    make guest
    CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags '-s -w' -o "$stage/bin/sbx" ./cmd/sbx
    go test -tags sbox_hardware -c -o "$stage/runtime.test" ./internal/runtime
    sudo -n debootstrap --arch=amd64 --variant=minbase --include=curl,iputils-ping,python3,util-linux,libstdc++6 \
        noble "$stage/root-source" https://archive.ubuntu.com/ubuntu
    sudo -n chroot "$stage/root-source" dpkg-query -W | tee "$evidence/rootfs-packages.txt" >/dev/null
    build_qualification_image base "$stage" "$stage/root-source" "$stage/base.erofs"
    prepare_pi "$stage" "$stage/root-source" |& tee "$evidence/pi-build.log" || pi_status=$?
    sudo -n install -D -m 0755 "$stage/bin/sbx" "$stage/root-source/usr/local/bin/sbx"
    build_qualification_image agent "$stage" "$stage/root-source" "$stage/agent.erofs"
    sudo -n rm -rf -- "$stage/root-source"
    sudo -n mount -t erofs -o loop,ro,exec "$stage/base.erofs" "$mounts/root"
    sudo -n mount -t erofs -o loop,ro,exec "$stage/agent.erofs" "$mounts/agent"
    local guest="$mounts/root/sbin/sbox-guest" sbx="$mounts/agent/usr/local/bin/sbx" binary
    for binary in "$guest" "$sbx"; do
        namei -l "$binary"
        findmnt -n -o TARGET,SOURCE,FSTYPE,OPTIONS -T "$binary"
        if ! sudo -n test -x "$binary"; then
            printf 'Asset is unavailable for execution: %s\n' "$binary" >&2
            exit 1
        fi
    done
    if ! sudo -n cmp -- "$repo/bin/sbox-guest" "$guest"; then
        printf 'Base EROFS guest differs from the qualification build\n' >&2
        exit 1
    fi
    sudo -n sha256sum -- "$repo/bin/sbox-guest" "$guest" | tee "$evidence/guest.SHA256SUMS"
    sudo -n "$guest" --capabilities
    truncate -s 7G "$stage/xfs.img"
    loop=$(sudo -n losetup --find --show "$stage/xfs.img")
    [[ $(loop_for "$stage/xfs.img") == "$loop" ]] || { printf 'Temporary XFS loop association changed\n' >&2; exit 1; }
    sudo -n mkfs.xfs -m reflink=1 "$loop"
    sudo -n mount -t xfs -o prjquota "$loop" "$mounts/data"
    sudo -n dd if=/dev/zero "of=$mounts/data/ref-source" bs=4096 count=1 status=none
    sudo -n cp --reflink=always "$mounts/data/ref-source" "$mounts/data/ref-copy"
    sudo -n rm -f -- "$mounts/data/ref-source" "$mounts/data/ref-copy"
    sudo -n xfs_info "$mounts/data"
    findmnt -n -o SOURCE,FSTYPE,OPTIONS -T "$mounts/data"
    cpus=$(python3 -c 'import os; print(*sorted(os.sched_getaffinity(0)))')
    if [[ $cpus != *' '* ]]; then printf 'UNAVAILABLE two eligible cores are required\n' >&2; exit 2; fi
    printf 'Hosted CPU assignments: control=%s, compute=%s\n' "${cpus%% *}" "${cpus#* }"
    make_slice "$agent_slice" "${cpus%% *}" sbox-control.slice
    make_slice "$target_slice" "${cpus#* }" sbox-targets.slice
    runtime=("SBOX_HARDWARE_DIR=$mounts/data" "SBOX_ROOTFS=$mounts/root" "SBOX_AGENT_ROOTFS=$mounts/agent"
        "SBOX_GUEST=$guest" "SBOX_SBX=$sbx" "SBOX_BASE_IMAGE=$stage/base.erofs"
        "SBOX_TARGETS_CGROUP=/sys/fs/cgroup/$target_slice" "SBOX_AGENT_CGROUP=/sys/fs/cgroup/$agent_slice"
        "SBOX_CLOUD_HYPERVISOR=$stage/bin/cloud-hypervisor" "SBOX_VIRTIOFSD=$stage/bin/virtiofsd"
        "SBOX_KERNEL=$stage/l2-bzImage" "SBOX_L3_KERNEL=$stage/bzImage" SBOX_NETWORK_ENABLED=1)
    if [[ $selected == workloads ]]; then
        record_status VM 'NOT SELECTED (qualification-workloads branch omits VM assets and gates)'
    elif [[ $kvm == true ]]; then
        local vm_status=0 dax_status=0 dax_env=() compression_env=()
        prepare_vms "$stage" "$vsock" || vm_status=$?
        if (( vm_status == 0 )); then
            vm_ready=true
            if [[ -f $stage/l2-bzImage-lz4 ]]; then compression_env+=("SBOX_HARDWARE_L2_LZ4=$stage/l2-bzImage-lz4"); fi
            build_dax_fixture "$stage" || dax_status=$?
            if (( dax_status == 0 )); then
                dax_env=("SBOX_HARDWARE_DAX_IMAGE=$stage/runtimes.erofs" SBOX_HARDWARE_DAX_FILE=/opt/runtimes/benchmark-1g.bin)
            else
                record_status 'Shared DAX image' "UNAVAILABLE (fixture status $dax_status)"
                unavailable=true
            fi
            run_suite VM '^(TestPhysical|TestPhysicalL2RAMFormats|TestPhysicalVirtiofsWorkspace|TestPhysicalCredentialCanary)$/^(L2|L3|DAX|L3RuntimeImage)$' \
                "${dax_env[@]}" "${compression_env[@]}" SBOX_HARDWARE_EXPECT_KASLR=true "SBOX_HARDWARE_L2_PVH_ELF=$stage/vmlinux"
        elif (( vm_status == 2 )); then
            record_status VM 'UNAVAILABLE (kernel provisioning prerequisites)'
            unavailable=true
        else
            record_status VM "FAIL (VM asset provisioning status $vm_status)"
            failed=true
        fi
    else
        record_status VM 'UNAVAILABLE (KVM_CREATE_VM failed in the preflight)'
        unavailable=true
    fi
    run_suite L1 '^(TestPhysical|TestPhysicalNetworkBoundaries|TestPhysicalInodeQuota|TestPhysicalRestoreQuotaAccounting|TestPhysicalCredentialCanary)$/^L1$'
    run_workloads
    if [[ $failed == true ]]; then terminal_ret=1; elif [[ $unavailable == true ]]; then terminal_ret=2; fi
    exit "$terminal_ret"
}

mkdir -p -- "$evidence"
case ${1:-} in
    --preflight) preflight ;;
    --full)
        if [[ $# != 3 || ! $2 =~ ^(true|false)$ || ! $3 =~ ^(true|false)$ ]]; then
            printf 'Usage: %s --full KVM_AVAILABLE VSOCK_AVAILABLE\n' "$0" >&2
            exit 2
        fi
        full "$2" "$3" full
        ;;
    --workloads) full false false workloads ;;
    *) printf 'Usage: %s --preflight | --full KVM_AVAILABLE VSOCK_AVAILABLE | --workloads\n' "$0" >&2; exit 2 ;;
esac
