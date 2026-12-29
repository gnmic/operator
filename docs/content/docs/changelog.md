---
title: "Changelog"
linkTitle: "Changelog"
weight: 6
description: >
  Changes that matter when upgrading gNMIc Operator
---

## 0.7.0

### Validation

**Before upgrading:** nothing to do. Objects that break a rule below keep working as before. They can be edited, with a warning that names the problem, and deleted. Only a change that adds a problem is refused.

- A Cluster scaled to 0 replicas can be deleted. Before, the webhook refused the removal of its finalizer.
- A Subscription's `history.start` must not be after `history.end`. Before, the check was the wrong way round: it refused valid ranges and accepted inverted ones.
- `streamSubscriptions` no longer needs `mode`; the default is `STREAM`.
- `grpcTunnel.port` must differ from `api.restPort` and `api.gnmiPort`.
- New Clusters cannot have a dot in their name, or more than 46 characters, 45 with `grpcTunnel`. Such Clusters were accepted before, but never deployed.

### Subscriptions and pipelines

**Before upgrading:** look for Subscriptions with `streamSubscriptions`. Such a group collected nothing when a member had a `mode`, `encoding` or `prefix`, or when the group had `paths` too. After the upgrade it collects, next to its members, so their data arrives twice. Remove the group if you do not want it.

- `streamSubscriptions` works, whatever the members set. What applies is in [Grouping Subscriptions]({{< relref "user-guide/subscription#grouping-subscriptions" >}}).
- A Subscription with `history` stopped every change to the whole Cluster, because no gNMIc version can read it. Now only the Pipeline that uses it is left out, with reason `InvalidConfiguration`.
- `grpcKeepAlive.permitWithoutStream` of a TargetProfile takes effect. It never reached gNMIc before. Targets that set it reconnect once.
- gNMIc releases after 0.50.0 refuse the whole configuration over a `streamSubscriptions` group or a `grpcKeepAlive` as older operators send them. Upgrade the operator before the collectors.
- Pipelines have a `Warning` condition and event for subscriptions gNMIc cannot use.
- The same warning announces a change in 0.8.0 for incomplete pipelines. Without outputs, or without subscriptions, their targets use those of other pipelines today. 0.8.0 leaves such pipelines out, or serves them over gNMI only if they lack outputs and the Cluster has `api.gnmiPort`.

### TargetSource

**Before upgrading:** the first run may add Targets for devices on pages that were missed before. Check `maxTargets` and `podCapacity`.

- A device that is listed with an unusable value, such as a typo in the address, keeps its Target. Before, the Target was deleted.
- Nothing is deleted while the source lists a device without a usable name. `Ready` is then `False` with reason `UnnamedDevice`. If your inventory has such items on purpose, leave them out with `mapping.items`.
- All forms of the `Link` header are followed. Before, some were missed and the Targets on the other pages deleted. A `Link` header that cannot be read counts as `Truncated`.
- After a redirect, the Secret of `auth.header` is only sent to the same host or its subdomains. No credentials are sent any more when a redirect leads from `https` to `http`.

### Target status

- Scaling a Cluster down no longer erases the state of a target that another pod has just taken over.

### One server certificate per cluster

Clusters with `api.tls` or `grpcTunnel.tls` and `useCSIDriver: false` now get one server certificate for the whole cluster, instead of one certificate per pod.

| | Before 0.7.0 | 0.7.0 |
|---|---|---|
| API certificate | `gnmic-<cluster>-<ordinal>-tls` | `gnmic-<cluster>-api-tls` |
| Tunnel certificate | `gnmic-<cluster>-<ordinal>-tunnel-tls` | `gnmic-<cluster>-tunnel-tls` |
| Common name | pod name | StatefulSet name |
| Pod DNS names | one SAN per pod | `*.gnmic-<cluster>.<namespace>.svc.<domain>` |

The Cluster spec is unchanged. `useCSIDriver: true` still issues a certificate per pod through the cert-manager CSI driver. Client certificates stay one per cluster, named `gnmic-<cluster>-client-tls`.

On upgrade the operator issues the new certificate, waits until it is Ready, and then rolls the collector pods onto the template that mounts it. After every pod is on that template, the operator deletes the old per-pod `Certificate` objects. Their Secrets stay behind; the operator does not delete Secrets. Remove them once the rollout is finished:

```bash
kubectl delete secrets -l operator.gnmic.dev/cluster=<cluster>,operator.gnmic.dev/pod-name
```

Clients that dial `gnmic-<cluster>-<N>.gnmic-<cluster>.<namespace>.svc.<domain>`, or the headless Service name, keep verifying. A client that requires the certificate's common name to be the bare pod name, `gnmic-<cluster>-<N>`, needs to use one of those DNS names instead.

Details are in [TLS Configuration]({{< relref "advanced/tls" >}}).
