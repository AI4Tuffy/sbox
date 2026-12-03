#!/usr/bin/env bash
set -euo pipefail
[[ $# == 2 ]] || { echo "usage: $0 LINUX_SOURCE EMPTY_BUILD_DIRECTORY" >&2; exit 2; }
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
if grep -q '^config CPU_SRSO$' "$source_dir/arch/x86/Kconfig"; then
    for option in CPU_SUP_AMD RETPOLINE RETHUNK CPU_SRSO; do
        grep -qx "CONFIG_${option}=y" "$build_dir/.config" || { echo "missing required SRSO feature: $option" >&2; exit 1; }
    done
elif grep -q '^config MITIGATION_SRSO$' "$source_dir/arch/x86/Kconfig"; then
    grep -qx CONFIG_MITIGATION_SRSO=y "$build_dir/.config" || { echo 'missing required SRSO feature: MITIGATION_SRSO' >&2; exit 1; }
fi
make -C "$source_dir" O="$build_dir" -j"${SBOX_KERNEL_JOBS:-4}" CFLAGS_security.o=-Wno-error=missing-prototypes CFLAGS_cpufreq.o=-Wno-error=address bzImage
