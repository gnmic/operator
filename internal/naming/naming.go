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

// maxNameLen is the limit Kubernetes applies to a Service name (a DNS-1035 label)
// and to a label value.
const maxNameLen = 63

// StatefulSetName names the Cluster's StatefulSet.
func StatefulSetName(cluster string) string { return Prefix + cluster }

// HeadlessServiceName names the Cluster's governing headless Service. It must
// equal StatefulSetName: pod DNS names are built as
// <statefulset>-<ordinal>.<service>.<namespace>.svc and rely on the two being
// the same.
func HeadlessServiceName(cluster string) string { return StatefulSetName(cluster) }

// MaxClusterNameLen is the longest name a Cluster can have and still be deployed. The
// StatefulSet controller labels every pod with the StatefulSet's name, a dash and a
// ten-character revision. With a tunnel, the tunnel Service leaves one character less.
func MaxClusterNameLen(cluster *gnmicv1alpha1.Cluster) int {
	longest := maxNameLen - len(StatefulSetName("")) - len("-0123456789")
	if cluster.Spec.GRPCTunnel != nil {
		longest = min(longest, maxNameLen-len(TunnelServiceName("")))
	}
	return longest
}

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
// the length. They may also contain dots, which a Service name may not. Such a
// name has its dots replaced, is cut to the limit and is suffixed with a hash of
// the full name, so it stays unique and stable across reconciles. A name that is
// valid is returned as is, so nothing that exists today is renamed.
func PrometheusServiceName(cluster, pipeline, output string) string {
	name := fmt.Sprintf("%s%s-prom-%s-%s", Prefix, cluster, pipeline, output)
	if len(name) <= maxNameLen && !strings.Contains(name, ".") {
		return name
	}
	return cutAndHash(strings.ReplaceAll(name, ".", "-"), name)
}

// LabelValue is name as a label value. Resource names may be longer than the 63
// characters a label value may have; those are cut and suffixed with a hash.
func LabelValue(name string) string {
	if len(name) <= maxNameLen {
		return name
	}
	return cutAndHash(name, name)
}

// cutAndHash shortens s to leave room for a hash of original, which keeps two names
// that only differ in what was cut or replaced apart.
func cutAndHash(s, original string) string {
	sum := sha256.Sum256([]byte(original))
	suffix := hex.EncodeToString(sum[:])[:8]
	s = s[:min(len(s), maxNameLen-len(suffix)-1)]
	return strings.TrimRight(s, "-.") + "-" + suffix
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
