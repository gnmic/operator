package controller

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/naming"
)

// Cleanup deletes a same-named StatefulSet or Service only when this Cluster
// is its controller. The not-found path still runs after the Cluster object is
// gone, and a name match alone must not remove whatever now occupies the name.
func TestCleanupDeletesOnlyOwnedChildren(t *testing.T) {
	scheme := unresolvedScheme(t)
	ctx := context.Background()
	r := NewClusterReconcilerForTest()
	r.Scheme = scheme

	owned := readyCluster()
	owned.UID = "owned-uid"
	owned.Spec.GRPCTunnel = &gnmicv1alpha1.GRPCTunnelConfig{}

	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-c1", Namespace: "default", UID: "sts-c1"}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-c1", Namespace: "default", UID: "svc-c1"}}
	prom := promService("prom-owned", "c1")
	tunnel := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-c1-grpc-tunnel", Namespace: "default", UID: "tunnel-c1"}}
	for _, obj := range []client.Object{sts, svc, prom, tunnel} {
		if err := controllerutil.SetControllerReference(owned, obj, scheme); err != nil {
			t.Fatal(err)
		}
	}

	// Same names a cleanup of cluster "other" would target, but this Cluster
	// does not control them. The Prometheus Service carries the selector label
	// and still must be left alone.
	foreign := readyCluster()
	foreign.Name = "other"
	foreign.UID = "foreign-uid"
	foreignSTS := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-other", Namespace: "default", UID: "sts-other"}}
	if err := controllerutil.SetControllerReference(foreign, foreignSTS, scheme); err != nil {
		t.Fatal(err)
	}
	unownedSVC := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-other", Namespace: "default", UID: "svc-other"}}
	unownedProm := promService("prom-unowned", "other")

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		sts, svc, prom, tunnel,
		foreignSTS, unownedSVC, unownedProm,
	).Build()
	r.Client = cl

	live := readyCluster()
	live.Name = "other"
	live.UID = "new-uid"
	if err := r.cleanupClusterResources(ctx, "default", "other", live); err != nil {
		t.Fatal(err)
	}
	mustExist(t, cl, "gnmic-other", &appsv1.StatefulSet{})
	mustExist(t, cl, "gnmic-other", &corev1.Service{})
	mustExist(t, cl, "prom-unowned", &corev1.Service{})

	if err := r.cleanupClusterResources(ctx, owned.Namespace, owned.Name, owned); err != nil {
		t.Fatal(err)
	}
	mustBeGone(t, cl, "gnmic-c1", &appsv1.StatefulSet{})
	mustBeGone(t, cl, "gnmic-c1", &corev1.Service{})
	mustBeGone(t, cl, "prom-owned", &corev1.Service{})
	mustBeGone(t, cl, "gnmic-c1-grpc-tunnel", &corev1.Service{})

	// The Cluster object is gone. A child whose controller reference names it
	// is removed; a same-named object with no such owner stays.
	absent := readyCluster()
	absent.Name = "gone"
	absent.UID = "gone-uid"
	ownedHeadless := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-gone", Namespace: "default", UID: "svc-gone"}}
	if err := controllerutil.SetControllerReference(absent, ownedHeadless, scheme); err != nil {
		t.Fatal(err)
	}
	unownedSTS := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "gnmic-gone", Namespace: "default"}}
	labeled := promService("prom-gone", "gone")
	if err := cl.Create(ctx, ownedHeadless); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(ctx, unownedSTS); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(ctx, labeled); err != nil {
		t.Fatal(err)
	}
	if err := r.cleanupClusterResources(ctx, "default", "gone", nil); err != nil {
		t.Fatal(err)
	}
	mustBeGone(t, cl, "gnmic-gone", &corev1.Service{})
	mustExist(t, cl, "gnmic-gone", &appsv1.StatefulSet{})
	mustExist(t, cl, "prom-gone", &corev1.Service{})
}

func promService(name, cluster string) *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: "default",
		UID:       types.UID(name),
		Labels: map[string]string{
			naming.LabelClusterName: cluster,
			naming.LabelServiceType: naming.LabelValueServiceTypePrometheusOutput,
		},
	}}
}

func mustExist(t *testing.T, cl client.Client, name string, obj client.Object) {
	t.Helper()
	if err := cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, obj); err != nil {
		t.Fatalf("%s %s was deleted: %v", obj.GetObjectKind(), name, err)
	}
}

func mustBeGone(t *testing.T, cl client.Client, name string, obj client.Object) {
	t.Helper()
	err := cl.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, obj)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("%s %s still present: %v", obj.GetObjectKind(), name, err)
	}
}
