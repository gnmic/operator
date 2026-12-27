package controller

import (
	"context"
	"errors"
	"testing"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

var c1Request = ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "c1"}}

// passReconciler returns a reconciler over a fake client that also knows cert-manager.
func passReconciler(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *ClusterReconciler {
	t.Helper()
	scheme := unresolvedScheme(t)
	if err := certmanagerv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := NewClusterReconcilerForTest()
	r.Scheme = scheme
	r.Client = fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&gnmicv1alpha1.Pipeline{}, &gnmicv1alpha1.Cluster{}).
		WithInterceptorFuncs(funcs).
		Build()
	return r
}

func liveCluster(t *testing.T, r *ClusterReconciler) *gnmicv1alpha1.Cluster {
	t.Helper()
	var c gnmicv1alpha1.Cluster
	if err := r.Get(context.Background(), c1Request.NamespacedName, &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func wantCondition(t *testing.T, c *gnmicv1alpha1.Cluster, conditionType string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	cond := findCondition(c.Status.Conditions, conditionType)
	if cond == nil {
		t.Fatalf("%s is missing from %+v", conditionType, c.Status.Conditions)
	}
	if cond.Status != status || cond.Reason != reason {
		t.Errorf("%s = %s/%s (%s), want %s/%s", conditionType, cond.Status, cond.Reason, cond.Message, status, reason)
	}
}

// healthyStatus is what an earlier, fully successful pass left behind.
func healthyStatus() gnmicv1alpha1.ClusterStatus {
	return gnmicv1alpha1.ClusterStatus{
		ReadyReplicas: 1, PipelinesCount: 2, TargetsCount: 10, SubscriptionsCount: 3, InputsCount: 1, OutputsCount: 4,
		Conditions: []metav1.Condition{
			{Type: ConditionTypeReady, Status: metav1.ConditionTrue, Reason: "ClusterReady"},
			{Type: ConditionTypeCertificatesReady, Status: metav1.ConditionTrue, Reason: "CertificatesIssued"},
			{Type: ConditionTypeConfigApplied, Status: metav1.ConditionTrue, Reason: "ConfigurationApplied"},
			{Type: ConditionTypeCapacityExhausted, Status: metav1.ConditionFalse, Reason: "SufficientCapacity"},
		},
	}
}

// Every certificate the pods mount gates the pass, so each one has to show up in the
// status, not only the API server's.
func TestPendingCertificatesAreReported(t *testing.T) {
	tls := &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "ca"}
	for name, configure := range map[string]func(*gnmicv1alpha1.Cluster){
		"client": func(c *gnmicv1alpha1.Cluster) { c.Spec.ClientTLS = tls },
		"tunnel": func(c *gnmicv1alpha1.Cluster) {
			c.Spec.GRPCTunnel = &gnmicv1alpha1.GRPCTunnelConfig{Port: 57401, TLS: tls}
		},
		"api": func(c *gnmicv1alpha1.Cluster) {
			c.Spec.API = &gnmicv1alpha1.APIConfig{RestPort: 7890, TLS: tls}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := readyCluster()
			configure(cluster)
			r := passReconciler(t, interceptor.Funcs{}, cluster)

			res, err := r.Reconcile(context.Background(), c1Request)
			if err != nil {
				t.Fatal(err)
			}
			if res.RequeueAfter != certificateReadyRequeue {
				t.Errorf("requeue = %v, want %v", res.RequeueAfter, certificateReadyRequeue)
			}
			got := liveCluster(t, r)
			wantCondition(t, got, ConditionTypeCertificatesReady, metav1.ConditionFalse, "CertificatesPending")
			wantCondition(t, got, ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonWaitingForCertificates)
			wantCondition(t, got, ConditionTypeReady, metav1.ConditionFalse, "ClusterNotReady")
		})
	}
}

func TestIssuedCertificatesTurnTheConditionTrue(t *testing.T) {
	cluster := readyCluster()
	cluster.Spec.ClientTLS = &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "ca"}
	r := passReconciler(t, interceptor.Funcs{}, cluster)
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, c1Request); err != nil {
		t.Fatal(err)
	}

	var certs certmanagerv1.CertificateList
	if err := r.List(ctx, &certs); err != nil {
		t.Fatal(err)
	}
	if len(certs.Items) != 1 {
		t.Fatalf("%d certificates, want 1", len(certs.Items))
	}
	certs.Items[0].Status.Conditions = []certmanagerv1.CertificateCondition{{
		Type: certmanagerv1.CertificateConditionReady, Status: cmmeta.ConditionTrue,
	}}
	if err := r.Update(ctx, &certs.Items[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, c1Request); err != nil {
		t.Fatal(err)
	}
	got := liveCluster(t, r)
	wantCondition(t, got, ConditionTypeCertificatesReady, metav1.ConditionTrue, "CertificatesIssued")
	wantCondition(t, got, ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonWaitingForPods)
}

// A pass that waits for a certificate has not looked at pipelines, and one that fails
// earlier has not looked at certificates either. Neither may report them as gone.
func TestEarlyStopKeepsWhatItDidNotWorkOut(t *testing.T) {
	want := healthyStatus()
	assertCounters := func(t *testing.T, got gnmicv1alpha1.ClusterStatus) {
		t.Helper()
		if got.ReadyReplicas != want.ReadyReplicas || got.PipelinesCount != want.PipelinesCount ||
			got.TargetsCount != want.TargetsCount || got.SubscriptionsCount != want.SubscriptionsCount ||
			got.InputsCount != want.InputsCount || got.OutputsCount != want.OutputsCount {
			t.Errorf("counters were reset: %+v", got)
		}
	}
	newCluster := func() *gnmicv1alpha1.Cluster {
		cluster := readyCluster()
		cluster.Spec.API = &gnmicv1alpha1.APIConfig{RestPort: 7890, TLS: &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "ca"}}
		cluster.Status = healthyStatus()
		return cluster
	}

	t.Run("certificate wait", func(t *testing.T) {
		r := passReconciler(t, interceptor.Funcs{}, newCluster(), statefulSet(1))
		if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
			t.Fatal(err)
		}
		got := liveCluster(t, r)
		assertCounters(t, got.Status)
		wantCondition(t, got, ConditionTypeCertificatesReady, metav1.ConditionFalse, "CertificatesPending")
		wantCondition(t, got, ConditionTypeCapacityExhausted, metav1.ConditionFalse, "SufficientCapacity")
	})

	t.Run("infrastructure error", func(t *testing.T) {
		boom := errors.New("api server said no")
		r := passReconciler(t, interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return boom },
		}, newCluster(), statefulSet(1))
		if _, err := r.Reconcile(context.Background(), c1Request); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
		got := liveCluster(t, r)
		assertCounters(t, got.Status)
		wantCondition(t, got, ConditionTypeCertificatesReady, metav1.ConditionTrue, "CertificatesIssued")
		wantCondition(t, got, ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonReconcileFailed)
		if n := len(got.Status.Conditions); n != 4 {
			t.Errorf("%d conditions, want 4: %+v", n, got.Status.Conditions)
		}
	})
}

// A conflict means a cached read was behind and the retry will settle it. Reporting it
// would flip Ready on a healthy cluster.
func TestConflictLeavesStatusAlone(t *testing.T) {
	cluster := readyCluster()
	cluster.Status = healthyStatus()
	r := passReconciler(t, interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, obj.GetName(), errors.New("stale"))
			}
			return cl.Update(ctx, obj, opts...)
		},
	}, cluster, statefulSet(1))

	if _, err := r.Reconcile(context.Background(), c1Request); !apierrors.IsConflict(err) {
		t.Fatalf("err = %v, want a conflict", err)
	}
	wantCondition(t, liveCluster(t, r), ConditionTypeReady, metav1.ConditionTrue, "ClusterReady")
}

// A Cluster deleted while its pass was running is not an error.
func TestFinishPassIgnoresDeletedCluster(t *testing.T) {
	r := passReconciler(t, interceptor.Funcs{})
	pass := &clusterPass{outcome: applyOutcome{blocked: &blockedApply{reason: ReasonWaitingForPods}}}
	if _, err := r.finishPass(context.Background(), readyCluster(), pass, ctrl.Result{}, nil); err != nil {
		t.Fatalf("err = %v, want none", err)
	}
}

func TestClusterStatusEqualSeesGenerationAndSelector(t *testing.T) {
	a := healthyStatus()
	b := healthyStatus()
	if !clusterStatusEqual(a, b) {
		t.Fatal("identical statuses differ")
	}
	b.Conditions[0].ObservedGeneration = 7
	if clusterStatusEqual(a, b) {
		t.Error("a new observedGeneration was not seen as a change")
	}
	b = healthyStatus()
	b.Selector = "app=gnmic"
	if clusterStatusEqual(a, b) {
		t.Error("a new selector was not seen as a change")
	}
}
