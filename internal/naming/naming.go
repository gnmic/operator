// Package naming is the operator's naming scheme for the Kubernetes objects it
// builds for a Cluster, and the labels it puts on them.
//
// test/integration/harness/names.go mirrors these so suites stay black-box;
// change both.
package naming

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"k8s.io/utils/ptr"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// Prefix starts the name of every object the operator creates for a Cluster.
const Prefix = "gnmic-"

// DefaultRestPort is the gNMIc REST API port when the Cluster does not set one.
const DefaultRestPort = 7890

// maxServiceNameLen is the DNS-1035 label limit Kubernetes applies to a
// Service name.
const maxServiceNameLen = 63

// StatefulSetName names the Cluster's StatefulSet.
func StatefulSetName(cluster string) string { return Prefix + cluster }

// HeadlessServiceName names the Cluster's governing headless Service. It must
// equal StatefulSetName: pod DNS names are built as
// <statefulset>-<ordinal>.<service>.<namespace>.svc and rely on the two being
// the same.
func HeadlessServiceName(cluster string) string { return StatefulSetName(cluster) }

// ConfigMapName names the ConfigMap holding the gNMIc bootstrap config.
func ConfigMapName(cluster string) string { return Prefix + cluster + "-config" }

// TunnelServiceName names the Service exposing the gRPC tunnel server.
func TunnelServiceName(cluster string) string { return Prefix + cluster + "-grpc-tunnel" }

// ControllerCAConfigMapName names the ConfigMap carrying the operator's CA to
// the collector pods.
func ControllerCAConfigMapName(cluster string) string { return Prefix + cluster + "-controller-ca" }

// ClientCertName names the Certificate (and Secret) for the client
// certificate the collector pods present.
func ClientCertName(cluster string) string { return Prefix + cluster + "-client-tls" }

// APICertName names the Certificate (and Secret) for the REST/gNMI server
// certificate.
func APICertName(cluster string) string { return Prefix + cluster + "-api-tls" }

// TunnelCertName names the Certificate (and Secret) for the tunnel server.
func TunnelCertName(cluster string) string { return Prefix + cluster + "-tunnel-tls" }

// PrometheusServiceName names the Service exposing one Prometheus output of
// one pipeline.
//
// Three user-chosen names joined with fixed separators exceed the 63-character
// Service limit easily, and the Create then failed with nothing pointing at
// the length. Over the limit the name is cut and suffixed with a hash of the
// full name, so it stays unique and stable across reconciles. A name that fits
// is returned as is, so nothing that exists today is renamed.
func PrometheusServiceName(cluster, pipeline, output string) string {
	name := fmt.Sprintf("%s%s-prom-%s-%s", Prefix, cluster, pipeline, output)
	if len(name) <= maxServiceNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := hex.EncodeToString(sum[:])[:8]
	// A label may not end in "-", and the cut can land on one.
	head := strings.TrimRight(name[:maxServiceNameLen-len(suffix)-1], "-")
	return head + "-" + suffix
}

// ClusterKey identifies a Cluster in the operator's in-memory caches.
func ClusterKey(namespace, name string) string { return namespace + "/" + name }

// DesiredReplicas is the replica count the Cluster asks for. The CRD defaults
// the field to 1, so nil is unreachable through the API; this keeps every
// reader agreeing on what nil means instead of dereferencing it.
func DesiredReplicas(cluster *gnmicv1alpha1.Cluster) int32 {
	return ptr.Deref(cluster.Spec.Replicas, 1)
}

// RestPort is the port the Cluster's gNMIc REST API listens on.
func RestPort(cluster *gnmicv1alpha1.Cluster) int32 {
	if cluster.Spec.API != nil && cluster.Spec.API.RestPort != 0 {
		return cluster.Spec.API.RestPort
	}
	return DefaultRestPort
}
