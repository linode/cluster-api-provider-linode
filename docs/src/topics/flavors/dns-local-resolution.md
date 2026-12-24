# Local control plane resolution (skip DNS propagation)

When a cluster uses [DNS based apiserver Load Balancing](./dns-loadbalancing.md), the control
plane endpoint (e.g. `test-cluster-abc123.test.net`) only resolves once the A/AAAA records
propagate through Linode/Akamai DNS. During bootstrap this adds an indeterminate delay before
nodes and tooling can reach the apiserver.

To remove that delay, CAPL **automatically** mirrors the control plane endpoint into a
headless `Service` and matching `EndpointSlices` in the management cluster for every DNS-type
`LinodeCluster`. These objects are inert: a headless Service (`clusterIP: None`) creates no
kube-proxy rules and is never resolved unless you explicitly point CoreDNS at it. The
`Service` is owned by the `LinodeCluster` and the `EndpointSlices` by the `Service`, so they
are garbage collected when the cluster is deleted.

CAPL reconciles this inventory before, and independently of, public DNS publication. If the
Linode or Akamai DNS API fails, the `Service` and `EndpointSlices` are still created and kept
up to date; publication of the public records is retried separately.

For a cluster with endpoint `test-cluster-abc123.test.net` in namespace `default`, CAPL
maintains:

| Object | Name | Notes |
|--------|------|-------|
| `Service` (headless) | `capl-test-cluster-abc123-<hash>` | apiserver port, no selector |
| `EndpointSlice` | `capl-test-cluster-abc123-<hash>-ipv4` | exists only while IPv4 backends exist |
| `EndpointSlice` | `capl-test-cluster-abc123-<hash>-ipv6` | exists only while IPv6 backends exist |

All are labeled `app.kubernetes.io/managed-by: cluster-api-provider-linode`, and the `Service`
carries the full endpoint hostname, in lower case, in the
`infrastructure.cluster.x-k8s.io/control-plane-endpoint-host` annotation.

The `Service` name is `capl-`, then the DNS subdomain (so `dnsSubDomainOverride` and
`dnsUniqueIdentifier` apply), then `-` and a hash of the full endpoint hostname. A Service name
must be a single DNS label, so the subdomain is lowercased, each run of characters other than
letters and digits becomes a single `-`, and it is shortened to fit 63 characters. For
example, `api.prod` becomes `capl-api-prod-<hash>`. The hash keeps apart hostnames that would
otherwise share a name, such as `api.zone-a.example` and `api.zone-b.example`, or
`api.prod.example.com` and `api-prod.example.com`. Do not derive the name yourself: find the
`Service` by its annotation, as shown below.

When the endpoint hostname changes, or the cluster stops using DNS load balancing, CAPL
deletes the `Service` it created. CAPL refuses to modify a `Service` or `EndpointSlice` of the
same name that it does not own, and reports an error on the `LinodeCluster` reconcile instead.

### Which addresses are published

The inventory holds the same addresses as the public A/AAAA records:

- Only `ExternalIP` machine addresses: the public IPv4 address, and the public IPv6 address
  (the VPC IPv6 address when the VPC has public IPv6). VPC and private addresses are left out,
  because a management cluster outside the workload VPC cannot route to them.
- The oldest control plane machine (by creation time, then name) is published as soon as it
  has an address. Every
  readiness signal that comes from the workload cluster (KubeadmControlPlane machine
  conditions, Node readiness) needs a client to reach the apiserver through this hostname
  first, so waiting for one would deadlock bootstrap.
- Every other control plane machine is published only once its readiness checks pass: the
  KubeadmControlPlane apiserver, controller-manager, scheduler and etcd conditions, or the
  Machine `Ready` condition when the Machine is not owned by a KubeadmControlPlane. A
  replacement node is not handed out before its apiserver is serving. If the oldest machine
  is being deleted, no machine is exempt: the next one is published once it is ready, or once
  the deleted machine's `LinodeMachine` is gone.
- A machine is removed as soon as its `Machine` or `LinodeMachine` starts deleting, which is
  before CAPI drains it, so clients stop picking it during a rollout.

## Opt-in via CoreDNS

Configure the management cluster's CoreDNS to answer for the endpoint hostname from these
objects with the [`k8s_external`](https://coredns.io/plugins/k8s_external/) plugin and its
`headless` option. `k8s_external` answers for `<service>.<namespace>.<zone>`, so a
[`rewrite`](https://coredns.io/plugins/rewrite/) rule maps the endpoint hostname to the
`Service`, and `answer auto` restores the original name in the response.

First look up the `Service` name for the hostname, written in lower case, for example
`test-cluster-abc123.test.net` in namespace `default`:

```bash
kubectl get service -n default -l app.kubernetes.io/managed-by=cluster-api-provider-linode \
  -o jsonpath='{range .items[?(@.metadata.annotations.infrastructure\.cluster\.x-k8s\.io/control-plane-endpoint-host=="test-cluster-abc123.test.net")]}{.metadata.name}{end}'
```

Then add a `rewrite` rule for each hostname, with that `Service` name in place of
`capl-test-cluster-abc123-<hash>`, and one `k8s_external` block for the root domain to the
existing `.:53` server block, next to the `kubernetes` plugin:

```corefile
.:53 {
    errors
    rewrite name exact test-cluster-abc123.test.net capl-test-cluster-abc123-<hash>.default.test.net answer auto
    kubernetes cluster.local in-addr.arpa ip6.arpa {
        pods insecure
        fallthrough in-addr.arpa ip6.arpa
    }
    k8s_external test.net {
        headless
        fallthrough
    }
    forward . /etc/resolv.conf
    cache 30
}
```

`fallthrough` inside `k8s_external` passes every other name in `test.net` on to `forward`, so
it still resolves through public DNS. Plugin order in a server block is fixed by CoreDNS, so
`rewrite` always runs before `kubernetes` and `k8s_external`.

The `rewrite` rule takes the endpoint hostname away from public DNS. If the `Service` has no
addresses, or does not exist, `k8s_external` falls through and `forward` sends the rewritten
name (`capl-test-cluster-abc123-<hash>.default.test.net`) upstream, not the original one. The
hostname then does not resolve at all, even when its public records exist. Add the rule only
while the inventory can answer, and remove it when it cannot:

- Wait for the `<service>-ipv4` or `<service>-ipv6` `EndpointSlice`. CAPL creates a slice only
  when it has addresses, and deletes it when the last one is removed.
- Drop the rule when the `Service` is deleted: CAPL deletes it when the hostname changes or
  the cluster stops using DNS load balancing.

With this, a query for `test-cluster-abc123.test.net` from the management cluster returns
the published control plane addresses as soon as CAPL records them: the same set as the
public records, without waiting for them to be published or to propagate.

## Verify

```bash
kubectl get svc,endpointslices -l app.kubernetes.io/managed-by=cluster-api-provider-linode

# resolve against the management cluster's CoreDNS
kubectl run -it --rm dig --image=alpine --restart=Never -- \
    sh -c "apk add -q bind-tools && dig +short test-cluster-abc123.test.net"
```
