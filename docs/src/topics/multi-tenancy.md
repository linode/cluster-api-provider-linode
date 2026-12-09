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

For LinodeCluster, LinodeMachine, LinodeVPC, LinodeFirewall, and LinodePlacementGroup, add an optional `apiurl` key to the referenced Secret to use a different Linode resource API endpoint.
For example, `apiurl: https://api.example.local` uses that endpoint with the Secret's `apiToken`.
The URL may include an API version such as `/v4beta`. An empty or omitted `apiurl` uses the controller endpoint.
The referenced Secret's `apiToken` is used as-is, including an empty value. It never falls back to
the controller token when the Secret exists. The Linode SDK handles URL parsing.
If the referenced Secret does not exist, reconciliation still fails and admission still skips
API-backed checks.

Changing the URL does not migrate existing cloud resources. The override is not applied to DNS or Object Storage clients.
Linode DNS still uses the referenced Secret's `dnsToken`, falling back to its `apiToken` if `dnsToken` is missing or empty.

## LinodeMachine

For LinodeMachines, credentials set on the LinodeMachine object will override any credentials supplied by the owner
LinodeCluster. This can allow cross-account deployment of the Linodes for a cluster.
