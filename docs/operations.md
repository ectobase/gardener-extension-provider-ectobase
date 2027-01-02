# Operating an Ectobase Shoot

## Preflight

Use a non-production seed and a dedicated tenant. Start with one worker in one zone.

1. Choose a seed that can reach central and a private registry. Label the seed `ectobase.dev/routed=true` after verifying reachability. Deploy a matching operating system extension and [Calico extension](https://github.com/gardener/gardener-extension-networking-calico/blob/master/example/20-network.yaml) or another encapsulating CNI. Arrange DNS, ingress and backups separately.
2. On central, create a tenant namespace. Match the names of the compute MachineClass and storage VolumeClass to the profile. CPU, GPU and memory must reflect that MachineClass. The VolumeClass must support persistent OCI imports, the full virtual size of the OS disk and the 2 MiB config disk. Check storage and network availability in every chosen cell.
3. Label cells with the profile’s selectors. Use distinct, nonoverlapping zones. The worker’s region and zone labels feed Kubernetes scheduling. Changing a selector or resolved disk image rolls the corresponding pool.
4. Provide a **routed IPv4** EVPN Network with DHCP, gateway, DNS and egress to the Shoot API server, VPN and image registries. Check from a VM. EVPN alone supplies an isolated L2 segment with source filtering. Configure CNI encapsulation and subtract its overhead from the actual network MTU in `Infrastructure.status.providerStatus.mtu`. Keep node, pod and service CIDRs disjoint.
5. The UEFI guest must support virtio, systemd, containerd, the node agent and the chosen user-data format. Test the actual image with an OpenStack `config-2` volume before deploying a Shoot. Configure cloud-init to prefer ConfigDrive before NoCloud, or build an OpenStack Ignition image that also sets the hostname from metadata. The hypervisor may expose a separate empty `cidata` disk. The guest’s node name must equal the MCM Machine name.
6. Reserve a private, TLS-only bootstrap repository per Shoot. Grant a single writer pull, push and manifest delete. Deny anonymous reads, including direct blob access, and enable garbage collection. Keep manifests until VM deletion. Restrict pull access in central to the volume provider. The temporary ISO staging volume in the sidecar is memory-backed. Imported disks still contain sensitive bootstrap credentials.

## Access boundaries

Use the machine provider’s [central role](https://github.com/ectobase/machine-controller-manager-provider-ectobase/blob/d5e3ad2daa4ad32189fd11353d99f80c4e255a885f6ac96a5f50b0a03c7daffa/example/central-rbac.yaml) and [the extension’s node role](../example/central-rbac.yaml). Replace `tenant-a` consistently. For existing Networks the machine role already grants `get`. Only for managed Networks add `create` and `delete` to its EVPN rule. Never let a tenant write NetworkLeases, grants or status. Store two separate registry pull Secrets in central if the OS disk and bootstrap disk both require credentials. Configure the volume provider’s `secretNamespaces` accordingly.

In the garden project namespace, use your secret manager to populate [the template](../example/credentials.yaml). Keep live values out of Git and logs.

| Secret data | Who uses it |
| --- | --- |
| `endpoint`, `namespace`, optional `caBundle` | Central HTTPS API origin, tenant namespace and PEM trust roots. Shared by the extension and the two controllers. |
| `token` | The `gardener-machines` service account, including the network role. |
| `nodeToken` | The `gardener-nodes` service account. Only `get` on tenant Machines and NetworkLeases. This is the only token projected from this Secret into the node controller. |
| `bootstrapRepository`, `bootstrapUsername`, `bootstrapPassword`, optional `bootstrapCA` | MCM’s dedicated registry path without tag, writer credentials and optional PEM trust roots. |
| `bootstrapPullSecret` | Name of the read-only central registry Secret for importing config drives. `pullSecret` under the profile’s image selects the OS image reader. |

Only trusted operators should control endpoint, CA, registry, token and profile values. The controller initiates connections to these destinations from the seed. Use network policies to restrict egress. Leave `privateNetworks` disabled unless you need private addresses. Enabling it requests the seed’s private-network policy for the extension, MCM and cloud controller pods. Keep endpoint, tenant and registry path stable through deletion. Rotate tokens before expiry. Verify the synchronized Secret in the Shoot namespace after a credential rotation. Never add `userData` to it. MCM merges a separate OS Secret into the request.

## Register and create

1. Publish matching images and the Helm chart from reviewed revisions. Use [the Extension example](../example/extension.yaml) in the garden **runtime** cluster. Replace demonstration tags with actual versions and pin the OCI chart by digest. `injectGardenKubeconfig` enables Gardener’s ShootState fallback on restore. Restrict the extension to trusted seeds. Treat the seed service account as a seed administrator. Its ClusterRole grants Secret read, write and deletion in **every namespace**, including system and unrelated namespaces. It also manages Machine resources and ManagedResources and registers a mutating webhook. The seed ManagedResource also grants permission to patch the scale of the MCM Deployment and delete Pods in that Shoot namespace. Gardener uses this during hibernation, restore and recovery of stuck MCM Pods.
2. Apply [the CloudProfile](../example/cloudprofile.yaml) to the **virtual garden**. Replace Kubernetes and Garden Linux versions, class names, zone selectors, image references and pull Secret names. The image version is illustrative. Ensure it resolves to an OS extension and guest tested together. Use a digest when possible.
3. After provisioning the Secret apply [the CredentialsBinding](../example/credentialsbinding.yaml), then [the Shoot](../example/shoot.yaml). Keep `AutoRollingUpdate`. Omit `controlPlaneConfig` and worker `providerConfig`. Check the first Node before enabling more workers.
4. Inspect the seed. Check the extension heartbeat Lease and webhook configuration. In the Shoot namespace verify Infrastructure, ControlPlane, Worker, their LastOperation fields and the two control-plane ManagedResources. Confirm `machine-controller-manager-provider-ectobase` is present inside the MCM Deployment.

```sh
kubectl --context seed -n "$SHOOT_NAMESPACE" get infrastructures,controlplanes,workers,managedresources
kubectl --context seed -n "$SHOOT_NAMESPACE" get machineclasses,machinedeployments,machines
kubectl --context central -n "$TENANT" get networks.evpn.ectobase.dev,networkleases.evpn.ectobase.dev
kubectl --context shoot get nodes -L topology.kubernetes.io/region,topology.kubernetes.io/zone
```

## Network ownership and capacity

The example uses a pre-existing `blue` network which survives deletion. A managed network uses the following `infrastructureConfig.network` instead. Provide routing independently before expecting a worker to join.

```yaml
name: lab-workers
class: evpn
managed: true
cidr: 10.12.0.0/24
mtu: 1450
```

To diagnose missing addresses, ask the EVPN operator to check the Network VNI claim and the Machine’s attachment grant. The lease should reference the grant UID. Compare the Network UID, VNI, MTU and addresses in its context with the Network and lease. The IP and MAC claims should point to the same Machine UID and interface. The provisioning and node roles do not need access to these provider records. See the [paired test](../test/integration/pair_evpn_test.go) for the checks.

After initial reconciliation, preserve namespace, network name, class and ownership mode. The controller records the Network UID and refuses to replace or delete a successor. The MCM driver checks the UID before making disks and before requesting a VM. Central resolves the attachment by name. Reserve the name through worker removal to avoid a [replacement after the last UID check](https://github.com/ectobase/machine-controller-manager-provider-ectobase/issues/5). Managed networks carry the Shoot UID and are deleted after workers release their leases. Force deletion can leave resources. Inspect ownership before manual cleanup.

Explicit worker zones restrict placement. An omitted list selects the region’s zones in profile order, excluding zones that mark the machine type or root volume type unavailable. Explicit lists containing an unavailable zone and pools without a compatible zone are rejected. Pin zones to keep placement stable if profile availability changes. Minimum and maximum replicas are split across them. Each deployment needs a positive rollout budget. If splitting leaves a zone with both limits at zero, it gets one surge replica or one unavailable replica if surge is forbidden. Size quotas for parallel zonal rollouts.

An image reference change creates a new class for each affected zone. For existing deployments the extension makes the class and its OS Secret visible to the seed controller before Gardener [lists the class names](https://github.com/gardener/gardener/blob/v1.156.1/extensions/pkg/controller/worker/genericactuator/actuator_reconcile.go#L77-L87). This lets the Worker finish even if MCM has already [pruned the old MachineSet](https://github.com/gardener/machine-controller-manager/blob/v0.63.1/pkg/controller/deployment_sync.go#L568-L605). Gardener still waits for the target MachineSet, checks failures and replica health and removes old classes. Check that the new VM’s root Volume references the expected image before retiring the previous image.

After a scale-down, check the remaining Machines and their Central resources directly. The Worker can report success as soon as the desired replicas are available while MCM is still deleting the excess Machine. Wait for its Node, VM, disks and bootstrap tag to disappear before reusing capacity.

## Hibernation and wake-up

Hibernation removes the workers and their VM disks. Keep workload data on separate persistent storage. Allow time for Central to finish releasing the Machines and Volumes. [The machine provider](https://github.com/ectobase/machine-controller-manager-provider-ectobase/pull/8) uses a shared two-minute limit per delete call to avoid reporting normal finalization delays as failed operations. If a Worker reports a failed deletion, check Central finalizers, Volume holders and access to the private registry. Leave fencing and grant cleanup to Central.

Check the seed MachineDeployment and MCM Deployment for zero desired replicas. The worker class, OS data and original Network should remain. On wake-up, verify a new Machine and provider ID, matching Node, Ready status and bootstrap token revocation. Keep provider-owned disk names reserved through cleanup. [Central resolves the disk names](https://github.com/ectobase/machine-controller-manager-provider-ectobase/issues/10) after the driver's final identity checks.

## Migration

Keep the original pools, zones, tenant, network and registry available until restore finishes. The extension stores active images in Worker provider status. The `ectobase-worker-images` Secret referenced by `status.resources` carries the image mappings and the non-secret specs and node templates of live MachineClasses. It is a Secret so a principal allowed to edit ConfigMaps cannot change what the extension restores. The gardenlet transfers this Secret and the Infrastructure state with the network UID. Gardener owns Worker state and the compressed machine snapshot. Before migrating a source installed with an older extension, reconcile its Worker with the updated extension and verify that `status.resources` references a Secret; a snapshot that still references the old ConfigMap cannot be safely restored. If restore has already failed with that snapshot, reconcile the source and start a fresh target restore attempt. Gardener may have populated the target Worker's state already, so merely retrying that Worker may leave the old snapshot in place. Reset target Worker state only through a deliberate recovery procedure that preserves the live Machine snapshot.

If an image reference or selector changes during migration, existing Machines and active MachineSets still need their original class. The target restores both revisions before starting MCM. It binds the classes to the target seed’s credential Secret and current pool OS data. No credential values or bootstrap payloads travel in the snapshot Secret. Keep old images available until the rollout completes. A later reconcile drops classes that Gardener has removed.

When a restored Machine uses the previous class, the extension pauses the MachineDeployment in the same API write that sets its new class. This also applies when retrying an interrupted import with an existing deployment. [MCM issues a token before looking up the existing VM](https://github.com/gardener/machine-controller-manager/blob/v0.63.1/pkg/util/provider/machinecontroller/machine.go#L390-L409). On the transition to Running, MCM [attempts to revoke it](https://github.com/gardener/machine-controller-manager/blob/v0.63.1/pkg/util/provider/machinecontroller/machine_util.go#L965-L1000). MCM logs deletion errors and can still mark the Machine Running. Starting the rollout too early can delete a Pending Machine and leave this credential valid until expiry.

The extension records the Worker UID and snapshot digest in the Worker annotation `ectobase.provider.extensions.gardener.cloud/restored-snapshot` after importing the Machines and MachineSets. A retry of that snapshot continues reconciliation without recreating retired Machines. Gardenlet clears the snapshot after success. A temporary `ectobase.provider.extensions.gardener.cloud/adopting-snapshot` annotation identifies which deployment pauses the extension owns.

After adoption, the extension reads the Worker and CloudProfile again. If the image mapping changed during adoption, the extension stages the latest class and OS data. It updates the class and releases the pause in one write. If the profile changes again during staging, the extension leaves the affected deployment paused and retries with the new profile.

If adoption stalls, check the desired MCM replica count, Machine phases, provider IDs, Nodes and the previous class. Allow up to two minutes per attempt. A failed or retiring Machine no longer blocks the rollout. The controller leaves an operator’s pause alone. Keep both annotations intact during recovery. Verify that no bootstrap token for a retired worker remains in the Shoot’s `kube-system` namespace. Inspect only metadata and expiry. Never print a token.

After restore the seed Machine has a new Kubernetes UID. Its provider ID must still end in the original seed Machine UID. Check that the Node has the same provider ID, that the Central VM, disks and NetworkLease have retained their UIDs, and that only one Machine is running for each original worker before any new rollout. The private bootstrap tag uses the original UID through deletion. See the [migration checks](../test/integration/pair_migration_test.go) for these comparisons.

Before starting MCM, the extension checks any existing Machine against the saved provider ID, class and deployment. It also checks the class, selector and deployment of an existing MachineSet. A name collision, incompatible class, missing historical mapping or missing deployment for a live Machine stops restore. Check the original ShootState, UID, pool names and zone order. Recover the matching profile and snapshot before retrying. Do not edit the Machine provider ID to work around an identity mismatch.

## Planned host and cell drains

The driver leaves the eviction strategy unset. **Keep it unset for Gardener workers.** With
`External`, Central waits indefinitely for another controller to replace the worker.
The cloud-node controller only reports what it sees. MCM starts ordinary termination by
accepting deletion before it drains the Node, and can force progress after retries. This
path cannot guarantee cancellation or respect for a blocked PodDisruptionBudget.

To investigate a Machine already waiting for external replacement, compare the worker identities.
Use the Shoot for the first command, the seed for the second and Central for the third.

```sh
kubectl --context "$SHOOT" get node "$NODE" -o custom-columns='ID:.spec.providerID,CENTRAL:.metadata.labels.gardener\.ectobase\.dev/central-machine-uid'
kubectl --context "$SEED" -n "$SHOOT_NAMESPACE" logs deployment/cloud-controller-manager --since=30m | grep 'Central is waiting for worker replacement'
kubectl --context "$CENTRAL" -n "$TENANT" get machines.compute.ectobase.dev "$NODE" -o json | jq '{uid: .metadata.uid, generation: .metadata.generation, strategy: .spec.evictionStrategy, requests: [.status.conditions[]? | select(.type == "EvictionRequested") | {status, reason, observedGeneration}]}'
```

The label records the Central Machine UID at Node initialization. It survives a seed move
alongside the provider ID. Older Nodes may lack it, and an existing value is preserved.
Node labels are mutable. Never use one to authorize eviction or deletion.

The cloud-node controller checks initialized Nodes on startup and at five-minute intervals
while running. For a bound MCM worker it confirms a current `HostDrain` or `CellDrain`
with a second Machine read after resolving the address. The record can repeat. A short
request can disappear between checks. An identity conflict, a failed lookup or a missing
or zero Machine generation suppresses the diagnostic. Central versions without
[Machine generation tracking](https://github.com/ectobase/ectobase/issues/55) require manual inspection.
Recheck the live Machine UID, placement and drain with the operator before intervening.

## Acceptance and recovery

- A Ready worker must have `ectobase://<tenant>/<machine>/<original-seed-uid>`, the correct instance type and topology, the IP in `<central-uid>.net0.<network>` and no `node.cloudprovider.kubernetes.io/uninitialized` taint. The controller checks the lease against the central Machine UID and Network owner. Resolve identity conflicts before retrying. For an unauthorized lookup check `nodeToken` expiry. A forbidden lookup means the tenant Role or binding needs attention. A missing lease can mean that EVPN allocation is still in progress.
- For a VM without a Node, check the guest console, selected datasource, hostname, clock, MTU, DNS, registry and VPN reachability. Do not copy bootstrap data into an issue. If a bootstrap token expired, replace the Machine. Repeated creates retain the original disk.
- Test scale-out and cross-host pod traffic, replacement after an image change, hibernation, wake-up and seed migration. During migration the Shoot RBAC and tenant resources should survive. Restore should preserve provider IDs.
- Delete the Shoot with both providers still installed. Wait for Machine deletion, release of the NetworkLease and its address claims, both Volume releases, removal of the bootstrap manifest by tag and digest and managed Network cleanup. Confirm existing networks and unrelated VMs remain. Inspect leftover labels and private tags after any forced cleanup. Unregister the extension only when no Shoot depends on it.
