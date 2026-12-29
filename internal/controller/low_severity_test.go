package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/collector"
	"github.com/gnmic/operator/internal/gnmic"
)

// #22: exhausting the conflict retries used to fall out of the loop and return
// nil, so the caller believed a status it never wrote.
func TestUpdatePipelineStatusFailsAfterRepeatedConflicts(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gnmicv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pipeline := &gnmicv1alpha1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"},
		Spec:       gnmicv1alpha1.PipelineSpec{ClusterRef: "c1", Enabled: true},
	}
	attempts := 0
	cl := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pipeline).
		WithStatusSubresource(&gnmicv1alpha1.Pipeline{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
				attempts++
				return apierrors.NewConflict(
					schema.GroupResource{Group: "operator.gnmic.dev", Resource: "pipelines"},
					obj.GetName(), errors.New("stale"))
			},
		}).
		Build()
	r := &ClusterReconciler{Client: cl, Scheme: scheme}

	data := gnmic.NewPipelineData()
	data.Targets["default/t1"] = gnmicv1alpha1.Target{}
	data.Subscriptions["default/p1/s1"] = gnmicv1alpha1.SubscriptionSpec{}
	data.Outputs["default/p1/o1"] = gnmicv1alpha1.OutputSpec{}

	err := r.updatePipelineStatus(context.Background(), pipeline, data, nil, nil)
	if err == nil {
		t.Fatal("five conflicts in a row reported success")
	}
	if attempts != 5 {
		t.Fatalf("attempts = %d, want 5", attempts)
	}
}

// #37: a Pipeline with an empty clusterRef enqueued a request for the bare
// "gnmic-" prefix, driving the not-found cleanup path for a Cluster that never
// existed.
func TestEmptyClusterRefIsNotEnqueued(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gnmicv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	bound := &gnmicv1alpha1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{Name: "bound", Namespace: "default"},
		Spec:       gnmicv1alpha1.PipelineSpec{ClusterRef: "c1", Enabled: true, TargetRefs: []string{"t1"}},
	}
	unbound := &gnmicv1alpha1.Pipeline{
		ObjectMeta: metav1.ObjectMeta{Name: "unbound", Namespace: "default"},
		Spec:       gnmicv1alpha1.PipelineSpec{Enabled: true, TargetRefs: []string{"t1"}},
	}
	profile := &gnmicv1alpha1.TargetProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "prof", Namespace: "default"},
		Spec:       gnmicv1alpha1.TargetProfileSpec{CredentialsRef: "creds"},
	}
	target := &gnmicv1alpha1.Target{
		ObjectMeta: metav1.ObjectMeta{Name: "t1", Namespace: "default"},
		Spec:       gnmicv1alpha1.TargetSpec{Address: "1.1.1.1", Profile: "prof"},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bound, unbound, profile, target).Build()
	r := &ClusterReconciler{Client: cl, Scheme: scheme}

	// findClustersReferencingResource
	reqs := r.findClustersReferencingResource(context.Background(), "default", "t1", nil, "target")
	if len(reqs) != 1 || reqs[0].Name != "c1" {
		t.Fatalf("direct reference: requests = %v, want only c1", reqs)
	}
	// findClustersUsingProfiles, via the Secret mapping
	reqs = r.findClustersForSecret(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "default"},
	})
	if len(reqs) != 1 || reqs[0].Name != "c1" {
		t.Fatalf("profile path: requests = %v, want only c1", reqs)
	}
}

// #26: streams stopped for a whole cluster return through ctx.Done(), never
// through the disconnect path that forgets a pod, so the per-pod report state
// stayed for the life of the process.
func TestStopStreamsForClusterForgetsPodState(t *testing.T) {
	r := &TargetStateReconciler{
		streams: map[string]context.CancelFunc{},
		reported: map[string]map[string]struct{}{
			podStateKey("ns", "gone", "gnmic-gone-0"): {"ns/t1": {}},
			podStateKey("ns", "gone", "gnmic-gone-1"): {"ns/t2": {}},
			podStateKey("ns", "kept", "gnmic-kept-0"): {"ns/t3": {}},
		},
		lastSweep: map[string]time.Time{
			podStateKey("ns", "gone", "gnmic-gone-0"): time.Now(),
			podStateKey("ns", "kept", "gnmic-kept-0"): time.Now(),
		},
	}
	cancelled := false
	r.streams[collector.PodKey("ns", "gone", 0)] = func() { cancelled = true }

	r.stopStreamsForCluster("ns", "gone")

	if !cancelled {
		t.Fatal("stream not cancelled")
	}
	if len(r.reported) != 1 || len(r.lastSweep) != 1 {
		t.Fatalf("cluster state not forgotten: reported=%v lastSweep=%v", r.reported, r.lastSweep)
	}
	if _, ok := r.reported[podStateKey("ns", "kept", "gnmic-kept-0")]; !ok {
		t.Fatal("another cluster's state was dropped")
	}
}
