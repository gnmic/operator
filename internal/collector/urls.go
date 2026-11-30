package collector

import (
	"fmt"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/gnmic"
	"github.com/gnmic/operator/internal/naming"
)

// gNMIc REST API paths the operator calls on each collector pod.
const (
	ApplyPath       = "/api/v1/config/apply"
	TargetStatePath = "/api/v1/sse/targets?store=state"
	TargetsPath     = "/api/v1/targets"
)

// PodBaseURL is the scheme, host and port of one collector pod's REST API.
//
// StatefulSet pods have predictable DNS names:
//
//	<statefulset-name>-<ordinal>.<service-name>.<namespace>.svc.<cluster-domain>
func PodBaseURL(cluster *gnmicv1alpha1.Cluster, podIndex int) string {
	sts := naming.StatefulSetName(cluster.Name)
	svc := naming.HeadlessServiceName(cluster.Name)
	podDNS := fmt.Sprintf("%s-%d.%s.%s.svc.%s", sts, podIndex, svc, cluster.Namespace, gnmic.ClusterDomain())
	scheme := "http"
	if cluster.Spec.API != nil && cluster.Spec.API.TLS != nil && cluster.Spec.API.TLS.IssuerRef != "" {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s:%d", scheme, podDNS, naming.RestPort(cluster))
}
