# Local control plane resolution (skip DNS propagation)

When a cluster uses [DNS based apiserver Load Balancing](./dns-loadbalancing.md), the control
plane endpoint (e.g. `test-cluster-abc123.test.net`) only resolves once the A/AAAA records
propagate through Linode/Akamai DNS. During bootstrap this adds an indeterminate delay before
nodes and tooling can reach the apiserver.

To remove that delay, CAPL **automatically** mirrors the ready control plane node IPs into a
headless `Service` and matching `EndpointSlices` in the management cluster for every DNS-type
`LinodeCluster`. These objects are inert: a headless Service (`clusterIP: None`) creates no
kube-proxy rules and is never resolved unless you explicitly point CoreDNS at it. They are
owned by the `LinodeCluster`, so they are garbage collected when the cluster is deleted.

For a cluster `test-cluster-abc123` in namespace `default`, CAPL maintains:

| Object | Name | Notes |
|--------|------|-------|
| `Service` (headless) | `test-cluster-abc123` | port 6443, no selector |
| `EndpointSlice` | `test-cluster-abc123-ipv4` | one entry per ready node IPv4 |
| `EndpointSlice` | `test-cluster-abc123-ipv6` | created only when IPv6 IPs exist |

All are labeled `app.kubernetes.io/managed-by: cluster-api-provider-linode`.

## Opt-in via CoreDNS

Configure the management cluster's CoreDNS to serve the zone from these Services using the
[`k8s_external`](https://coredns.io/plugins/k8s_external/) plugin with the `headless` directive.
Because `k8s_external` expects `<service>.<namespace>.<zone>`, use `rewrite` to insert the
namespace so the real endpoint (`<subdomain>.<rootdomain>`) keeps working:

```corefile
test.net {
    kubernetes cluster.local
    rewrite continue {
        name regex (.*)\.test\.net {1}.default.test.net
    }
    k8s_external test.net {
        headless
    }
    fallthrough
}
```

With this, a query for `test-cluster-abc123.test.net` resolves immediately from the
management cluster's live state, returning all control plane node IPs in round-robin —
identical to the external records, but with no propagation wait.

## Verify

```bash
kubectl get svc,endpointslices -l app.kubernetes.io/managed-by=cluster-api-provider-linode

# resolve against the management cluster's CoreDNS
kubectl run -it --rm dig --image=alpine --restart=Never -- \
    sh -c "apk add -q bind-tools && dig +short test-cluster-abc123.test.net"
```
