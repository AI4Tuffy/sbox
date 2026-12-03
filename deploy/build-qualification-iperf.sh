#!/usr/bin/env bash
# Build a bounded UDP_SEGMENT variant for the isolated 64-node qualification.
set -euo pipefail
repo=$(cd -- "$(dirname -- "$0")/.." && pwd)
destination=${1:-"$repo/bin/sbox-qualify-iperf3"}
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
version=3.22.1
source="$stage/iperf-$version"
curl --proto '=https' --fail --location --silent --show-error --retry 3 --connect-timeout 15 --max-time 180 \
    "https://downloads.es.net/pub/iperf/iperf-$version.tar.gz" -o "$stage/source.tgz"
printf '%s  %s\n' de018b5252e2a7068c89fac8b35a295d83334f2b7814aa9532a2a8107b04a4a9 "$stage/source.tgz" | sha256sum --check --strict
tar -xzf "$stage/source.tgz" -C "$stage"
# The release defaults to 65507 bytes per syscall. Linux UDP_SEGMENT cannot
# split that into >1000 64-byte datagrams. Keep at most 64 segments per send.
grep -qx '#define GSO_BF_MAX_SIZE MAX_UDP_BLOCKSIZE' "$source/src/iperf.h"
sed -i 's/^#define GSO_BF_MAX_SIZE MAX_UDP_BLOCKSIZE$/#define GSO_BF_MAX_SIZE 4096/' "$source/src/iperf.h"
(cd -- "$source" && ./configure --disable-shared --without-openssl && make -j"$(nproc)")
"$source/src/iperf3" --version
install -D -m 0755 "$source/src/iperf3" "$destination"
