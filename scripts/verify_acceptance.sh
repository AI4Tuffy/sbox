#!/usr/bin/env bash
# Exit 0 only when every selected gate passes, 1 on a failure, 2 when a
# selected gate cannot run. Keep checking independent gates after a failure.
set -uo pipefail
cd "$(dirname "$0")/.."
mode=${1:---all}
case "$mode" in --portable|--physical|--all) ;; *) echo 'usage: verify_acceptance.sh [--portable|--physical|--all]' >&2; exit 1;; esac
failed=0
unavailable=0
run() {
    local rc=0
    printf '\n$'; printf ' %q' "$@"; printf '\n'
    "$@" || rc=$?
    case "$rc" in 0) ;; 2) unavailable=1;; *) failed=1;; esac
}
if [[ $mode != --physical ]]; then
    make build || exit 1
    run go test -race -count=1 ./...
    run go vet ./...
    run cargo test --locked --release --manifest-path cmd/sbox-guest/Cargo.toml --target x86_64-unknown-linux-musl
    run go test -v -count=1 -run 'Test(ExplicitFreeTariff|StreamBudgetPrefixAndCredentialBoundary)$' ./internal/proxy
    for name in sboxd sbox-guest sbx sbox-mcp; do
        bytes=$(stat -c %s "bin/$name") || exit 1
        printf '%s %s bytes\n' "$name" "$bytes"
        file "bin/$name"
        LC_ALL=C ldd "bin/$name" 2>&1
        if readelf -l "bin/$name" | grep -q INTERP; then failed=1; fi
        case "$name" in
            sboxd) ((bytes <= 35000000)) || failed=1;;
            sbox-guest) ((bytes < 2500000)) || failed=1;;
            sbx) ((bytes < 4000000)) || failed=1;;
        esac
    done
    run python3 cmd/sbox-guest/testdata/verify.py
    run python3 -B -m unittest discover -s scripts -p test_verify_loaded_api.py -v
    run scripts/verify-pi.py
    run env SBOX_PI_BIN="${SBOX_PI_BIN:-$(command -v pi)}" go test -race -count=1 -v -run 'TestArchivedPiLeaf|TestRealPiCompletedTurn|TestColdPiRestoreKeepsAccounting' ./internal/control
    run scripts/verify-claude.py
    run scripts/verify-cloud.py
    run python3 scripts/verify-daemon.py
    run npm --prefix web run verify
    evidence=${SBOX_EVIDENCE_DIR:-web/evidence}
    run env SBOX_REPLAY_OUTPUT="$evidence" SBOX_VERIFY_DIST="$PWD/web/dist" node web/scripts/replay-verify.mjs
    run env SBOX_HISTORY_OUTPUT="$evidence" node web/scripts/history-verify.mjs
fi
if [[ $mode != --portable ]]; then
    if [[ -n ${SBOX_QUALIFY_PROVIDER_MODEL:-} ]]; then
        run python3 scripts/verify-live-provider.py --model "$SBOX_QUALIFY_PROVIDER_MODEL"
        run node web/scripts/verify-provider-rendering.mjs
    fi
    run deploy/verify-physical.sh
    if [[ ${SBOX_QUALIFY_TASK_WORKLOADS:-1} == 1 ]]; then
        run python3 scripts/verify-task-workloads.py
        run python3 scripts/verify-task-workloads.py --gate interrupt-l2
        run python3 scripts/verify-pi-checkpoints.py
    else
        run scripts/verify-loaded-api.py
        run scripts/verify-isolation-window.py
    fi
fi
if ((failed)); then echo 'FAIL one or more gates'; exit 1; fi
if ((unavailable)); then echo 'UNAVAILABLE one or more gates'; exit 2; fi
echo 'PASS selected gates'
