package collector

import (
	"context"
	"strings"
	"testing"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// InvalidateCluster drops entries by prefix, so the key format is load-bearing.
const (
	testIssuer   = "iss"
	testCASecret = "ca-secret"
)

func caSecret(pem []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testCASecret, Namespace: "ns"},
		Data:       map[string][]byte{"tls.crt": pem},
	}
}

func TestPodKey(t *testing.T) {
	if key := PodKey("default", "cluster", 2); key != "default/cluster/2" {
		t.Fatalf("PodKey = %q", key)
	}
}

func TestPodBaseURL(t *testing.T) {
	t.Setenv("CLUSTER_DOMAIN", "cluster.local")

	plain := &gnmicv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns"}}
	if got, want := PodBaseURL(plain, 1), "http://gnmic-c1-1.gnmic-c1.ns.svc.cluster.local:7890"; got != want {
		t.Fatalf("PodBaseURL = %q, want %q", got, want)
	}

	secured := plain.DeepCopy()
	secured.Spec.API = &gnmicv1alpha1.APIConfig{
		RestPort: 8443,
		TLS:      &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: testIssuer},
	}
	if got, want := PodBaseURL(secured, 0), "https://gnmic-c1-0.gnmic-c1.ns.svc.cluster.local:8443"; got != want {
		t.Fatalf("PodBaseURL = %q, want %q", got, want)
	}
}

func issuerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := certmanagerv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func caIssuer(name, secret string) *certmanagerv1.Issuer {
	return &certmanagerv1.Issuer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec: certmanagerv1.IssuerSpec{IssuerConfig: certmanagerv1.IssuerConfig{
			CA: &certmanagerv1.CAIssuer{SecretName: secret},
		}},
	}
}

func TestIssuerCA(t *testing.T) {
	ca := testCAPEM(t)
	cl := fake.NewClientBuilder().WithScheme(issuerScheme(t)).WithObjects(
		caIssuer("good", testCASecret),
		caIssuer("no-key", "empty-secret"),
		&certmanagerv1.Issuer{ObjectMeta: metav1.ObjectMeta{Name: "acme", Namespace: "ns"}},
		caSecret(ca),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "empty-secret", Namespace: "ns"}},
	).Build()
	ctx := context.Background()

	got, rev, err := IssuerCA(ctx, cl, "ns", "good")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(ca) || rev == "" {
		t.Fatalf("ca=%d bytes rev=%q", len(got), rev)
	}

	for issuer, want := range map[string]string{
		"missing": "failed to get issuer",
		"acme":    "not a CA issuer",
		"no-key":  "does not contain tls.crt",
	} {
		if _, _, err := IssuerCA(ctx, cl, "ns", issuer); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("issuer %s: err = %v, want %q", issuer, err, want)
		}
	}
}

// Without TLS there is nothing to cache on, but the apply path still needs its
// timeout and the stream must still have none.
func TestForClusterWithoutTLS(t *testing.T) {
	cluster := &gnmicv1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns"}}
	c := NewClientCache()

	pooled, err := c.ForCluster(context.Background(), nil, nil, cluster, Pooled)
	if err != nil {
		t.Fatal(err)
	}
	if pooled.Timeout != applyRequestTimeout {
		t.Errorf("pooled timeout = %v, want %v", pooled.Timeout, applyRequestTimeout)
	}
	streaming, err := c.ForCluster(context.Background(), nil, nil, cluster, Streaming)
	if err != nil {
		t.Fatal(err)
	}
	if streaming.Timeout != 0 {
		t.Errorf("streaming timeout = %v, want none", streaming.Timeout)
	}
	if len(c.entries) != 0 {
		t.Error("a client without TLS material was cached")
	}
}

// The cached client is keyed by cluster and rebuilt when the issuer's CA
// Secret changes.
func TestForClusterRebuildsOnIssuerRotation(t *testing.T) {
	cl := fake.NewClientBuilder().WithScheme(issuerScheme(t)).WithObjects(
		caIssuer(testIssuer, testCASecret),
		caSecret(testCAPEM(t)),
	).Build()
	cluster := &gnmicv1alpha1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns"},
		Spec: gnmicv1alpha1.ClusterSpec{API: &gnmicv1alpha1.APIConfig{
			TLS: &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: testIssuer},
		}},
	}
	ctx := context.Background()
	c := NewClientCache()

	first, err := c.ForCluster(ctx, cl, nil, cluster, Pooled)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := c.ForCluster(ctx, cl, nil, cluster, Pooled)
	if again != first {
		t.Fatal("an unchanged issuer CA rebuilt the client")
	}

	var secret corev1.Secret
	if err := cl.Get(ctx, client.ObjectKey{Name: testCASecret, Namespace: "ns"}, &secret); err != nil {
		t.Fatal(err)
	}
	secret.Data["tls.crt"] = testCAPEM(t)
	if err := cl.Update(ctx, &secret); err != nil {
		t.Fatal(err)
	}
	rotated, err := c.ForCluster(ctx, cl, nil, cluster, Pooled)
	if err != nil {
		t.Fatal(err)
	}
	if rotated == first {
		t.Fatal("a rotated issuer CA reused the old client")
	}
}
