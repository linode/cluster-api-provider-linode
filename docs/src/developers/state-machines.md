# Controller state machines

TLC found **25 safety counterexamples and 5 liveness counterexamples**. The other **16 properties held** in the finite models. These are 46 properties, not 46 independent bugs. Several describe the same failure at different points.

The main distinction is between **completing the delete handler** and **removing the cloud resource**. A controller can correctly order every finalizer operation and still orphan a resource if it loses the ID between the cloud commit and the Kubernetes patch.

## Reproduce the results

From the repository root:

```sh
mise run tla
```

The task uses Java 21 and [TLA+ tools 1.7.4](https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4) (TLC 2.19). It checks the downloaded JAR's SHA-256 digest, then runs one breadth-first check per property in `hack/tla/check.sh`. It needs network access for initial tool installation, not a Kubernetes cluster or Linode credentials.

**Exit zero means the recorded outcomes were reproduced**, including the expected violations. The runner rejects unexpected passes, unexpected failures and TLC errors. Read `bin/tlc/<property>.log` for a full trace. For example, `bin/tlc/VPCCleanup.log` ends with the resource gone from Kubernetes but `cloud = TRUE` and `issued = FALSE`. In `bin/tlc/AllAttached.log`, `Back to state` marks the start of the repeating cycle.

| Module under `hack/tla/` | Holds | Safety counterexamples | Liveness counterexamples |
|---|---:|---:|---:|
| `Lifecycle.tla` | 5 | 6 | 0 |
| `Ownership.tla` | 2 | 8 | 0 |
| `Machine.tla` | 2 | 8 | 0 |
| `Convergence.tla` | 4 | 0 | 3 |
| `Storage.tla` | 3 | 3 | 2 |

## Verification contract

The five modules are hand-written projections of the eight controllers registered in `cmd/main.go:284` at `945f967`. TLC checks 14 separate transition systems, **not** their Cartesian product or the Go implementation. No refinement proof connects the two. Changes to Go do not automatically change the model. When a controller changes, update the corresponding action, check the trace against the source, and change the expected outcome only when justified.

A safety violation needs one reachable bad state. A convergence failure needs a reachable cycle that can continue despite fair reconciliation and recovery from transient errors. A finalizer on a Kubernetes object prevents its removal; it does not order cloud operations by different controllers.

Treat cloud commits, Kubernetes persistence and deletion requests as separate steps. A restart loses in-memory results, not committed writes. Unless a case says otherwise, objects are unpaused, credentials work, reads reflect committed state, there is one writer per resource, and no operator intervenes. For convergence, hold the target fixed after the stated edit, keep scheduling the relevant controller and allow at most a finite failure prefix. A revoked credential stays invalid. `Ready` means current readiness, not the historical `initialization.provisioned` flag.

The models use one resource or one interacting pair, one matching Linode, one DNS address, two credential references, two eligible interfaces, two membership slots, two nonzero placement group IDs and two key generations. They distinguish old and new timestamps, not wall-clock durations. They exclude stale caches, arbitrary concurrent spec edits, watcher delivery and provider behavior outside the modeled outcomes. A conditional input such as an incompatible instance status is not proof that a provider will return it.

For temporal properties, `P ~> Q` requires that every occurrence of `P` eventually reaches `Q`; `<>[]P` requires that `P` eventually stays true. Weak fairness (`WF`) excludes ignoring a continuously enabled action forever. Separate read and compare steps, or a toggled attempt bit for bucket retries, make even unsuccessful reconciliation attempts visible. The cycles therefore survive repeated execution; the models do not claim the work queue actually schedules these attempts.

## Counterexamples

Names in the first column identify TLC properties and their log files. Paths are relative to `internal/controller/` unless prefixed by `cloud/`, `api/`, `util/` or `internal/`.

### Ownership and lifecycle

| Property | Witness | Source |
|---|---|---|
| `VPCCleanup`, `FirewallCleanup`, `GroupCleanup`, `NodeBalancerCleanup` | Each nine-state trace installs the finalizer, commits a create, crashes before storing the ID and receives deletion before another apply. The missing-ID branch returns success without a cloud delete. The VPC is not retained; no machines are attached. | `linodevpc_controller_helpers.go:83,259`, `linodefirewall_controller_helpers.go:170`, `linodefirewall_controller.go:138`, `linodeplacementgroup_controller_helpers.go:59`, `linodeplacementgroup_controller.go:153`, `cloud/services/loadbalancers.go:174`, `linodecluster_controller.go:487` |
| `OnlyOwnedInstance` | Delete before bootstrap, with no provider ID. The sole label match belongs to someone else. The fallback deletes it. A matching label also occurs after a lost create response, so the lookup alone cannot distinguish the two histories. | `linodemachine_controller.go:217,242,1062`, `linodemachine_controller_helpers.go:1650` |
| `ExternalNoCreate`, `ExternalCleanup` | With an empty endpoint host, external mode takes the non-DNS create path. Even with the ID persisted, external deletion skips the NodeBalancer. No crash is needed. | `linodecluster_controller.go:191,453,467`, `linodecluster_controller_helpers.go:246`, `internal/webhook/v1alpha2/linodecluster_webhook.go:131` |
| `LinodePrune`, `AkamaiPrune`, `LinodeTXT`, `AkamaiTXT` | With no eligible IPs, the TXT option still triggers reconciliation. Both providers prune the address before checking ownership. With a matching IP, explicit deletion accepts another cluster's TXT value. The model requires a matching marker, not just any TXT record. | `cloud/services/domains.go:45,79,165,203,297,455,508,540,560` |
| `CurrentProtected`, `AllReleased` | Create a VPC using Secret A, change to B in the same account, then reconcile. Only A is protected. Deleting releases B and leaves the hold on A. | `util/reconciler/common/controller.go:344,375`, `cloud/scope/vpc.go:71,117`, `api/v1alpha2/linodevpc_types.go:99` |
| `GroupReadyExists` | After external removal and another apply, a persisted `pgID` still bypasses discovery and the controller reports Ready. | `linodeplacementgroup_controller.go:105` |

### Machine and template

| Property | Witness | Source |
|---|---|---|
| `MetadataBeforeCreate`, `ConfiguredBeforeBoot` | A rejected image lookup or required configuration update returns an empty result and nil error. The caller enters creation or requests boot without the corresponding condition. These checks concern entering the stage, not whether the cloud accepts the request. | `linodemachine_controller_helpers.go:81`, `linodemachine_controller.go:306,335,552,698` |
| `AllAttached`, `AllDetached` (liveness) | One attachment succeeds, the second fails once. The flattened list equals the singleton desired list. Every later list/compare cycle skips the missing interface. Separately, clearing the desired ID after both attach leaves both attached. | `linodemachine_controller.go:893,972,1006` |
| `RemovedTagGone` (liveness) | A failed cloud write followed by a successful status patch forgets ownership of `x`. Later reads include `x` in the plan as an external tag. The model compares sets, ignoring order and automatic tags. | `linodemachine_controller.go:209,824`, `linodemachine_controller_helpers.go:1843` |
| `ReadyImpliesRunning`, `ConditionImpliesRunning`, `TimeoutClearsReady`, `ReadySignalsAgree` | Running sets both indicators. A recent Offline observation leaves both true. After timeout only the condition becomes false. An incompatible observation also leaves `ready=true` with a false condition. These traces need no failed API calls. | `linodemachine_controller.go:82,790`, `linodemachine_controller_helpers.go:97`, `api/v1alpha2/linodemachine_types.go:597` |
| `ReadyAfterList`, `PatchErrorReturned` | A failed list shadows `outErr`; a successful deferred patch can publish Ready despite the returned error. Conversely, after successful propagation, a failed deferred patch changes only the local variable, not the unnamed return values. | `linodemachinetemplate_controller.go:78,89,106,114` |

### Object storage

| Property | Witness | Source |
|---|---|---|
| `RevokeHasID` | Initial create fails after the finalizer is persisted. Deletion enters revocation with a nil ID. TLC checks the precondition of the Go dereference, not panic recovery. | `cloud/scope/object_storage_key.go:85`, `linodeobjectstoragekey_controller.go:146,183,283`, `cloud/services/object_storage_keys.go:57` |
| `ProtectedUntilPurge`, `ForcedDeletionFinishes` (safety and liveness) | Both deletions are pending. Revocation before force-purge invalidates the only credential. The key controller releases its own finalizer, but the bucket's hold and the bucket finalizer remain through every retry. This is a progress failure, not a TLC deadlock. | `linodeobjectstoragebucket_controller.go:168,209`, `linodeobjectstoragekey_controller.go:280`, `cloud/services/object_storage_buckets.go:74` |
| `ClearedRefFinishes` (liveness) | Clear `accessKeyRef` after protection was installed, then delete with `forceDeleteBucket=false`. The controller skips both releases on every attempt. | `linodeobjectstoragebucket_controller.go:168,228`, `internal/webhook/v1alpha2/linodeobjectstoragebucket_webhook.go:90` |
| `OldKeyRetired` | Old-key revocation fails but the new Secret, ID and generation are committed. Both keys are active while only the second is tracked. Automatic retirement is stronger than the current explicit log-and-continue policy. | `cloud/services/object_storage_keys.go:14`, `linodeobjectstoragekey_controller.go:199,268`, `cloud/scope/object_storage_key.go:166` |

## Properties that held within the models

- `ProtectedApply`, `OrderedRelease`, `SafeMembership`, `DurableCleanup`: in all 165 reachable lifecycle states, apply requires the resource finalizer, and release requires deletion, a completed delete handler and credential release. Nonempty observed membership blocks VPC and group delete requests. Managed cleanup leaves no resource when the ID was persisted. This excludes concurrent attachment after the read and assumes successful deletion removes the cloud object. See `util/reconciler/common/controller.go:321,360`, `linodevpc_controller.go:243` and `linodeplacementgroup_controller.go:174`.
- `TransitionTime`: for all three initial Ready statuses, intermediate Unknown or False, and all three final statuses, an unchanged final status retains its nonzero transition timestamp. See `util/reconciler/common/controller.go:102,216,229`.
- `RecoverLostInstance`, `MissingTXTBlocksExplicitDelete`: the label fallback removes the owned single match, and missing TXT blocks explicit deletion of a matching IP. Neither result proves ownership safety for other inputs.
- `CreatedBeforeBoot`, `ListErrorReturned`: boot follows creation in the modeled preflight path, and template list errors reach the caller. These are weaker than configuration success and accurate status reporting.
- `CleanAttach`, `ExternalTagPreserved`: with empty interfaces and no remaining attachment failure, both attach; the unrelated tag survives the single-write-failure model.
- `RankDecreases`, `PlacementConverges`: across all nine current/desired group pairs, each successful mutation decreases the number remaining: zero for a match, one if exactly one side is unassigned, two for different nonzero groups. Weak fairness of successful mutations excludes perpetual provider failure. See `linodemachine_controller.go:851`.
- `SyncedKeyUsable`, `RetainedDeletionFinishes`, `PurgedDeletionFinishes`: the synchronized Secret names an active key. Deletion finishes with an intact reference when retaining the bucket, or once force-purge has already succeeded. The pair model assumes same-namespace credentials, successful finalizer writes and no other dependents.
