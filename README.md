# Dockyards KubeVirt Operator

`dockyards-kubevirt` bridges the Dockyards backend with a KubeVirt/Talos provisioning stack. It watches all of the Dockyards CRs (Cluster, NodePool, Release, Workload, Node, Organization) that describe a customer environment and reconciles the matching Cluster API, Talos, and Gateway API resources so a workload cluster becomes reachable through the shared Gateway.

## Component diagram

```mermaid
flowchart TB
    User@{shape: rect, label: "User"}
    DockyardsBackend@{shape: rect, label: "dockyards-backend"}
    DockyardsKubevirt@{shape: rect, label: "dockyards-kubevirt"}
    NGINXController@{shape: rect, label: "ingress-nginx-controller"}
    WorkloadFlow@{shape: cloud, label: "Workload flow"}
    KubevirtFlow@{shape: cloud, label: "Kubevirt flow"}
    ContourFlow@{shape: cloud, label: "Project Contour flow"}
    DockyardsCluster@{shape: doc, label: "dockyards.io/v1alpha3 Cluster"}
    DockyardsNodePool@{shape: doc, label: "dockyards.io/v1alpha3 NodePool"}
    DockyardsRelease@{shape: doc, label: "dockyards.io/v1alpha3 Release"}
    DockyardsWorkload@{shape: doc, label: "dockyards.io/v1alpha3 Workload"}
    DockyardsNode@{shape: doc, label: "dockyards.io/v1alpha3 Node"}
    LoadBalancerService@{shape: doc, label: "core/v1 Service"}
    ClusterGatewayService@{shape: doc, label: "core/v1 Service"}
    WorkloadCluster@{shape: cloud, label: "Workload Cluster"}

    User -->|submits cluster request| DockyardsBackend
    DockyardsBackend -->|creates| DockyardsCluster
    DockyardsCluster -->|owns resources| DockyardsNodePool
    DockyardsCluster -->|binds ingress intent| DockyardsWorkload
    DockyardsCluster -->|defines nodes| DockyardsNode
    DockyardsCluster -->|is reconciled by| DockyardsKubevirt
    DockyardsNodePool -->|is reconciled by| DockyardsKubevirt
    DockyardsRelease -->|is reconciled by| DockyardsKubevirt
    DockyardsWorkload -->|is reconciled by| DockyardsKubevirt
    DockyardsNode -->|is reconciled by| DockyardsKubevirt
    DockyardsKubevirt -->|creates| ClusterGatewayService
    DockyardsKubevirt ---->|triggers| ContourFlow
    DockyardsKubevirt -->|triggers| KubevirtFlow
    DockyardsKubevirt -->|triggers| WorkloadFlow
    WorkloadFlow -->|reconciles| NGINXController
    ContourFlow -->|reconciles| ClusterGatewayService
    KubevirtFlow -->|drives| WorkloadCluster
    ClusterGatewayService -->|points to| LoadBalancerService
    LoadBalancerService -->|backs| NGINXController

    subgraph Management Cluster
        subgraph dockyards-system
            DockyardsRelease
            DockyardsBackend
            DockyardsKubevirt
            WorkloadFlow
        end
        subgraph kubevirt
            KubevirtFlow
        end
        subgraph Project Contour
            ContourFlow
        end
        subgraph Organization
            DockyardsNode
            DockyardsNodePool
            DockyardsWorkload
            DockyardsCluster
            ClusterGatewayService
            subgraph WorkloadCluster
                subgraph ingress-nginx
                    NGINXController
                    LoadBalancerService
                end
            end
        end
    end
```

The diagram highlights how the operator turns Dockyards CRs into Cluster API/KubeVirt/Talos artifacts, mirrors load balancer state from the remote workload cluster through a cluster cache, and wires the shared Gateway to the resulting services.

To keep the diagram compact, flow nodes aggregate the work that would otherwise span many edges:
- **Kubevirt Flow** bundles the cluster/node pool provisioning path: `DockyardsClusterReconciler` ensures a per-cluster `KubevirtCluster`, while every `DockyardsNodePoolReconciler` call produces `KubevirtMachineTemplate`, `TalosControlPlane`, `TalosConfigTemplate`, and `MachineDeployment` resources (plus the CDI-backed DataVolume/DataSource assets) for each node pool.
- **Workload Flow** abstracts the `DockyardsWorkloadReconciler` choreography that mirrors remote workload cluster services via `ClusterCache`, creates/patches the management-cluster `core/v1 Service`, and publishes HTTP/TLS routes to the shared gateway.
- **Project Contour Flow** groups the gateway-side wiring (the `ClusterGatewayService` plus the Project Contour DaemonSet/Ingress components) that front the workload services for users.

## Architecture context

### Management cluster orchestration
`dockyards-kubevirt` runs inside `dockyards-system` alongside `dockyards-backend` and watches every Dockyards resource that defines a customer environment. The reconcilers perform distinct roles:
- **`DockyardsClusterReconciler`** ensures a per-cluster `KubevirtCluster` with a Dockyards cluster owner reference, patches `cluster.x-k8s.io Cluster.spec.infrastructureRef` to that infra object, leaves CAPI ownership reconciliation to upstream CAPI, publishes the shared gateway as the API endpoint anchor, and installs the default ingress controller (`ingress-nginx`) unless `Cluster.spec.noDefaultIngressProvider` is set.
- **`DockyardsNodePoolReconciler`** bootstraps the KubeVirt/Talos templates for each node pool, wiring the appropriate machine templates, Talos configurations, and machine deployments.
- **`DockyardsReleaseReconciler`** downloads Talos installers, stores them in CDI `DataVolume`s, and publishes the downstream `DataSource` artifacts.
- **`DockyardsWorkloadReconciler`** owns the management-cluster `Service`, `HTTPRoute`, and `TLSRoute` objects, keeping gateway hostnames aligned with the Dockyards cluster DNS zones.
- **`DockyardsNodeReconciler`** mirrors node capacity totals (CPU, memory, storage) from the KubeVirt machines back into the Dockyards API nodes.
- **`DockyardsOrganizationReconciler`** marks organizations ready for onboarding once automation successfully observes them.

### KubeVirt and Talos provisioning
The controller stack keeps the KubeVirt and Talos artifacts aligned with the Dockyards cluster and node pool specs:
- The cluster reconciler ensures a `KubevirtCluster` exists for each Dockyards cluster.
- The cluster reconciler waits for the corresponding CAPI `Cluster`, then patches `spec.infrastructureRef` to `KubevirtCluster`. Upstream CAPI reconciles its own owner reference on that infrastructure object; this controller preserves it.
- The node pool reconciler maintains `KubevirtMachineTemplate`, `TalosControlPlane`, `TalosConfigTemplate`, and `MachineDeployment` templates in sync with the node pool spec, release images, and shared config patches (Multus, custom node IPs, etc.).
- Wiring `Cluster.spec.controlPlaneRef` is handled by the component that creates the CAPI `Cluster`; `DockyardsNodePoolReconciler` only reconciles the `TalosControlPlane` object.
- `KubevirtCluster` and `TalosControlPlane` resources are labeled with `dockyards.io/cluster-name` and `dockyards.io/organization-name` to simplify ownership queries.
- The release reconcilier creates/updates a CDI `DataVolume` and downstream `DataSource` that hold the latest Talos installer payload.
- The node reconciler reads each `KubevirtMachine` to publish resource totals back into the Dockyards nodes.

#### Per-cluster root disk storage class

By default, root and additional VM disks use the global `--data-volume-storage-class-name` value.

To override this per Dockyards cluster, set `spec.advanced.kubevirt.dataVolumeStorageClassName` on the owning `dockyards.io/v1alpha3 Cluster`:

```yaml
apiVersion: dockyards.io/v1alpha3
kind: Cluster
metadata:
  name: example
  namespace: customer-a
spec:
  advanced:
    kubevirt:
      dataVolumeStorageClassName: fast-ceph-block
```

Notes:
- This affects root and additional VM disks created from NodePool machine templates.
- Talos installer cache `DataVolume`s created by `DockyardsReleaseReconciler` still use the global setting.

#### Per-cluster Talos installer URL override

By default, NodePools boot from the default Talos installer release `DataSource`.

To force a cluster to use a fully custom upstream Talos installer image URL, set `spec.advanced.kubevirt.talos.installImage.url` on the owning `dockyards.io/v1alpha3 Cluster`.

You can also set `spec.advanced.kubevirt.talos.installImage.size` to control the CDI installer cache `DataVolume` request size.

```yaml
apiVersion: dockyards.io/v1alpha3
kind: Cluster
metadata:
  name: example
  namespace: customer-a
spec:
  advanced:
    kubevirt:
      talos:
        installImage:
          url: https://example.invalid/talos/openstack-amd64.raw.xz
          size: 45Gi
```

Notes:
- The node pool reconciler creates a cluster-scoped CDI `DataVolume` from that URL and keeps a matching CDI `DataSource` wired to it.
- `installImage.size` controls `DataVolume.spec.storage.resources.requests.storage` for that installer cache (defaults to `8Gi` when omitted).
- KubeVirt machine templates for that cluster consume the override `DataSource` automatically.
- Changing the URL creates a new `DataVolume` and repoints the `DataSource` to it.
- Empty or missing values fall back to the default Talos release `DataSource`.

#### Per-cluster Talos config compatibility version

By default, Talos bootstrap configuration is generated using the global `--talos-version-default` value (defaults to `v1.12`).

For testing, the config compatibility version and optional Talos OS upgrade image are read from annotations on the owning `dockyards.io/v1alpha3 Cluster`:

```yaml
apiVersion: dockyards.io/v1alpha3
kind: Cluster
metadata:
  name: example
  namespace: customer-a
  annotations:
    talos.dockyards.io/talos-version: v1.12
    talos.dockyards.io/upgrade-installer-image: factory.talos.dev/metal-installer/<schematic-id>:v1.13.0
```

Notes:
- `talos.dockyards.io/talos-version` sets the Talos configuration compatibility contract. If missing or empty, resolution is `--talos-version-default` -> built-in `v1.12`.
- `talos.dockyards.io/upgrade-installer-image` is optional and sets the Talos installer container image used by CABPT to upgrade existing nodes. Use an explicit, full Talos version image tag (for example, `v1.13.0`).
- Keep the config compatibility version at `v1.12` while upgrading the OS to `v1.13`; advance the contract separately after the nodes have upgraded.
- `installImage.url` above remains a CDI boot-disk image URL for provisioning VMs; it is not the installer image used to upgrade a running node.
- Invalid non-empty annotation values fail reconciliation (no silent fallback).
- With `--enable-in-place-updates`, worker Talos templates are immutable: when the effective Talos config changes, the controller creates a new `TalosConfigTemplate` revision and updates `MachineDeployment` to reference it. Without the flag the template is updated in place, as before, and no rollout starts. See [In-place updates](#in-place-updates).

#### In-place updates

Everything that exists for Cluster API in-place updates is behind the `--enable-in-place-updates` controller flag. **Without it the controller behaves as it did before in-place updates**, and the Talos version and installer image annotations above only act when you set them:

| | Without the flag (default) | With the flag |
|---|---|---|
| A running machine gets its external address late | The bootstrap data is patched and the machine is deleted, so that the machine that replaces it boots with the address. One machine of a role is replaced at a time. | The address is added to the running node in place, see below. |
| The Talos API of a running node | Never contacted. | Contacted only when needed, see below. |
| Worker `TalosConfigTemplate` | Updated in place. No revisions, no rollout. | A new immutable revision per change, which `MachineDeployment` moves to. |
| Worker `MachineDeployment` rollout budget | Left alone. | `maxSurge: 0` and `maxUnavailable: 1`. |

If you turn the flag off after it was on, a worker pool that moved to a template revision stays on it and the template is updated in place, so turning it off never rolls the workers. A rollout budget of exactly `maxSurge: 0` and `maxUnavailable: 1` is put back to the standard `maxSurge: 1` and `maxUnavailable: 0`. Any other budget is left as it is.

CAPI's `InPlaceUpdates` and `RuntimeSDK` feature gates and the CABPT runtime extension must also be enabled; unsupported changes can still require replacement.

##### External node IP configuration on running machines

With the flag, a running machine that is missing its allocated external IP gets it in place. The Cluster API machine controller (`ClusterAPIMachineReconciler`) patches the bootstrap Secret and updates only the address in the active Talos configuration. Existing routes and other machine configuration documents are preserved, and the apply uses `NO_REBOOT`.

The node is contacted only when there is a reason to:

- **A Cluster API in-place update is pending** for the machine, shown by the update markers on its Machine or TalosConfig. The active Talos configuration is read on every check, whether or not it was repaired before, since CABPT may reapply a regenerated configuration without the address. Checks repeat every five seconds, and any error leaves the claim Pending with reason `RetryingIPConfiguration`. CABPT's bootstrap config-hash annotation and installer configuration are preserved.
- **The configuration has not been applied yet**: the claim has no recorded `status.appliedConfigHash`, or it differs from the hash of the current bootstrap data, or the claim is not Ready. This covers an address allocated late, a claim made before the hash was recorded, and a regeneration that lands just after an update has finished.

Otherwise nothing is done. A machine whose recorded configuration is current needs no call to the node and no live read: it is decided from the cache. The hash covers the interface, the address, CABPT's config-hash annotation and the bootstrap data.

Outside an update, temporarily unreachable nodes (connection failures and timeouts) also remain Pending with reason `RetryingIPConfiguration` and are retried every ten seconds. Only permanent errors, such as an invalid configuration or a missing talosconfig secret, set the claim to Failed. A successfully repaired claim can be Ready while its Machine is still Updating.

This is automatic address repair, not atomic preservation: a concurrent CABPT apply can briefly remove the address again. Route restoration remains managed by the LinkConfig controller in `dockyards-talos`.

##### Worker rollout budget

With the flag, worker MachineDeployments use `maxSurge: 0` and `maxUnavailable: 1`, which lets Cluster API update existing eligible Machines in place without first creating a temporary surge Machine.

#### Per-cluster network interface multiqueue

To enable KubeVirt virtio network multiqueue per Dockyards cluster, set `spec.advanced.kubevirt.networkInterfaceMultiqueue` on the owning `dockyards.io/v1alpha3 Cluster`:

```yaml
apiVersion: dockyards.io/v1alpha3
kind: Cluster
metadata:
  name: example
  namespace: customer-a
spec:
  advanced:
    kubevirt:
      networkInterfaceMultiqueue: true
```

Notes:
- This sets `Domain.Devices.NetworkInterfaceMultiQueue` on generated `KubevirtMachineTemplate` VM specs.
- If not set, the controller uses `--network-interface-multiqueue-default` (defaults to `true`).
- The cluster override can force either `true` or `false` regardless of the global default.
- Existing `KubevirtMachineTemplate` objects are not rewritten; this applies when templates are created.

#### Per-nodepool taints

To apply Kubernetes node taints per NodePool, set `spec.nodeTaints` on the `dockyards.io/v1alpha3 NodePool`.

```yaml
apiVersion: dockyards.io/v1alpha3
kind: NodePool
metadata:
  name: workers
  namespace: customer-a
spec:
  nodeTaints:
    node-role.kubernetes.io/worker: "hz:NoSchedule"
    node.kubernetes.io/unreachable: ":NoExecute"
```

Notes:
- Values must be formatted as `<value>:<effect>`.
- `effect` must be one of `NoSchedule`, `PreferNoSchedule`, or `NoExecute`.
- Empty taint values are allowed by using `:<effect>`.
- The legacy object format (`value`/`effect`) is not supported.
- Invalid taints return a reconciliation error.

### Workload ingress and Gateway API integration
`DockyardsWorkloadReconciler` grants the shared gateway the HTTP/TLS routes and core/v1 services that front a workload cluster service. It uses `clustercache.ClusterCache` to watch the remote services that the workload cluster creates and patches their LoadBalancer IPs so that the management cluster service status always advertises the gateway address. Once the gateway has an address the reconciler builds HTTPRoute/TLSRoute objects that advertise every customer DNS zone recorded on the owning Dockyards cluster, keeping the gateway in sync with the workload for both HTTP and TLS traffic.

#### Per-cluster workload gateway parentRef

By default, workload `HTTPRoute`/`TLSRoute` resources use the global `--gateway-name` and `--gateway-namespace` values.

To override this per Dockyards cluster, set `spec.advanced.gateway.parentRef` on the owning `dockyards.io/v1alpha3 Cluster`:

```yaml
apiVersion: dockyards.io/v1alpha3
kind: Cluster
metadata:
  name: example
  namespace: customer-a
spec:
  advanced:
    gateway:
      parentRef:
        name: tenant-gateway
        namespace: tenant-gateway-system
```

Notes:
- Both `name` and `namespace` must be set; if either is missing/empty the controller falls back to the global gateway flags.
- This override applies to workload route parent refs and gateway lookup in `DockyardsWorkloadReconciler`.

`DockyardsClusterReconciler` also ensures the workload cluster has a default ingress controller by creating a per-cluster Dockyards `Workload` named `<cluster>-ingress-nginx` using the `ingress-nginx` `WorkloadTemplate` in the configured public namespace.

- Set `Cluster.spec.noDefaultIngressProvider: true` to skip creating/patching that default `ingress-nginx` workload.
- This flag does not delete an existing `<cluster>-ingress-nginx` workload; remove it manually if you previously installed the default ingress controller.
- The `--workload-ingress` flag controls whether the operator waits for a shared Gateway IPv4 address and pins the `ingress-nginx` service `loadBalancerIP` to that address; disabling it still installs `ingress-nginx` but leaves its values unmodified.

## Key components
- **`DockyardsClusterReconciler`** (`controllers/dockyardscluster_controller.go`) ensures a per-cluster `KubevirtCluster` with a Dockyards cluster owner reference, patches CAPI `Cluster.spec.infrastructureRef`, leaves CAPI ownership reconciliation to upstream CAPI, sets API endpoint status from the shared gateway context, creates the default `ingress-nginx` workload unless disabled, and publishes the API `TLSRoute`.
- **`DockyardsNodePoolReconciler`** (`controllers/dockyardsnodepool_controller.go`) ensures `KubevirtMachineTemplate`, Talos control/worker templates, and `MachineDeployment` objects match the `NodePool` spec, wiring releases, storage classes, config patches, and NodePool conditions so Talos can bring up control plane and worker replicas.
- **`DockyardsReleaseReconciler`** (`controllers/dockyardsrelease_controller.go`) watches Talos releases, downloads the installer into a CDI `DataVolume`, creates a `DataSource`, and gives the data source creator RBAC so the Talos bootstrap can access the payload.
- **`DockyardsWorkloadReconciler`** (`controllers/dockyardsworkload_controller.go`) mirrors the workload cluster services into the management cluster, patches their LoadBalancer statuses through `ClusterCache`, and owns the HTTPRoute/TLSRoute objects that bind them to the gateway.
- **`DockyardsNodeReconciler`** (`controllers/dockyardsnode_controller.go`) reads `KubevirtMachine` templates to update the Dockyards node resource with current CPU/Memory/Storage totals.
- **`DockyardsOrganizationReconciler`** (`controllers/dockyardsorganization_controller.go`) flips the `Ready` condition once automation observes an organization that can be auto-assigned.

## Requirements

- Go 1.25+ and controller-runtime tooling (already captured by `go.mod`).
- A management cluster with the Dockyards CRDs, CDI, KubeVirt, Talos providers, Gateway API, and the shared gateway installed.
- Access to Talos release metadata in the Dockyards namespace so the release reconciler can keep the installer data volume up to date.

## Development

```bash
go test ./...
go build ./...
```

`main.go` wires all reconcilers together, loads the Dockyards config map (`dockyards-system` by default), and starts the `clustercache.ClusterCache` that lets the workload reconcilier observe remote services.

### Dockyards config map keys

The controller reads selected keys from the Dockyards ConfigMap (configured via `--config-map` / `--dockyards-namespace`):

 - `dockyards-kubevirt.env.HTTP_PROXY`, `dockyards-kubevirt.env.HTTPS_PROXY`, `dockyards-kubevirt.env.NO_PROXY`
 - `dockyards-kubevirt.ntp.servers` (comma-separated NTP servers for Talos `TimeSyncConfig`)
 - `dockyards-kubevirt.ptp.devices` (comma-separated PTP device names for Talos `TimeSyncConfig`)

## Deployment

1. Build/push `dockyards-kubevirt` and update the OCI repository referenced by the Dockyards installer (`dockyardsctl` already points to `public.ecr.aws/sudosweden/dockyards-kubevirt`).
2. Deploy the controller into a cluster where `dockyards-system` hosts the Dockyards CRDs, Gateway, Talos providers, and the shared gateway; configure the CLI flags (`--config-map`, `--gateway-name`, `--gateway-namespace`, `--dockyards-namespace`, etc.) to match your installation.
3. Ensure the Talos release data sources and `NodePool` specs match the storage classes and networks you expose to KubeVirt so that machine templates and Talos configs can be generated automatically.

Note: if a specific Dockyards cluster should use a different root disk storage class than the global `--data-volume-storage-class-name`, set `spec.advanced.kubevirt.dataVolumeStorageClassName` on that cluster.

Note: for testing, a Dockyards Cluster can override Talos config compatibility and set the optional OS upgrade target with the `talos.dockyards.io/talos-version` and `talos.dockyards.io/upgrade-installer-image` annotations.

Note: if a specific Dockyards cluster should bind workload `HTTPRoute`/`TLSRoute` to a different Gateway than the global `--gateway-name`/`--gateway-namespace`, set `spec.advanced.gateway.parentRef.name` and `spec.advanced.gateway.parentRef.namespace`.

## Troubleshooting

- Check `dockyards-kubevirt` logs for errors reconciling Talos templates or the ClusterCache watcher failing to connect to a workload cluster.
- Confirm Gateway objects have an IPv4 address before the workload reconciler attempts to publish HTTP/TLS routes; missing addresses delay ingress readiness conditions.
- Verify that CDI `DataVolume`s created by the release reconciler succeed and expose a `DataSource` before the node pool reconcilers try to reference them.
