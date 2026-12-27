package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/naming"
)

// A cluster that uses every TLS option takes all it created with it, and nothing that
// belongs to someone else.
func TestFinalizeRemovesEverythingTheClusterCreated(t *testing.T) {
	ctx := context.Background()
	ca := filepath.Join(t.TempDir(), "ca.crt")
	writeCA := func(content string) {
		t.Helper()
		if err := os.WriteFile(ca, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCA("first")
	t.Setenv("GNMIC_TLS_CA", ca)

	tls := &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "issuer"}
	cluster := readyCluster()
	cluster.UID = "cluster-uid"
	cluster.Spec.API = &gnmicv1alpha1.APIConfig{RestPort: 7890, TLS: tls}
	cluster.Spec.ClientTLS = tls
	cluster.Spec.GRPCTunnel = &gnmicv1alpha1.GRPCTunnelConfig{Port: 57401, TLS: tls}
	foreign := &certmanagerv1.Certificate{ObjectMeta: metav1.ObjectMeta{
		Name: "someone-elses", Namespace: "default", UID: "foreign", Labels: map[string]string{naming.LabelClusterName: "c1"},
	}}
	r := passReconciler(t, withUID, cluster, foreign)

	for _, step := range []func() error{
		func() error { return r.reconcileHeadlessService(ctx, cluster) },
		func() error { _, err := r.reconcileCertificates(ctx, cluster); return err },
		func() error { _, err := r.reconcileTunnelCertificates(ctx, cluster); return err },
		func() error { _, err := r.reconcileClientTLSCertificates(ctx, cluster); return err },
		func() error { return r.reconcileControllerCA(ctx, cluster) },
		func() error { return r.reconcileTunnelService(ctx, cluster) },
		func() error { _, err := r.reconcileStatefulSet(ctx, cluster); return err },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}

	// the CA copy follows the operator's own
	writeCA("rotated")
	if err := r.reconcileControllerCA(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMap
	key := types.NamespacedName{Namespace: "default", Name: naming.ControllerCAConfigMapName("c1")}
	if err := r.Get(ctx, key, &cm); err != nil || cm.Data["ca.crt"] != "rotated" {
		t.Fatalf("CA copy = %v, err %v", cm.Data, err)
	}

	count := func(list client.ObjectList) int {
		t.Helper()
		if err := r.List(ctx, list, client.InNamespace("default")); err != nil {
			t.Fatal(err)
		}
		switch l := list.(type) {
		case *certmanagerv1.CertificateList:
			return len(l.Items)
		case *corev1.ServiceList:
			return len(l.Items)
		}
		return -1
	}
	if certs, services := count(&certmanagerv1.CertificateList{}), count(&corev1.ServiceList{}); certs != 4 || services != 2 {
		t.Fatalf("before: %d certificates, %d services", certs, services)
	}

	if err := r.Delete(ctx, liveCluster(t, r)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, c1Request); err != nil {
		t.Fatal(err)
	}
	if certs, services := count(&certmanagerv1.CertificateList{}), count(&corev1.ServiceList{}); certs != 1 || services != 0 {
		t.Errorf("after: %d certificates (want only the foreign one), %d services", certs, services)
	}
	mustBeGone(t, r.Client, key.Name, &corev1.ConfigMap{})
	mustBeGone(t, r.Client, "c1", &gnmicv1alpha1.Cluster{})
}
