package controller

import (
	"context"
	"strings"
	"testing"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/naming"
)

// ---------------------------------------------------------------- #17

func tunnelCluster(svc *gnmicv1alpha1.ServiceConfig) *gnmicv1alpha1.Cluster {
	return &gnmicv1alpha1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "default"},
		Spec: gnmicv1alpha1.ClusterSpec{
			Image:      "img",
			Replicas:   ptr.To(int32(1)),
			GRPCTunnel: &gnmicv1alpha1.GRPCTunnelConfig{Port: 57400, Service: svc},
		},
	}
}

// Annotations are how a cloud load balancer is configured, and they were not compared
// at all — editing them on a live Cluster did nothing.
func TestTunnelServiceAnnotationsAndLabelsAreUpdated(t *testing.T) {
	scheme := secretWatchScheme(t)
	cluster := tunnelCluster(&gnmicv1alpha1.ServiceConfig{
		Type:        corev1.ServiceTypeLoadBalancer,
		Annotations: map[string]string{"service.beta.kubernetes.io/aws-load-balancer-internal": "true"},
		Labels:      map[string]string{"tier": "edge"},
	})
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	r := &ClusterReconciler{Client: cl, Scheme: scheme}
	ctx := context.Background()
	svcNN := types.NamespacedName{Name: "gnmic-c1-grpc-tunnel", Namespace: "default"}

	if err := r.reconcileTunnelService(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	var created corev1.Service
	if err := cl.Get(ctx, svcNN, &created); err != nil {
		t.Fatal(err)
	}
	if created.Annotations["service.beta.kubernetes.io/aws-load-balancer-internal"] != "true" {
		t.Fatalf("annotations not set on create: %v", created.Annotations)
	}

	// Something the cluster filled in that the operator must not clobber.
	created.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	if err := cl.Update(ctx, &created); err != nil {
		t.Fatal(err)
	}

	// Now change the annotations and labels on the Cluster.
	cluster.Spec.GRPCTunnel.Service.Annotations = map[string]string{
		"service.beta.kubernetes.io/aws-load-balancer-internal": "false",
		"added": "yes",
	}
	cluster.Spec.GRPCTunnel.Service.Labels = map[string]string{"tier": "core"}
	if err := r.reconcileTunnelService(ctx, cluster); err != nil {
		t.Fatal(err)
	}

	var updated corev1.Service
	if err := cl.Get(ctx, svcNN, &updated); err != nil {
		t.Fatal(err)
	}
	if got := updated.Annotations["service.beta.kubernetes.io/aws-load-balancer-internal"]; got != "false" {
		t.Errorf("annotation not updated: %q", got)
	}
	if updated.Annotations["added"] != "yes" {
		t.Errorf("new annotation missing: %v", updated.Annotations)
	}
	if updated.Labels["tier"] != "core" {
		t.Errorf("label not updated: %v", updated.Labels)
	}
	// operator labels still win
	if updated.Labels[naming.LabelClusterName] != "c1" {
		t.Errorf("operator label lost: %v", updated.Labels)
	}
	// and the field the cluster owns survived
	if updated.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal {
		t.Error("externalTrafficPolicy was clobbered by a whole-Spec assignment")
	}
}

// An unchanged Cluster must not rewrite the Service on every reconcile.
func TestTunnelServiceUnchangedDoesNotWrite(t *testing.T) {
	scheme := secretWatchScheme(t)
	cluster := tunnelCluster(&gnmicv1alpha1.ServiceConfig{Type: corev1.ServiceTypeClusterIP})
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	r := &ClusterReconciler{Client: cl, Scheme: scheme}
	ctx := context.Background()
	svcNN := types.NamespacedName{Name: "gnmic-c1-grpc-tunnel", Namespace: "default"}

	if err := r.reconcileTunnelService(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	var first corev1.Service
	_ = cl.Get(ctx, svcNN, &first)

	if err := r.reconcileTunnelService(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	var second corev1.Service
	_ = cl.Get(ctx, svcNN, &second)

	if first.ResourceVersion != second.ResourceVersion {
		t.Fatalf("reconcile rewrote an unchanged service: %s -> %s",
			first.ResourceVersion, second.ResourceVersion)
	}
}

// ---------------------------------------------------------------- issuer CA watch

func issuerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := secretWatchScheme(t)
	if err := certmanagerv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// Rotating an issuing CA used to reach the operator only when something unrelated
// happened to wake this controller, because nothing mapped the Issuer's backing
// Secret to the Clusters that trust it.
func TestSecretBackingAnIssuerWakesTheClustersTrustingIt(t *testing.T) {
	scheme := issuerScheme(t)
	objs := []client.Object{
		&certmanagerv1.Issuer{
			ObjectMeta: metav1.ObjectMeta{Name: "ca-issuer", Namespace: "default"},
			Spec: certmanagerv1.IssuerSpec{IssuerConfig: certmanagerv1.IssuerConfig{
				CA: &certmanagerv1.CAIssuer{SecretName: "ca-secret"},
			}},
		},
		&certmanagerv1.Issuer{
			ObjectMeta: metav1.ObjectMeta{Name: "other-issuer", Namespace: "default"},
			Spec: certmanagerv1.IssuerSpec{IssuerConfig: certmanagerv1.IssuerConfig{
				CA: &certmanagerv1.CAIssuer{SecretName: "unrelated-secret"},
			}},
		},
		// names the issuer through api.tls
		&gnmicv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "via-api", Namespace: "default"},
			Spec: gnmicv1alpha1.ClusterSpec{Image: "i", Replicas: ptr.To(int32(1)),
				API: &gnmicv1alpha1.APIConfig{RestPort: 7890,
					TLS: &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "ca-issuer"}}},
		},
		// and through clientTLS
		&gnmicv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "via-client", Namespace: "default"},
			Spec: gnmicv1alpha1.ClusterSpec{Image: "i", Replicas: ptr.To(int32(1)),
				ClientTLS: &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "ca-issuer"}},
		},
		// names a different issuer
		&gnmicv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"},
			Spec: gnmicv1alpha1.ClusterSpec{Image: "i", Replicas: ptr.To(int32(1)),
				API: &gnmicv1alpha1.APIConfig{RestPort: 7890,
					TLS: &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "other-issuer"}}},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	r := &ClusterReconciler{Client: cl, Scheme: scheme}

	got := clusterNames(t, r, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ca-secret", Namespace: "default"},
	})
	want := []string{"via-api", "via-client"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("clusters = %v, want %v", got, want)
	}

	// A Secret backing no Issuer wakes nobody.
	if got := clusterNames(t, r, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "nothing-uses-me", Namespace: "default"},
	}); len(got) != 0 {
		t.Errorf("unrelated secret woke %v", got)
	}
}
