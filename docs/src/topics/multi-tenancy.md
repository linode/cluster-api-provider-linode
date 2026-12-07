# Multi-Tenancy

CAPL can manage multi-tenant workload clusters across Linode accounts. Custom resources may reference an optional Secret
containing their Linode credentials (i.e. API token) to be used for the deployment of Linode resources (e.g. Linodes,
VPCs, NodeBalancers, etc.) associated with the cluster.

The following example shows a basic credentials Secret:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: linode-credentials
stringData:
  apiToken: <LINODE_TOKEN>
```

```admonish warning
The Linode API token data must be put in a key named `apiToken`!
```

Which may be optionally consumed by one or more custom resource objects:

```yaml
# Example: LinodeCluster
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha2
kind: LinodeCluster
metadata:
  name: test-cluster
spec:
  credentialsRef:
    name: linode-credentials
  ...
---
# Example: LinodeVPC
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha2
kind: LinodeVPC
metadata:
  name: test-vpc
spec:
  credentialsRef:
    name: linode-credentials
  ...
---
# Example: LinodeMachine
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha2
kind: LinodeMachine
metadata:
  name: test-machine
spec:
  credentialsRef:
    name: linode-credentials
  ...
---
# Example: LinodeObjectStorageBucket
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha2
kind: LinodeObjectStorageBucket
metadata:
  name: test-bucket
spec:
  credentialsRef:
    name: linode-credentials
  ...
---
# Example: LinodeObjectStorageKey
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha2
kind: LinodeObjectStorageKey
metadata:
  name: test-key
spec:
  credentialsRef:
    name: linode-credentials
  ...
```

Secrets from other namespaces by additionally specifying an optional
`.spec.credentialsRef.namespace` value.

```admonish warning
If `.spec.credentialsRef` is set for a LinodeCluster, it should also be set for adjacent resources (e.g. LinodeVPC).
```

## API endpoint override

### Linode API

For LinodeCluster, LinodeMachine, LinodeVPC, LinodeFirewall, and LinodePlacementGroup, add an optional `apiurl` key to the referenced Secret to use a different Linode API endpoint.
For example, `apiurl: https://api.example.local` uses that endpoint with the Secret's `apiToken`.
The URL may include an API version such as `/v4beta`.
An empty or omitted `apiurl` uses the controller endpoint.
An `apiurl` override requires a non-blank `apiToken` in both admission and reconciliation.

The referenced Secret's `apiToken` is used as-is and never falls back to the controller token when the Secret exists.
Without a URL override, an explicitly empty token clears the client token.
Changing the URL does not migrate existing cloud resources.

### Admission webhook

Admission behaves differently from reconciliation.
If `credentialsRef` is omitted, admission performs API-backed checks using the controller credentials.
If `credentialsRef` is configured but its Secret does not exist, admission performs local validation and skips API-backed checks.
If the referenced Secret exists and its credentials are valid, admission performs API-backed checks using the Secret's token and honors its `apiurl` where supported.

### DNS

The referenced Secret may specify a separate `dnsurl`. If `dnsurl` is missing or empty, it falls back to `apiurl`.
If both URLs are missing or empty, DNS uses the controller endpoint.
Likewise, `dnsToken` falls back to `apiToken` if it is missing or empty.
A `dnsurl` requires either a non-empty `dnsToken` or `apiToken` fallback.
The DNS token fallback is applied whenever a referenced Secret is used, whether or not a URL override is present.
This prevents controller credentials from being paired with an overridden endpoint.

### Object Storage

Object Storage reconciliation still reads `apiToken` from its referenced Secret, but does not apply that Secret's `apiurl`; it uses the controller's configured Linode API endpoint.

## LinodeMachine

For LinodeMachines, credentials set on the LinodeMachine object will override any credentials supplied by the owner
LinodeCluster. This can allow cross-account deployment of the Linodes for a cluster.
