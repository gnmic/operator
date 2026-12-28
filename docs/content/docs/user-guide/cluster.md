---
title: "Cluster"
linkTitle: "Cluster"
weight: 1
description: >
  Configuring gNMIc Cluster deployments
---

The `Cluster` resource defines a gNMIc collector deployment. It creates a StatefulSet, headless Service, Certificates, and manages the initial configuration for the gNMIc pods.

## Basic Configuration

This CR creates a gNMIc cluster of 3 pods based on the referenced container image.

```yaml
apiVersion: operator.gnmic.dev/v1alpha1
kind: Cluster
metadata:
  name: telemetry-cluster
spec:
  replicas: 3
  image: ghcr.io/openconfig/gnmic:latest
```

## Spec Fields

The pods and Services are named after the Cluster, so its name cannot contain a dot or be
longer than 46 characters, 45 with `grpcTunnel`.

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `replicas` | int32 | Yes | 1 | Number of gNMIc pods to run |
| `image` | string | Yes | | Container image for gNMIc |
| **API** | | | | |
| `api` | APIConfig | No | | REST API and gNMI server configurations |
| `api.restPort` | int32 | No | 7890 | Port for REST API |
| `api.gnmiPort` | int32 | No | | Port for gNMI server (optional) |
| `api.tls` | ClusterTLSConfig | No | | TLS for REST API (operator ↔ pods) |
| `api.tls.issuerRef` | string | No | | CertManager Issuer reference, used to sign the REST API certificates |
| `api.tls.issuerKind` | string | No | Issuer | Kind of the issuer named by `issuerRef`. Only `Issuer` is accepted here: the operator reads the issuer's CA secret to verify the pods |
| `api.tls.issuerGroup` | string | No | cert-manager.io | API group of the issuer named by `issuerRef`. Only `cert-manager.io` is accepted here |
| `api.tls.bundleRef` | string | No | | ConfigMap reference, used to add API server trust bundles to the POD (key=`ca.crt`) |
| `api.tls.useCSIDriver` | bool | No | | If true the API certificates are generated and mounted using CertManager CSI Driver |
| **gNMI client TLS** | | | | |
| `clientTLS` | ClusterTLSConfig | No | | TLS for gNMI client (pods → targets) |
| `clientTLS.issuerRef` | string | No | | CertManager Issuer reference, used to sign the gNMI client certificates |
| `clientTLS.issuerKind` | string | No | Issuer | Kind of the issuer named by `issuerRef`, e.g. `ClusterIssuer` or an external kind such as `StepIssuer` |
| `clientTLS.issuerGroup` | string | No | cert-manager.io | API group of the issuer named by `issuerRef`, e.g. `certmanager.step.sm` |
| `clientTLS.bundleRef` | string | No | | ConfigMap reference, used to add gNMI client trust bundles to the POD (key=`ca.crt`) |
| `clientTLS.useCSIDriver` | bool | No | | If true the gNMI client certificates are generated and mounted using CertManager CSI Driver |
| **Target Distribution** | | | | |
| `targetDistribution` | TargetDistributionConfig | No | | Target distribution configuration |
| `targetDistribution.perPodCapacity` | int | No | ceil(targets/pods) | Maximum number of targets assigned to a single pod |

## Target Distribution

By default, the operator distributes targets evenly across pods using bounded
load rendezvous hashing with an auto-calculated capacity of
`ceil(totalTargets / replicas)`.

When using [Horizontal Pod Autoscaling]({{< ref "../advanced/scaling" >}}), set
an explicit `perPodCapacity` to create a hard ceiling per pod. This ensures the
operator stops assigning targets before pods are overloaded, giving HPA time to
scale up:

```yaml
apiVersion: operator.gnmic.dev/v1alpha1
kind: Cluster
metadata:
  name: autoscaled-cluster
spec:
  replicas: 3
  image: ghcr.io/openconfig/gnmic:latest
  targetDistribution:
    perPodCapacity: 100
```

When total targets exceed `replicas × perPodCapacity`, overflow targets remain
unassigned. The Cluster status reports this via the `unassignedTargets` field
and the `CapacityExhausted` condition.

See [Target Distribution]({{< ref "../advanced/target-distribution" >}}) for
details on the algorithm and [Scaling]({{< ref "../advanced/scaling" >}}) for
HPA threshold sizing guidance.

## Resource Configuration

Set resource requests and limits:

```yaml
spec:
  resources:
    requests:
      memory: "128Mi"
      cpu: "100m"
    limits:
      memory: "512Mi"
      cpu: "1"
```

## Environment Variables

Inject environment variables into pods:

```yaml
spec:
  env:
    - name: GNMIC_DEBUG
      value: "true"
    - name: GNMIC_USERNAME
      valueFrom:
        secretKeyRef:
          name: gnmic-secrets
          key: username
```

## gNMI Server

Setting `api.gnmiPort` turns each collector pod into a northbound gNMI server:
clients can `Capabilities`, `Get` and `Subscribe` against the collector, which
answers from an in-memory cache of everything its targets stream. This makes
the cluster usable as a gNMI proxy/cache in front of the devices.

```yaml
spec:
  api:
    gnmiPort: 9393
```

The operator renders a `gnmi-server` section into the collector configuration
with the address, an `oc` (in-memory) cache, and -- when `api.tls` is set --
the same server certificate the REST API presents. Client certificates are not
required on this listener. The port is exposed on each pod and on the headless
Service as `gnmi`, so a client inside the cluster reaches pod `N` at
`gnmic-<cluster>-<N>.gnmic-<cluster>.<namespace>.svc:<gnmiPort>`. The
certificate covers both the per-pod names and the headless Service name
`gnmic-<cluster>.<namespace>.svc`, which resolves to an arbitrary pod.

Each pod serves only the targets assigned to it: a `Get` or `Subscribe` for a
specific target is answered by the pod that collects it, and `target: "*"` on
one pod covers that pod's share. `Target.status.clusterStates[<cluster>].pod`
names the owning pod. Exposure outside the cluster is left to an Ingress or
Gateway of your own; a LoadBalancer IP cannot appear in the certificate.

The listener requires a gNMIc collector that includes
[openconfig/gnmic#995](https://github.com/openconfig/gnmic/pull/995); an older
collector accepts the section and starts no server.

## gRPC Tunnel Server

Enable gRPC tunnel mode for devices that initiate connections to the collector (reverse connectivity). This is useful when devices are behind NAT, firewalls, or when direct connectivity is not possible.

### Basic Tunnel Configuration

```yaml
apiVersion: operator.gnmic.dev/v1alpha1
kind: Cluster
metadata:
  name: tunnel-cluster
spec:
  replicas: 3
  image: ghcr.io/openconfig/gnmic:latest
  grpcTunnel:
    port: 57400
```

### Tunnel Fields

| Field | Type | Required | Default | Description |
|-------|------|----------|---------|-------------|
| `grpcTunnel.port` | in32 | No | | gRPC tunnel server port number. Must differ from `api.restPort` and `api.gnmiPort` |
| `grpcTunnel.tls.issuerRef` | string | No | | CertManager Issuer reference, used to sign the gRPC Tunnel server certificates |
| `grpcTunnel.tls.issuerKind` | string | No | Issuer | Kind of the issuer named by `issuerRef`, e.g. `ClusterIssuer` or an external kind such as `StepIssuer` |
| `grpcTunnel.tls.issuerGroup` | string | No | cert-manager.io | API group of the issuer named by `issuerRef`, e.g. `certmanager.step.sm` |
| `grpcTunnel.tls.bundleRef` | string | No | | ConfigMap reference, used to add gRPC Tunnel server trust bundles to the POD (key=`ca.crt`) |
| `grpcTunnel.tls.useCSIDriver` | bool | No | | If true the gRPC Tunnel server certificates are generated and mounted using CertManager CSI Driver |
| `grpcTunnel.service.type` | corev1.ServiceType | No | Loadbalancer | gRPC Tunnel Kubernetes Service type |
| `grpcTunnel.service.labels` | map[string]string | No | | Set of labels to add to the create gRPC tunnel Service |
| `grpcTunnel.service.annotations` | map[string]string | No | | Set of annotations to add to the create gRPC tunnel Service |

### Tunnel with TLS

```yaml
spec:
  grpcTunnel:
    port: 57400
    tls:
      issuerRef: gnmic-ca-issuer
      bundleRef: client-ca-bundle  # Optional: for client cert verification
```

When `bundleRef` is set, client certificate authentication is required (gNMIc pod config will include a `client-auth: require-verify` under the `tunnel-server.tls` section).

### Service Configuration

A kubernetes Service exposing the tunnel endpoints is automatically created when `grpcTunnel` is configured.
It will have a default type `loadbalancer` but can be set to any of the supported kubernetes service types.
The created service can be annotated to integrate with different load-balancer implementations (e.g [metallb](https://metallb.universe.tf/usage/index.html))

```yaml
spec:
  grpcTunnel:
    port: 57400
    service:
      # The default is LoadBalancer since the devices 
      # live outside of the kubernetes cluster in most cases.
      type: LoadBalancer  
      # Annotations are useful to integrate 
      # nicely with different load-balancer implementations
      annotations:
        metallb.io/address-pool: "production-pool"
        metallb.io/loadBalancerIPs: "10.1.1.100"
      labels:
        external-dns: "true"
```

### Resources Created for gRPC Tunnel enabled clusters 

| Resource | Name Pattern | Purpose |
|----------|--------------|---------|
| Service | `gnmic-{cluster}-tunnel` | Exposes tunnel port to external devices |
| Certificate | `gnmic-{cluster}-tunnel-tls` | Tunnel server certificate shared by the pods (if TLS enabled) |

### Using Tunnel Targets

To collect telemetry from tunnel-connected devices, create `TunnelTargetPolicy` resources and reference them in a Pipeline. See the [TunnelTargetPolicy documentation]({{< ref "tunneltargetpolicy" >}}) for details.

## TLS Configuration

Enable TLS encryption for communication between the operator and gNMIc pods.

### Prerequisites

- [cert-manager](https://cert-manager.io/) installed in your cluster
- A CertManager Issuer configured in the cluster's namespace

### Basic TLS Setup

```yaml
apiVersion: operator.gnmic.dev/v1alpha1
kind: Cluster
metadata:
  name: secure-cluster
spec:
  replicas: 3
  image: ghcr.io/openconfig/gnmic:latest
  api:
    tls:
      issuerRef: gnmic-ca-issuer
```

### TLS Fields

| Field | Type | Description |
|-------|------|-------------|
| `issuerRef` | string | Name of cert-manager Issuer in cluster's namespace. It is used to sign the PODs REST API certificates. |
| `issuerKind` | string | Kind of the issuer. Only `Issuer` is accepted for the API certificates: the operator reads the issuer's CA secret to verify the pods. |
| `issuerGroup` | string | API group of the issuer. Only `cert-manager.io` is accepted for the API certificates. |
| `useCSIDriver` | bool | Use cert-manager CSI driver (default: false). When enabled the PODs certificates are issued and mounted using CertManager CSI driver instead of mounting Secrets. |
| `bundleRef` | string | Additional CA bundle for REST API client verification. |

### How It Works

When TLS is enabled:

1. **One Certificate per Cluster**: The operator creates a single cert-manager `Certificate` whose names cover every pod (`*.gnmic-{cluster}.{namespace}.svc`) and the headless Service. Scaling the cluster therefore never changes the pod template or restarts existing pods.
2. **Automatic Mounting**: The certificate Secret is mounted at `/etc/gnmic/tls/`
3. **mTLS**: The operator authenticates to pods using client certificates
4. **CA Sync**: The operator's CA is synced to the cluster namespace as a ConfigMap

### Creating a CA Issuer

First, create a self-signed issuer and CA (or reuse one of your preexisting issers)

```yaml
# Self-signed issuer for bootstrapping
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: selfsigned-issuer
spec:
  selfSigned: {}
---
# CA certificate
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: gnmic-ca
spec:
  isCA: true
  commonName: gnmic-ca
  secretName: gnmic-ca-secret
  privateKey:
    algorithm: ECDSA
    size: 256
  issuerRef:
    name: selfsigned-issuer
    kind: Issuer
---
# CA Issuer for pod certificates
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: gnmic-ca-issuer
spec:
  ca:
    secretName: gnmic-ca-secret
```

### Using CSI Driver

For enhanced security, use the cert-manager CSI driver (generated certificates are never written to disk):

```yaml
spec:
  api:
    tls:
      issuerRef: gnmic-ca-issuer
      useCSIDriver: true
```

**Note**: Requires [cert-manager-csi-driver](https://cert-manager.io/docs/projects/csi-driver/) to be installed.

### Resources Created for TLS

When TLS is enabled, additional resources are created:

| Resource | Name Pattern | Purpose |
|----------|--------------|---------|
| Certificate | `gnmic-{cluster}-api-tls` | Server certificate shared by the pods (wildcard + headless Service names) |
| Secret | `gnmic-{cluster}-api-tls` | Certificate and key (created by cert-manager) |
| ConfigMap | `gnmic-{cluster}-controller-ca` | Controller's CA for mTLS verification |

## gNMI Client TLS (Target Connections)

Enable TLS client certificates for gNMIc pods to authenticate to network devices using mTLS. This is separate from the API TLS which secures operator-to-pod communication.

### When to Use Client TLS

- Your network devices require client certificate authentication
- You want mutual TLS (mTLS) between gNMIc and targets
- Your security policy mandates certificate-based authentication for gNMI connections

### Basic Client TLS Setup

```yaml
apiVersion: operator.gnmic.dev/v1alpha1
kind: Cluster
metadata:
  name: mtls-cluster
spec:
  replicas: 3
  image: ghcr.io/openconfig/gnmic:latest
  clientTLS:
    issuerRef: gnmic-client-ca-issuer
```

### Client TLS Fields

| Field | Type | Description |
|-------|------|-------------|
| `issuerRef` | string | Name of cert-manager Issuer to sign client certificates |
| `useCSIDriver` | bool | Use cert-manager CSI driver (default: false) |
| `bundleRef` | string | ConfigMap containing CA bundle for verifying target server certificates |

### How It Works

When `clientTLS` is configured:

1. **Single Shared Certificate**: The operator creates one cert-manager `Certificate` with `ClientAuth` usage, shared by all pods in the cluster
2. **Certificate Identity**: CommonName and DNSNames are set to `{cluster-name}.{namespace}` ( `my-cluster.telemetry`)
3. **Automatic Mounting**: The certificate is mounted at `/etc/gnmic/client-tls/` on all pods
4. **Target Configuration**: All target configs automatically include the client certificate paths
5. **CA Bundle (optional)**: If `bundleRef` is set, it's mounted at `/etc/gnmic/client-ca/` for verifying target server certificates
6. **Scaling**: Since all pods share the same certificate, scaling doesn't require volume updates or pod restarts

### Client TLS with CA Verification

To verify target server certificates (recommended for production):

```yaml
spec:
  clientTLS:
    issuerRef: gnmic-client-ca-issuer
    bundleRef: target-ca-bundle  # ConfigMap with CA certificates
```

Create the CA bundle ConfigMap:

```bash
kubectl create configmap target-ca-bundle --from-file=ca.crt=/path/to/target-ca.crt
```

### Using CSI Driver for Client TLS

For enhanced security (certificates never written to disk):

```yaml
spec:
  clientTLS:
    issuerRef: gnmic-client-ca-issuer
    useCSIDriver: true
```

### Resources Created for Client TLS

| Resource | Name Pattern | Purpose |
|----------|--------------|---------|
| Certificate | `gnmic-{cluster}-client-tls` | Shared gNMI client certificate (CN: `{cluster}.{namespace}`) |
| Secret | `gnmic-{cluster}-client-tls` | Client certificate and key (created by cert-manager) |

### Example: Full mTLS Setup

```yaml
# CA Issuer for client certificates
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: gnmic-client-ca-issuer
spec:
  ca:
    secretName: gnmic-client-ca-secret
---
# Cluster with both API TLS and Client TLS
apiVersion: operator.gnmic.dev/v1alpha1
kind: Cluster
metadata:
  name: secure-telemetry
spec:
  replicas: 3
  image: ghcr.io/openconfig/gnmic:latest
  api:
    restPort: 7890
    tls:
      issuerRef: gnmic-api-ca-issuer  # For operator ↔ pod communication
  clientTLS:
    issuerRef: gnmic-client-ca-issuer  # For pod → target gNMI connections
    bundleRef: target-ca-bundle        # To verify target server certs
```

### Difference: API TLS vs Client TLS

| Aspect | API TLS (`api.tls`) | Client TLS (`clientTLS`) |
|--------|---------------------|--------------------------|
| **Purpose** | Secure operator ↔ pod REST API | Secure pod → target gNMI |
| **Direction** | Operator connects to pods | Pods connect to targets |
| **Certificate Usage** | Server + Client Auth | Client Auth only |
| **Mount Path** | `/etc/gnmic/tls/` | `/etc/gnmic/client-tls/` |
| **Applied To** | gNMIc REST API server | All gNMI target connections |

## Created Resources

When you create a Cluster, the operator creates:

| Resource | Name | Purpose |
|----------|------|---------|
| StatefulSet | `gnmic-{cluster-name}` | Runs gNMIc pods |
| Service (Headless) | `gnmic-{cluster-name}` | Pod DNS resolution |
| ConfigMap | `gnmic-{cluster-name}-config` | Base gNMIc configuration |
| Service (per Prometheus output) | `gnmic-{cluster-name}-prom-{pipeline}-{output}` | Prometheus metrics endpoint |

A Prometheus Service name that is longer than 63 characters or contains a dot is
shortened, has its dots replaced by dashes, and ends in a hash.

## Status

The Cluster status shows the current state:

```yaml
status:
  readyReplicas: 3
  pipelinesCount: 2
  targetsCount: 10
  unassignedTargets: 0
  subscriptionsCount: 5
  inputsCount: 1
  outputsCount: 3
  conditions:
    - type: Ready
      status: "True"
      reason: ClusterReady
      message: "All 3 replicas are ready and configured"
    - type: ConfigApplied
      status: "True"
      reason: ConfigurationApplied
      message: "Configuration applied to 3 pods"
    - type: CapacityExhausted
      status: "False"
      reason: SufficientCapacity
      message: "All targets assigned"
```

### Status Fields

| Field | Description |
|-------|-------------|
| `readyReplicas` | Number of pods that are ready |
| `pipelinesCount` | Number of enabled pipelines using this cluster |
| `targetsCount` | Total unique targets across all pipelines |
| `unassignedTargets` | Number of targets that could not be assigned due to capacity limits (0 when all fit) |
| `subscriptionsCount` | Total unique subscriptions |
| `inputsCount` | Total unique inputs |
| `outputsCount` | Total unique outputs |
| `conditions` | Standard Kubernetes conditions |

### Conditions

| Type | Description |
|------|-------------|
| `Ready` | True when all replicas are ready and configured. False as soon as a replica is lost, a certificate is pending or the configuration cannot be applied; the message says which |
| `CertificatesReady` | True when TLS certificates are issued (only present if TLS enabled) |
| `ConfigApplied` | True when the current configuration is applied to all pods. When False, the reason says why (see below) |
| `CapacityExhausted` | True when some targets could not be assigned because all pods are at capacity |

`ConfigApplied` is False with one of these reasons. In every case, pods that are
already running keep collecting with the configuration they have.

| Reason | Meaning |
|--------|---------|
| `WaitingForCertificates` | cert-manager has not issued a certificate the pods need |
| `WaitingForPods` | Not all replicas are ready yet |
| `NoSubscriptions` | Pipelines select targets but no subscriptions |
| `UnresolvedReferences` | Every pipeline references a resource that does not exist |
| `InvalidPipelines` | No pipeline can be applied, and at least one has invalid configuration; see the status of the Pipelines |
| `ReconcileFailed` | An error stopped the operator before it could apply the configuration, such as a failed call to the API server |
| `ConfigurationFailed` | A pod rejected the configuration or could not be reached |

## Scaling

To scale the cluster, update the `replicas` field:

```bash
kubectl patch cluster telemetry-cluster --type merge -p '{"spec":{"replicas":5}}'
```

`kubectl scale cluster telemetry-cluster --replicas=0` stops the cluster: nothing is
collected until it is scaled up again, and the `Ready` message says so.

Targets are automatically redistributed across pods when scaling. Existing
assignments are preserved — only targets from removed pods or unassigned targets
are placed on new pods. See [Scaling]({{< ref "../advanced/scaling" >}}) for
details on HPA integration and capacity planning.

## Example: Production Cluster

```yaml
apiVersion: operator.gnmic.dev/v1alpha1
kind: Cluster
metadata:
  name: production-telemetry
  namespace: telemetry
spec:
  replicas: 5
  image: ghcr.io/openconfig/gnmic:latest
  api:
    restPort: 7890
    tls:
      issuerRef: gnmic-op-issuer
      useCSIDriver: true
  resources:
    requests:
      memory: "256Mi"
      cpu: "200m"
    limits:
      memory: "1Gi"
      cpu: "2"
```

