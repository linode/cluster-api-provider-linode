# Performance review

Static review of the CAPL worktree on 2026-12-28: controllers, scopes, cloud services, admission webhooks, event mapping, allocation helpers and tracing. Dependency behavior was checked against the pinned versions: linodego v3.0.1, controller-runtime v0.23.3, Cluster API v1.12.4 and AWS S3 SDK v1.114.6.

**The findings establish unnecessary work and scaling risks, not measured production bottlenecks.** No benchmark, CPU/heap profile, live API workload or cluster experiment was run. Request counts and complexity below are derived from control flow. `[INFERENCE]` marks projected runtime consequences. Priorities are recommended investigation/fix order, not measured latency rankings.

The [state-machine analysis](./state-machines.md) covers correctness separately. Its TLC results are not performance measurements. Some findings below combine unnecessary work with a correctness problem; preserving lifecycle and multi-tenant isolation takes precedence over making those paths faster.

## Highest-priority investigations

### 1. Reconcile-local HTTP transports discard connection pools

**Evidence:** `cloud/scope/common.go:92` creates an `http.Client` and a new `http.Transport` for each Linode client. `cloud/scope/machine.go:56`, `cloud/scope/common.go:80` and `cloud/scope/cluster.go:54` construct clients for each scope. The cluster scope constructs both Linode clients and an Akamai DNS client regardless of the selected load-balancer mode.

The custom transport sets TLS configuration but not `IdleConnTimeout`. Go defines zero as no idle timeout, unlike `http.DefaultTransport`'s finite timeout. Scope `Close` methods patch Kubernetes objects; they do not close transport idle connections. Admission has the same pool-lifetime issue: `internal/webhook/v1alpha2/webhook_helpers.go:87` supplies a client with no transport, and linodego's `NewClient` installs a fresh `http.Transport` in that case.

**Cost:** requests within a scope can reuse connections, but subsequent scopes cannot reuse that scope's pool. `[INFERENCE]` This adds connection/TLS setup and can retain idle sockets and associated goroutines until the peer closes them. It is not evidence of a permanent leak or a measured socket count.

Client-local SDK caches are also recreated. linodego caches `GetRegion` and `GetType` results, but its cache is initialized in each `NewClient`. Similar machine admission requests therefore do not share those cached results (`internal/webhook/v1alpha2/linodemachine_webhook.go:134`).

**Direction:** retain reconcile-local authentication while sharing long-lived, concurrency-safe transports with an explicit idle policy. Separate pools by TLS trust/configuration as required. Do not share a mutable SDK client that `ConfigureLinodeClient` changes between tenants. Construct DNS clients only for paths that need them. Any shared reference-data cache needs bounded lifetime, endpoint/credential isolation and a rotation policy.

**Validate:** repeated requests to a local keep-alive server; count connections, allocations and idle goroutines across scope creation/close. Cover different endpoints, CAs and credentials before comparing throughput.

### 2. S3 purge accumulates the entire bucket and can repeat a failed page indefinitely

**Evidence:** `cloud/services/object_storage_objects.go:263` and `:301` append identifiers from every page to one slice, then issue one `DeleteObjects` request. Both retain all identifiers until listing finishes. The [S3 DeleteObjects contract](https://docs.aws.amazon.com/AmazonS3/latest/API/API_DeleteObjects.html) permits at most 1,000 keys per request, including version-specific deletes.

**Cost:** for `K` objects/versions/delete markers, identifier storage and the eventual request payload are `O(K)`, rather than bounded per batch. `[INFERENCE]` On an endpoint enforcing that limit, a large bucket can be completely listed before its oversized deletion request fails; another reconciliation repeats the work. Endpoint behavior was not exercised against Linode.

There is a separate progress problem at `:309–316`: with `ignoreNotFound=true`, a recognized `NotFound` or `Forbidden` error is ignored and a nil page causes `continue`. The pinned SDK's `ListObjectVersionsPaginator.NextPage` returns on error **before** changing its pagination state. `HasMorePages` therefore remains true. `cloud/services/object_storage_buckets.go:79` invokes this path with error suppression enabled.

`[INFERENCE]` Repeated recognized errors can occupy a bucket worker and repeatedly request the same page until the error changes or cancellation takes effect. There is no controller-level delay inside this loop. This is not necessarily a CPU-only busy loop: each iteration can perform network I/O.

**Direction:** delete in bounded batches with bounded retained identifiers; handle partial per-object errors before advancing. A confirmed missing bucket should terminate successfully. Do not treat a genuine authorization failure as successful absence. Verify continuation-token behavior when deleting while listing.

**Validate:** extend the existing cases in `cloud/services/object_storage_objects_test.go:429` and `:965` with multi-page inputs at 1,000/1,001 identifiers, mixed versions and markers, partial delete errors, repeated missing/forbidden responses, and cancellation. Assert bounded request size and forward progress, not just a nil return.

### 3. Instance creation is serialized across the network per token

**Evidence:** `internal/controller/linodemachine_controller_helpers.go:1613` holds `PostRequestCounter.Mu` while checking the limit, sending `CreateInstance`, processing its response and, on a duplicate-label response, calling `ListInstances`. The mutex is shared by token hash (`util/ratelimits.go:79`).

**Cost:** one create/recovery critical section can run at a time for a token. Ignoring other overhead and quota limits, its throughput ceiling is approximately `1 / mean critical-section duration`, regardless of a higher machine worker count. `sync.Mutex.Lock` is not context-aware; a waiting reconciliation cannot cancel that wait. The configured default is ten workers (`cmd/main.go:71`).

`[INFERENCE]` Several same-token creates can consume the worker pool while waiting for a slow request, delaying unrelated machine updates or other tenants that share that pool. Increasing concurrency does not remove this serialization.

**Direction:** preserve the quota invariant with short, synchronized permit reservations and a bounded number of in-flight creates. Reconcile response headers conservatively when responses arrive out of order. Do not merely unlock before the request: without a reservation mechanism that would allow oversubscription.

**Validate:** controlled-delay fake HTTP responses for same-token and different-token requests; measure simultaneous requests, worker wait time, cancellation and handling of reordered rate-limit headers.

### 4. NodeBalancer reconciliation repeats VPC reads and uses the wrong backend snapshot for additional ports

**Evidence:** `internal/controller/linodecluster_controller_helpers.go:43` lists nodes for only the API-server configuration, then calls `AddNodesToNB` for each control-plane machine. `cloud/services/loadbalancers.go:408` resolves the same subnet inside that loop. With a direct VPC ID, `getSubnetID` performs `GetVPC` (`:203`). The pinned SDK does not apply its reference-data cache to `GetVPC`.

For `C` eligible control-plane machines, an otherwise unchanged backend pass performs `C` equivalent VPC reads instead of one. This count excludes preflight, pagination and retries. With a VPC reference, these are repeated Kubernetes object reads instead, normally served by the manager cache.

`processAndCreateNodeBalancerNodes` (`:358`) also compares **every port** against that one API-server-config snapshot. Existing nodes in additional configurations are not in it. `[INFERENCE]` Repeated reconciliations can attempt already-completed additional-port creates, producing avoidable requests and possibly errors. The exact API response was not measured.

**Direction:** resolve shared subnet data once per pass; obtain backend snapshots per configuration and compare by configuration plus address. Use a set for membership rather than scanning the node list for every machine/port. The present local comparison cost is `O(C × P × B)` for `P` desired ports and `B` nodes in the supplied snapshot; control-plane populations are usually small, so network correctness and repeated calls come first.

**Validate:** reconcile unchanged backends twice with multiple configurations. The second pass should create nothing and resolve the shared subnet once. Include different backends per port rather than supplying a combined mock list that the real endpoint cannot return.

## Avoidable work on common reconciliation paths

### 5. Unordered tag construction triggers order-only cloud updates

**Evidence:** `internal/controller/linodemachine_controller_helpers.go:1843` builds the desired tags by iterating a Go map. `internal/controller/linodemachine_controller.go:824` compares that slice to the cloud slice with order-sensitive `slices.Equal`.

**Cost:** the same tag set can produce a different order and trigger `UpdateInstance` even though membership has not changed. `[INFERENCE]` This consumes API quota on otherwise unchanged machine reconciliations; frequency depends on tag count, map iteration and the API's returned order. No probability or update rate is established by this review.

**Direction:** compare sets or compare consistently canonicalized copies without mutating shared input. Preserve externally managed tags. Separately, fix the failed-update ownership-loss scenario documented in the state-machine analysis; deterministic order alone does not fix it.

**Validate:** identical tag membership in different orders must not cause a cloud mutation. Actual additions/removals must still reconcile, including failure followed by retry.

### 6. Template reconciliation scans unrelated machines and allocates patch snapshots before detecting a change

**Evidence:** `internal/controller/linodemachinetemplate_controller.go:114` lists every LinodeMachine in the namespace, then filters the template annotation in memory. For each matching machine it creates a `patch.Helper` (`:128`) before checking whether tags, firewall or placement group differ. Cluster API's helper deep-copies the object at construction.

**Cost:** each pass scans `M` machines in the namespace, even if only `m` belong to the template, and creates `m` patch snapshots even when no propagation is necessary. The Kubernetes list normally uses the cache, so this is primarily scanning/copying cost, not one server request per machine.

The deferred status writer (`:89`) always calls the template's `SetCondition`, which supplies a fresh transition timestamp (`api/v1alpha2/linodemachinetemplate_types.go:84`). Unlike LinodeCluster and LinodeMachine, this type does not implement the Cluster API condition-setter interface. It takes the generic status-patch path. Its watch (`:175`) does not exclude status-only changes.

`[INFERENCE]` If the serialized timestamp changes, the status patch can enqueue another namespace scan. This is **not** proof of an unconditional endless loop: timestamps serialize at second precision, so a fast follow-up in the same second can become a no-op. Slower passes crossing seconds are the important case.

**Direction:** use a namespace-scoped field index for the template annotation, detect changes before constructing a patch helper, and preserve transition time when the condition status is unchanged. Suppress only events known to be irrelevant; preserve deletion and metadata behavior.

**Validate:** a namespace containing multiple templates, unchanged repeated reconciliations across a second boundary, and a real tag/firewall/group update. Observe status patches and work-queue events as well as list results.

### 7. Broad cluster watches amplify changes into work for every machine

**Evidence:** `internal/controller/linodemachine_controller.go:1151` watches LinodeCluster changes without filtering on fields consumed by the machine controller. `linodeClusterToLinodeMachines` and `requestsForCluster` (`internal/controller/linodemachine_controller_helpers.go:499,542`) list the owning cluster's Machines and enqueue their infrastructure references.

In controller-runtime v0.23.3, `EnqueueRequestsFromMapFunc.Update` maps both old and new objects before deduplicating request keys. Thus an accepted cluster update can invoke this list-and-map path twice. Deduplication prevents duplicate keys from becoming independent work immediately; it does **not** undo the mapping cost. The cluster controller also reacts to all control-plane Machine updates (`internal/controller/linodecluster_controller.go:554`), not just address or readiness changes.

**Cost:** an irrelevant cluster change can yield `O(N)` mapping/enqueue work for `N` machines. When those machines reconcile, a running legacy-interface machine normally reads the instance and its firewall attachments; Linode Interfaces adds interface enumeration and per-interface firewall reads (`internal/controller/linodemachine_controller.go:777,893`). Queue coalescing means event count is not the same as completed reconcile count.

**Direction:** filter on relevant old/new fields while retaining endpoint, network, credentials, pause, ownership and deletion transitions. Apply similar field-aware filtering to control-plane events. Do not replace all predicates with `GenerationChangedPredicate`: relevant metadata and status changes exist.

**Validate:** distinguish an irrelevant condition/message update from an endpoint, credential or pause change. Count mapper invocations, unique queue keys and actual reconciles separately.

### 8. Firewall dependency changes scan all firewalls; unchanged reconciles still write rules and status

**Evidence:** `internal/controller/linodefirewall_controller_helpers.go:46` lists all LinodeFirewalls across namespaces for an AddressSet or FirewallRule event, then scans rules and references in `buildRequests`. Update mapping can perform that scan for both old and new objects. The watches are registered at `internal/controller/linodefirewall_controller.go:86`.

For `F` firewalls and an average of `R` inspected references/rules, dependency lookup is `O(F × R)` per mapping rather than proportional to actual dependents. These are cache scans and object copies, not necessarily API-server network lists.

For an existing firewall, `updateFirewall` (`internal/controller/linodefirewall_controller_helpers.go:202`) reads the firewall and unconditionally updates its rules. `reconcileFirewall` then unconditionally writes enabled/disabled status (`:144`). Even when nothing changed, this path makes one read and two mutation calls.

**Direction:** add reverse-reference field indexes, retaining cross-namespace references and both old/new dependencies. Compare canonical desired rules and status with the current provider state before writes; preserve rule order where it is semantically significant. Keep deliberate drift detection rather than trusting only a cached desired hash.

**Validate:** a change to a shared AddressSet should find all and only its dependents. An unchanged provider response should cause no mutations; external rule/status drift should still be repaired. The repository already uses a field index for DNS FQDN uniqueness (`internal/webhook/v1alpha2/linodecluster_webhook.go:64`).

## Feature-specific and lower-priority costs

### 9. DNS reconciliation re-reads records already fetched in the same pass

**Evidence:** `cloud/services/domains.go:183` finds the domain and lists its matching records. It then calls `CreateDomainRecord` for each desired option; that helper lists records again for the exact name/type/target (`:478`). On Akamai, pruning fetches A and AAAA sets (`:113`), then `EnsureAkamaiDNSEntries` fetches the same record sets separately for each desired address (`:222`).

**Cost:** for `E` desired options including TXT, an unchanged Linode create/ensure pass uses `2 + E` list calls before any pagination, rather than reusing its domain/record snapshot. Akamai similarly repeats a record-set read for each address. Local pruning also repeatedly uses slice membership tests (`:165`). This concerns control-plane DNS addresses, not all worker addresses.

**Direction:** build one reconcile-local index of records or record sets, calculate the desired delta and apply only changes. Retain ownership checks and error handling; the ownership weaknesses in the state-machine report must not be made faster without being fixed.

**Validate:** repeated, unchanged dual-stack inputs; pending/not-ready machines; removed addresses; and another cluster's ownership TXT. Count reads per record set, not just writes.

### 10. Bootstrap payload work precedes rate-limit rejection, and cleanup is repeated after success

**Evidence:** `reconcilePreflightCreate` builds create options before calling `createInstance` (`internal/controller/linodemachine_controller.go:618`). Building options resolves/compresses bootstrap data and can upload it to S3 (`internal/controller/linodemachine_controller_helpers.go:1330,1343`). Only afterward does `createInstance` inspect the shared POST limit (`:1618`).

The running-machine path calls `deleteBootstrapData` on every eligible update (`internal/controller/linodemachine_controller.go:841`). Configuring an Object Store is enough to trigger cleanup; it does not remember that this machine used inline data or was already cleaned. `cloud/services/object_storage_objects.go:143` tries each configured credential reference, and `:186` starts each attempt with `HeadObject`.

**Cost:** an already-known exhausted quota can be discovered after repeated compression, allocation and upload. After cleanup, eligible reconciliations still resolve credentials, construct clients and issue HEADs for missing objects. With primary and secondary references, both are checked. This is per reconciliation, not a claim that the controller polls periodically forever.

**Direction:** add a cheap early quota check without removing the synchronized check/reservation at request time. Reuse payload work only with an explicit data/credential identity and presigned-URL expiry policy. Record completed cleanup if doing so preserves restart recovery and cleanup in every attempted bucket. Do not blindly remove HEADs: versioned buckets and the existing Forbidden handling need review.

**Validate:** an exhausted quota should avoid an upload when exhaustion is already known. Cover retries after timeout, expired URLs, credential rotation, dual-bucket fallback and repeated reconciliation after successful cleanup.

### 11. VLAN allocation has quadratic cost per dense allocation and cubic cumulative work

**Evidence:** `util/vlanips.go:95` starts each search at the first address in the `/8` and calls `slices.Contains` on the entire allocation slice for each candidate. Addresses are appended. `getClusterIPs` (`:77`) also holds the global map mutex while loading existing cluster addresses through a Kubernetes list.

**Cost:** with `k` consecutively allocated addresses stored in allocation order, the next allocation performs `k(k+1)/2 + k` string comparisons. Allocating `N` consecutive addresses from empty therefore takes `O(N³)` comparisons in total. The search holds a per-cluster mutex. On first access, a slow list while holding the global mutex also delays other clusters' allocator lookups.

This is limited to VLAN-backed provisioning; it is not a cost of the default VPC path.

**Direction:** represent membership with a set and retain a next-candidate cursor or free-address structure. Initialize cluster state without holding the global mutex across the list, while ensuring only one state is published per cluster. Preserve restart reconstruction, allocation uniqueness and any intended address-reuse policy.

**Validate:** benchmark small dense/sparse populations and concurrent cluster initialization; check uniqueness and restart reconstruction as correctness obligations. A set alone improves membership but still rescans the prefix unless the cursor strategy also changes.

### 12. Tracing builds argument maps and attributes even for non-recording spans

**Evidence:** `hack/templates/opentelemetry.go.gotpl:32` always starts a span and calls its decorator when configured, constructing parameter/result maps. There is no `IsRecording` guard. Generated methods show this directly, for example `observability/wrappers/linodeclient/linodeclient.gen.go:1252`. Decorators then build attribute slices (`observability/wrappers/runtimeclient/decorator.go:36`).

**Cost:** map construction, interface boxing and attribute preparation are performed even when a span cannot record them. `[INFERENCE]` This is a plausible allocation cost on high-volume cache/API wrappers, but it is lower priority than avoidable network calls and has not been profiled. Exporter `none` and a non-recording sampler are not interchangeable configurations.

**Direction:** measure allocations for recording and non-recording spans, then guard expensive decoration and error attribute construction where appropriate. Change the generation template, not the generated wrappers. Preserve recording-span metadata and error visibility.

**Validate:** scoped wrapper benchmarks with a no-op provider, an always-off sampler and a recording provider. Confirm that any guard changes only work that cannot be recorded.

## Limits and checks against false positives

- A call to `scope.Close` is not by itself evidence of an HTTP PATCH. Cluster API's patch helper computes differences. Its condition merge uses Kubernetes `SetStatusCondition`, which preserves transition time when status is unchanged. Do not generalize the template finding to every controller or claim an unconditional cluster/machine status feedback loop.
- The shared VPC/firewall/placement-group controller already preserves the original Ready transition timestamp when the final status is unchanged (`util/reconciler/common/controller.go:229`).
- Kubernetes list/get calls through the default manager client are normally cache-backed. They still cost selection, traversal and copying; they are not automatically API-server requests. SDK list calls may generate multiple HTTP requests through pagination, so the counts above are explicitly logical call counts unless stated otherwise.
- Object storage bucket ACL reconciliation already compares current ACL/CORS before updating (`cloud/services/object_storage_buckets.go:56`). Existing VPC subnet reconciliation already indexes by ID and label (`internal/controller/linodevpc_controller_helpers.go:112`). Neither should be reported as blindly rewriting every field or universally quadratic.
- Raising concurrency, Kubernetes QPS or retry frequency is not a demonstrated fix. It can amplify duplicate cloud calls, mutex contention and quotas. Measure work eliminated before tuning those limits.

## Validation strategy

Start with connection reuse, bounded/progressing purge and same-token create contention. Next remove incorrect or order-only writes, then unnecessary work per event. Optimize local allocations only after profiles show their significance.

Use the existing [distributed tracing](../topics/distributed-tracing.md) support to attribute cloud operations to reconciles, with explicit sampling. Collect per-controller reconcile counts/durations, queue depth and queue delay, request counts by operation/status, transport connection counts, mutex wait time and heap allocations. Compare unchanged reconciliation with actual spec changes; a lower request count achieved by missing drift or cleanup is not an improvement.

No benchmark functions were found in the reviewed Go sources, and the reviewed Mise configuration has no dedicated performance task. Add a narrowly scoped `mise run` task before introducing reproducible benchmarks; do not bypass the repository task policy with ad hoc `go test` or live-cloud load. Use controlled local/fake endpoints and small inputs first. Cluster measurements require explicit environment authorization.

This review changes documentation only. No production code, benchmark, test or infrastructure was changed, and no build/test task was run for it.
