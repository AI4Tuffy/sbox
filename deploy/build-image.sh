#!/usr/bin/env bash
set -euo pipefail

[[ $# = 4 ]] || { printf 'Usage: %s base|agent ROOTFS OUTPUT.EROFS SBOX-GUEST\n' "$0" >&2; exit 2; }
kind=$1
source_root=$(realpath "$2")
output=$(realpath -m "$3")
guest=$(realpath "$4")
[[ $kind == base || $kind == agent ]] || exit 2
[[ -d $source_root && -x $guest && -d $(dirname "$output") ]] || exit 2
command -v mkfs.erofs >/dev/null
stage=$(mktemp -d --tmpdir sbox-image.XXXXXXXX)
staged_image=$(mktemp --tmpdir="$(dirname "$output")" .sbox-erofs.XXXXXXXX)
trap 'rm -rf -- "$stage"; rm -f -- "$staged_image"' EXIT
cp -a --one-file-system -- "$source_root/." "$stage/"
for path in dev proc sys tmp run workspace opt/runtimes; do
    absolute=$(realpath -m "$stage/$path")
    [[ $absolute == "$stage/"* ]] || { printf 'Rootfs path leaves staging tree: %s\n' "$path" >&2; exit 1; }
    install -d -- "$absolute"
done

if [[ $kind == base ]]; then
    sbin=$(realpath -m "$stage/sbin")
    [[ $sbin == "$stage/"* ]] || { printf 'Rootfs sbin leaves staging tree\n' >&2; exit 1; }
    install -d -- "$sbin"
    rm -f -- "$sbin/sbox-guest"
    install -m 0755 -- "$guest" "$sbin/sbox-guest"
else
    bin=$(realpath -m "$stage/bin")
    [[ $bin == "$stage/"* ]] || { printf 'Rootfs bin leaves staging tree\n' >&2; exit 1; }
    install -d -- "$bin"
    rm -f -- "$bin/sbx"
    install -m 0555 /dev/null "$bin/sbx"
fi

# DAX needs an uncompressed image. Rounded backing-file size suits virtio-pmem.
mkfs_args=()
# Put the guest ABI in the image itself so a copied or atomically replaced
# image and its boot arguments cannot fall out of step. Old images remain valid.
if [[ $kind == base ]] && features=$(timeout 2 "$guest" --capabilities 2>/dev/null) && grep -Fxq static-ipv4 <<<"$features"; then
    mkfs_args+=(-L SBOX-GUEST-IP1)
fi
mkfs.erofs "${mkfs_args[@]}" "$staged_image" "$stage"
size=$(stat -c %s "$staged_image")
aligned=$(( (size + 2097151) / 2097152 * 2097152 ))
truncate -s "$aligned" "$staged_image"
chmod 0444 "$staged_image"
mv -T -- "$staged_image" "$output"
printf '%s %s bytes\n' "$output" "$aligned"
