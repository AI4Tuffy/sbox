#!/usr/bin/env bash
set -euo pipefail
[[ $# == 2 ]] || { echo "usage: $0 LINUX_SOURCE EMPTY_BUILD_DIRECTORY" >&2; exit 2; }
for tool in make gcc bc flex bison; do
    command -v "$tool" >/dev/null 2>&1 || { echo "missing required kernel build tool: $tool" >&2; exit 1; }
done
source_dir=$(realpath "$1")
mkdir -p "$2"
build_dir=$(realpath "$2")
[[ "$source_dir" != "$build_dir" && -f "$source_dir/Kconfig" && ! -e "$build_dir/.config" ]] || { echo "use a kernel source tree and a new output directory" >&2; exit 1; }
profiles=$(cd "$(dirname "$0")" && pwd)
"$source_dir/scripts/kconfig/merge_config.sh" -m -O "$build_dir" "$profiles/guest-x86_64.defconfig" "$profiles/l2-chv.config"
make -C "$source_dir" O="$build_dir" olddefconfig
for option in KVM_GUEST PVH ACPI ACPI_REDUCED_HARDWARE_ONLY HOTPLUG_PCI_ACPI VIRTIO_FS VIRTIO_VSOCKETS VIRTIO_PMEM FS_DAX EROFS_FS SECCOMP_FILTER SECURITY_SELINUX RANDOMIZE_BASE; do
    grep -qx "CONFIG_${option}=y" "$build_dir/.config" || { echo "missing required kernel feature: $option" >&2; exit 1; }
done
# Kernel versions rename some mitigation switches. Preserve those enabled in
# the qualified profile when building against the same source tree.
if grep -q 'config CPU_MITIGATIONS' "$source_dir/arch/x86/Kconfig"; then
    grep -qx CONFIG_CPU_MITIGATIONS=y "$build_dir/.config"
fi
kconfig="$source_dir/arch/x86/Kconfig"
if grep -Eq '^config (CPU_SRSO|MITIGATION_SRSO)$' "$kconfig"; then
    for candidates in "CPU_SUP_AMD" "MITIGATION_RETPOLINE RETPOLINE" "MITIGATION_RETHUNK RETHUNK" "MITIGATION_SRSO CPU_SRSO"; do
        for option in $candidates; do
            if grep -qx "config $option" "$kconfig"; then break; fi
        done
        grep -qx "CONFIG_${option}=y" "$build_dir/.config" || { echo "missing required SRSO feature: $option" >&2; exit 1; }
    done
fi
jobs=${SBOX_KERNEL_JOBS:-$(nproc 2>/dev/null || echo 4)}
make -C "$source_dir" O="$build_dir" -j"$jobs" CFLAGS_security.o=-Wno-error=missing-prototypes CFLAGS_cpufreq.o=-Wno-error=address bzImage
