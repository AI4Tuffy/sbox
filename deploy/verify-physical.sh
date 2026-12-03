#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname -- "$0")/.."
if [[ ${SBOX_HARDWARE_DIR:-} == '' || $EUID != 0 ]]; then
    printf 'UNAVAILABLE physical gates require host root and SBOX_HARDWARE_DIR on XFS with project quota and reflink\n'
    exit 2
fi
if [[ $(findmnt -n -o FSTYPE -T "$SBOX_HARDWARE_DIR") != xfs ]]; then
    printf 'UNAVAILABLE physical gates require XFS with project quotas\n'
    exit 2
fi
results=$(mktemp)
trap 'rm -f -- "$results"' EXIT
status=0
go test -tags sbox_hardware -run '^TestPhysical' -count=1 -timeout 10m -v ./internal/runtime | tee "$results" || status=$?
if (( status != 0 )); then exit "$status"; fi
if grep -Eq 'UNAVAILABLE|SKIP' "$results"; then exit 2; fi
