#!/usr/bin/env bash
set -euo pipefail

out="$PWD/bin/tlc"
mkdir -p "$out"
work=$(mktemp -d "$out/run.XXXXXXXX")
trap 'rm -rf "$work"' EXIT

jar="$out/tla2tools-1.7.4.jar"
sha=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
if [[ ! -f $jar ]]; then
    curl -fsSL https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar -o "$work/tools.jar"
    mv "$work/tools.jar" "$jar"
fi
printf '%s  %s\n' "$sha" "$jar" | shasum -a 256 -c -
cd hack/tla

# TLC stops at the first violation. Isolate each obligation and require its
# actual diagnostic, not just a nonzero exit (which could be a model error).
check() {
    local module=$1 spec=$2 kind=$3 expected=$4 property log status result
    shift 4
    for property in "$@"; do
        log="$out/$property.log"
        printf 'SPECIFICATION %s\n%s %s\n' "$spec" "$kind" "$property" > "$work/check.cfg"
        status=0
        java -XX:+UseParallelGC -Xmx256m -cp "$jar" tlc2.TLC -workers 1 \
            -config "$work/check.cfg" -metadir "$work/$property" "$module" > "$log" 2>&1 || status=$?
        case $status in
            0)  result=holds ;;
            12) result=safety ;;
            13) result=liveness ;;
            *)  cat "$log" >&2; exit "$status" ;;
        esac
        if [[ $result != "$expected" ]] ||
           { [[ $result == safety ]] && ! grep -Fq "Invariant $property is violated" "$log"; } ||
           { [[ $result == liveness ]] && ! grep -Fq 'Temporal properties were violated' "$log"; }; then
            cat "$log" >&2
            echo "$property: expected $expected, got $result" >&2
            exit 1
        fi
        if [[ $result != holds ]]; then result="$result counterexample"; fi
        printf '%-32s %-24s ' "$property" "$result"
        grep -E '^[0-9,]+ states generated, .*distinct states found' "$log"
    done
}

check Lifecycle Lifecycle INVARIANT holds ProtectedApply OrderedRelease SafeMembership DurableCleanup
check Lifecycle Lifecycle INVARIANT safety VPCCleanup FirewallCleanup GroupCleanup NodeBalancerCleanup ExternalNoCreate ExternalCleanup
check Lifecycle Conditions INVARIANT holds TransitionTime
check Ownership Instance INVARIANT safety OnlyOwnedInstance
check Ownership Instance INVARIANT holds RecoverLostInstance
check Ownership DNS INVARIANT safety LinodePrune AkamaiPrune LinodeTXT AkamaiTXT
check Ownership DNS INVARIANT holds MissingTXTBlocksExplicitDelete
check Ownership Credentials INVARIANT safety CurrentProtected AllReleased
check Ownership Group INVARIANT safety GroupReadyExists
check Machine Preflight INVARIANT safety MetadataBeforeCreate ConfiguredBeforeBoot
check Machine Preflight INVARIANT holds CreatedBeforeBoot
check Machine Health INVARIANT safety ReadyImpliesRunning ConditionImpliesRunning ReadySignalsAgree TimeoutClearsReady
check Machine Template INVARIANT safety ReadyAfterList PatchErrorReturned
check Machine Template INVARIANT holds ListErrorReturned
check Convergence Firewall PROPERTY liveness AllAttached AllDetached
check Convergence Firewall PROPERTY holds CleanAttach
check Convergence Tags PROPERTY liveness RemovedTagGone
check Convergence Tags INVARIANT holds ExternalTagPreserved
check Convergence Placement PROPERTY holds RankDecreases PlacementConverges
check Storage Key INVARIANT safety RevokeHasID OldKeyRetired
check Storage Key INVARIANT holds SyncedKeyUsable
check Storage Pair INVARIANT safety ProtectedUntilPurge
check Storage Pair PROPERTY liveness ForcedDeletionFinishes ClearedRefFinishes
check Storage Pair PROPERTY holds RetainedDeletionFinishes PurgedDeletionFinishes

echo "Expected outcomes reproduced. TLC logs and counterexamples: $out/"
