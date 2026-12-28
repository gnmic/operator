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
