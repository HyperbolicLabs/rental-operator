# Common operations

Recipes for day-to-day use. Field details are in [Custom resources](resources.md).

- [List everything the operator manages](#list-everything-the-operator-manages)
- [Pick a region and fabric](#pick-a-region-and-fabric)
- [Open custom ports](#open-custom-ports)
- [Cap the hourly price](#cap-the-hourly-price)
- [Terminate but keep the object as a record](#terminate-but-keep-the-object-as-a-record)
- [Delete the object but keep the rental running](#delete-the-object-but-keep-the-rental-running)
- [Hand a running rental to a GPURental](#hand-a-running-rental-to-a-gpurental)
- [Reboot all nodes](#reboot-all-nodes)
- [Name it in the dashboard](#name-it-in-the-dashboard)
- [Authorize SSH keys](#authorize-ssh-keys)
- [Before you delete the cluster](#before-you-delete-the-cluster)

## List everything the operator manages

Every kind is in the `hyperbolic` category:

```console
kubectl get hyperbolic -A
```

Short names work too: `hpc` (ProviderConfig), `hcpc` (ClusterProviderConfig), `gpr` (GPURental), `gpa` (GPUAvailability).

## Pick a region and fabric

```yaml
spec:
  gpuType: h200
  gpuCount: 16          # multi-node
  region: us-southeast-3
  networkType: infiniband
```

Omit `region` to get the cheapest available one, and `networkType` to let the operator pick an available fabric.

## Open custom ports

Forge regions only:

```yaml
spec:
  gpuType: h100
  gpuCount: 8
  ports: [8080, 8443, 6006]
```

They open directly on the instance's public IP at the same numbers (`status.openPorts`). Ports cannot be changed after creation. To change them, delete and recreate.

## Cap the hourly price

```yaml
spec:
  maxPriceCentsPerHour: 3000   # refuse to create above $30/hr
```

## Terminate but keep the object as a record

```yaml
spec:
  terminated: true    # permanently releases the GPUs; cannot be unset
```

The object becomes read-only. To rent again, create a new GPURental.

## Delete the object but keep the rental running

To hand a rental to another system, or when the API key is gone and the operator cannot terminate it:

```yaml
spec:
  deletionPolicy: Orphan
```

Without it, a GPURental whose credentials can't be read stays in `Terminating` with a `TerminationBlocked` event that explains how to proceed: restore the Secret, or set `deletionPolicy: Orphan` and terminate the rental in the dashboard. If the Secret disappears while the operator is running (as in `kubectl delete namespace`), the operator still terminates with the last key it read for that ProviderConfig.

## Hand a running rental to a GPURental

A GPURental never takes over a rental it did not create, even one with the same name. To manage an existing rental with a GPURental, for example one you left running with `deletionPolicy: Orphan` or whose object you restored from a backup, create a GPURental with the rental's `gpuType`, `gpuCount` and name (`displayName`). It stays `Blocked` with `RentalNotAdopted` and rents nothing. Then set the rental's id, from the dashboard, on its status:

```console
kubectl patch gpurental train-run-42 --subresource=status --type merge \
  -p '{"status":{"rentalId":"<rental id>"}}'
```

The operator picks it up within 5 minutes. From then on the rental is the GPURental's: deleting the object terminates it. This needs permission to patch `gpurentals/status`, which the bundled editor and admin roles do not include. Give it only to people who may take over any rental on the account, and check that no other GPURental has the same `status.rentalId`.

## Reboot all nodes

Increase `spec.rebootGeneration`:

```console
kubectl patch gpurental train-run-42 --type merge \
  -p "{\"spec\":{\"rebootGeneration\":$(( $(kubectl get gpurental train-run-42 -o jsonpath='{.spec.rebootGeneration}') + 1 ))}}"
```

## Name it in the dashboard

```yaml
spec:
  displayName: team-a-sweep-42
```

The operator uses this label to find its rental if a create's outcome is unknown, so keep it unique within the account. While another active rental has the same name, GPU type and count, the GPURental rents nothing and stays `Blocked` with `RentalNotAdopted`. The default, `<metadata.name>-<6 characters of the UID>`, is always unique.

## Authorize SSH keys

Save each person's key with an SSHKey and list the ones a rental should accept:

```yaml
apiVersion: compute.hyperbolic.ai/v1alpha1
kind: SSHKey
metadata:
  name: alice
spec:
  providerConfigRef: { name: default }
  publicKey: ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGV4YW1wbGUta2V5LXJlcGxhY2Utd2l0aC15b3VycyEh alice@laptop
---
apiVersion: compute.hyperbolic.ai/v1alpha1
kind: GPURental
metadata:
  name: train-run-42
spec:
  providerConfigRef: { name: default }
  gpuType: h100
  gpuCount: 8
  sshKeyRefs:
    - name: alice
```

Edit `sshKeyRefs` on a running rental to give or take away access without a restart. The operator attaches added keys and detaches removed ones, and leaves alone any key it did not attach, such as the one the account authorized by default. Some rentals don't allow key changes. The API refuses, the rental keeps the keys it has, and `Synced` says `SSHKeyChangeRejected`.

## Before you delete the cluster

Delete your GPURentals first. `kind delete cluster`, or losing a cluster any other way, removes the operator too, and nothing is left to terminate the rentals. They keep billing until you terminate them in the [dashboard](https://app.hyperbolic.ai).

```console
kubectl delete gpurentals --all -A --wait
```
