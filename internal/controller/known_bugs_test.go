package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/discovery"
	"github.com/gnmic/operator/internal/gnmic"
	"github.com/gnmic/operator/internal/testutil"
)

// A page the operator misses would delete the Targets of the devices on it. When the next
// page is announced but cannot be found, nothing is deleted.
func TestSecondLinkHeaderIsFollowed(t *testing.T) {
	links := []string{`</?page=2>; rel="next"`}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `[{"name": "c", "address": "10.0.0.3"}]`)
			return
		}
		for _, link := range links {
			w.Header().Add("Link", link)
		}
		fmt.Fprint(w, `[{"name": "a", "address": "10.0.0.1"}, {"name": "b", "address": "10.0.0.2"}]`)
	}))
	defer server.Close()

	r, c := newTSReconciler(t, httpSource(server.URL))
	reconcileTS(t, r)
	if n := len(listTargets(t, c)); n != 3 {
		t.Fatalf("%d Targets, want 3", n)
	}

	links = []string{`</?page=1>; rel="first"`, `</?page=2>; rel="next"`}
	reconcileTS(t, r)
	expectCondition(t, getTS(t, c), TargetSourceConditionReady, metav1.ConditionTrue, ReasonSucceeded)
	if n := len(listTargets(t, c)); n != 3 {
		t.Errorf("%d Targets, want 3", n)
	}

	links = []string{`</?page=2; rel="next"`}
	reconcileTS(t, r)
	expectCondition(t, getTS(t, c), TargetSourceConditionReady, metav1.ConditionFalse, "Truncated")
	if n := len(listTargets(t, c)); n != 3 {
		t.Errorf("%d Targets after an unreadable Link header, want 3", n)
	}
}

// A device the source lists, but with a value that cannot be used, is not gone: a typo in
// an inventory must not delete the working Target. Devices that are gone still lose theirs.
func TestUnusableDeviceKeepsItsTarget(t *testing.T) {
	r, c := newTSReconciler(t, staticSource(dev("a", "10.0.0.1"), dev("b", "10.0.0.2"), dev("c", "10.0.0.3")))
	reconcileTS(t, r)
	if n := len(listTargets(t, c)); n != 3 {
		t.Fatalf("%d Targets, want 3", n)
	}
	updateTS(t, c, func(ts *gnmicv1alpha1.TargetSource) { ts.Spec.Source.Static.Devices[1].Address = "10.0.0.2:x" })
	reconcileTS(t, r)
	ts := getTS(t, c)
	if ts.Status.Invalid != 1 {
		t.Errorf("invalid = %d, want 1", ts.Status.Invalid)
	}
	expectCondition(t, ts, TargetSourceConditionReady, metav1.ConditionTrue, ReasonSucceeded)
	if got := targetAddress(t, c, "b"); got != "10.0.0.2:57400" {
		t.Errorf("address of b = %q, want the last good one", got)
	}

	updateTS(t, c, func(ts *gnmicv1alpha1.TargetSource) {
		ts.Spec.Source.Static.Devices = ts.Spec.Source.Static.Devices[:2]
	})
	reconcileTS(t, r)
	if n := len(listTargets(t, c)); n != 2 {
		t.Errorf("%d Targets after c is gone, want 2", n)
	}

	// without a name there is no telling whose Target it is
	updateTS(t, c, func(ts *gnmicv1alpha1.TargetSource) { ts.Spec.Source.Static.Devices[1].Name = "" })
	reconcileTS(t, r)
	expectCondition(t, getTS(t, c), TargetSourceConditionReady, metav1.ConditionFalse, "UnnamedDevice")
	if n := len(listTargets(t, c)); n != 2 {
		t.Errorf("%d Targets with an unnamed device, want 2", n)
	}
}

func targetAddress(t *testing.T, c client.Client, device string) string {
	t.Helper()
	for _, target := range listTargets(t, c) {
		if target.Annotations[discovery.AnnotationDiscoveredName] == device {
			return target.Spec.Address
		}
	}
	return ""
}

// After a scale-down the leftovers of the removed pods are cleared from the Targets. If
// the new pod reports a target in between, its entry stays.
func TestScaleDownCleanupKeepsTheNewOwner(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "default", Name: "leaf1"}
	conflicted := false
	c := fake.NewClientBuilder().WithScheme(secretWatchScheme(t)).
		WithObjects(targetOwnedBy("gnmic-c1-2")).WithStatusSubresource(&gnmicv1alpha1.Target{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string,
			obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if conflicted {
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}
			conflicted = true
			var live gnmicv1alpha1.Target
			if err := c.Get(ctx, key, &live); err != nil {
				return err
			}
			live.Status.ClusterStates["c1"] = gnmicv1alpha1.ClusterTargetState{Pod: "gnmic-c1-0", State: "running"}
			if err := c.Status().Update(ctx, &live); err != nil {
				return err
			}
			return apierrors.NewConflict(schema.GroupResource{Resource: "targets"}, key.Name, errors.New("modified"))
		}}).Build()
	r := &TargetStateReconciler{Client: c}
	r.removeStalePodsFromTargets(ctx, "default", "c1", "gnmic-c1", 1)
	if !conflicted {
		t.Fatal("no write was attempted")
	}

	var live gnmicv1alpha1.Target
	if err := c.Get(ctx, key, &live); err != nil {
		t.Fatal(err)
	}
	if pod := live.Status.ClusterStates["c1"].Pod; pod != "gnmic-c1-0" {
		t.Errorf("collected by %q, want gnmic-c1-0", pod)
	}
}

// When a deleted cluster cannot be cleared from the Targets, nobody tries again.
func TestKnownBug_FailedCleanupOfADeletedClusterIsNotRetried(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(secretWatchScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("api server unavailable")
		}}).Build()
	res, err := (&TargetStateReconciler{Client: c}).Reconcile(context.Background(), c1Request)
	testutil.KnownBug(t, err != nil || res.RequeueAfter > 0, false, true)
}

// The same goes for a cluster that is scaled down: its Targets go on saying that they are
// collected by a pod that no longer exists. No stream follows that pod, so the sweep that
// removes other leftovers never sees them.
func TestKnownBug_FailedCleanupAfterScalingDownIsNotRetried(t *testing.T) {
	for _, replicas := range []int32{0, 1} {
		t.Run(fmt.Sprintf("to %d", replicas), func(t *testing.T) {
			cluster := readyCluster()
			cluster.Spec.Replicas = ptr.To(replicas)
			attempts := 0
			refuse := func() error {
				attempts++
				return errors.New("api server unavailable")
			}
			c := fake.NewClientBuilder().WithScheme(secretWatchScheme(t)).
				WithObjects(cluster, statefulSet(replicas), targetOwnedBy("gnmic-c1-1")).
				WithStatusSubresource(&gnmicv1alpha1.Target{}).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
					return refuse()
				}, SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
					return refuse()
				}}).Build()
			r := &TargetStateReconciler{Client: c}
			defer r.stopStreamsForCluster("default", "c1")
			res, err := r.Reconcile(context.Background(), c1Request)
			if attempts != 1 {
				t.Fatalf("%d attempts to write the status, want 1", attempts)
			}
			testutil.KnownBug(t, err != nil || res.RequeueAfter > 0, false, true)
		})
	}
}

// Which pod collects what is read back from the Target statuses. While these are missing
// or behind, the order that keeps a moving target off two pods does not hold.
func TestKnownBug_PodsAreNotAskedWhatTheyCollect(t *testing.T) {
	// posts applies the plan and returns what each request made a pod collect
	posts := func(t *testing.T, plan *gnmic.ApplyPlan, pods int) []string {
		t.Helper()
		rec := recordPods(t)
		if _, err := NewClusterReconcilerForTest().applyConfigToPods(context.Background(), readyCluster(), plan, pods); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, post := range rec.posts {
			names := slices.Sorted(maps.Keys(post.plan.Targets))
			got = append(got, fmt.Sprintf("%s: %s", strings.TrimPrefix(post.pod, "gnmic-c1-"), strings.Join(names, " ")))
		}
		return got
	}

	// After a scale-down both controllers start at once. When TargetState is faster, it has
	// removed the entries of the leaving pod, which is then not told to let go.
	t.Run("a leaving pod is not drained", func(t *testing.T) {
		r, c := targetStateReconcilerWith(t, targetOwnedBy("gnmic-c1-1"))
		r.removeStalePodsFromTargets(context.Background(), "default", "c1", "gnmic-c1", 1)
		target := listTargets(t, c)["leaf1"]
		if len(target.Status.ClusterStates) != 0 {
			t.Fatalf("status = %+v", target.Status)
		}
		plan := planWithAssignment(map[int][]string{1: {"leaf1"}})
		plan.CurrentTargetAssignment = map[int]map[string]struct{}{} // what the statuses now say
		testutil.KnownBug(t, posts(t, plan, 1), []string{"0: default/leaf1"},
			[]string{"1: ", "0: ", "0: default/leaf1"})
	})

	// Pod 1 collects b, but its status is not written yet: b is stopped and started again.
	t.Run("a target is interrupted for nothing", func(t *testing.T) {
		plan := planWithAssignment(map[int][]string{0: {"a"}, 1: {"b"}})
		delete(plan.CurrentTargetAssignment, 1)
		testutil.KnownBug(t, posts(t, plan, 2), []string{"0: default/a", "1: ", "0: default/a", "1: default/b"},
			[]string{"0: default/a", "1: default/b", "0: default/a", "1: default/b"})
	})
}

// A changed Certificate keeps its old Ready condition until cert-manager gets to it. The
// condition says which generation it is about, and that is not looked at.
func TestKnownBug_ReadyOfTheOldCertificateIsAccepted(t *testing.T) {
	ctx := context.Background()
	cluster := readyCluster()
	cluster.UID = "cluster-uid"
	cluster.Spec.API = &gnmicv1alpha1.APIConfig{RestPort: 7890, TLS: &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "old"}}
	r := passReconciler(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		obj.SetGeneration(obj.GetGeneration() + 1) // the fake client does not count generations
		return c.Update(ctx, obj, opts...)
	}}, cluster)
	if ready, err := r.reconcileCertificates(ctx, cluster); err != nil || ready {
		t.Fatalf("new certificate: ready %v, err %v", ready, err)
	}
	var cert certmanagerv1.Certificate
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: apiCertificateName(cluster)}, &cert); err != nil {
		t.Fatal(err)
	}
	cert.Status.Conditions = []certmanagerv1.CertificateCondition{{
		Type: certmanagerv1.CertificateConditionReady, Status: cmmeta.ConditionTrue, ObservedGeneration: 1,
	}}
	if err := r.Update(ctx, &cert); err != nil {
		t.Fatal(err)
	}
	if ready, err := r.reconcileCertificates(ctx, cluster); err != nil || !ready {
		t.Fatalf("issued certificate: ready %v, err %v", ready, err)
	}

	cluster.Spec.API.TLS.IssuerRef = "new"
	ready, err := r.reconcileCertificates(ctx, cluster)
	if err != nil {
		t.Fatal(err)
	}
	testutil.KnownBug(t, ready, true, false)
}

// With the CSI driver the issuer is only named in the volume's attributes, which are not
// compared: the pods keep requesting certificates from the previous issuer.
func TestKnownBug_CSIIssuerChangeDoesNotReachThePods(t *testing.T) {
	ctx := context.Background()
	cluster := readyCluster()
	cluster.UID = "cluster-uid"
	cluster.Spec.ClientTLS = &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "old", UseCSIDriver: true}
	r := passReconciler(t, interceptor.Funcs{}, cluster)
	issuer := func() string {
		t.Helper()
		if _, err := r.reconcileStatefulSet(ctx, cluster); err != nil {
			t.Fatal(err)
		}
		var sts appsv1.StatefulSet
		if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "gnmic-c1"}, &sts); err != nil {
			t.Fatal(err)
		}
		for _, v := range sts.Spec.Template.Spec.Volumes {
			if v.CSI != nil {
				return v.CSI.VolumeAttributes[csiIssuerNameAttr]
			}
		}
		t.Fatal("no CSI volume")
		return ""
	}
	if got := issuer(); got != "old" {
		t.Fatalf("issuer = %q", got)
	}
	cluster.Spec.ClientTLS.IssuerRef = "new"
	testutil.KnownBug(t, issuer(), "old", "new")
}

// What TargetState does to the Targets when a cluster shrinks, stops or goes away.
func TestTargetStateCleanup(t *testing.T) {
	ctx := context.Background()
	target := func(name string, states map[string]string) client.Object {
		tg := &gnmicv1alpha1.Target{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
		tg.Status.ClusterStates = map[string]gnmicv1alpha1.ClusterTargetState{}
		for cluster, pod := range states {
			tg.Status.ClusterStates[cluster] = gnmicv1alpha1.ClusterTargetState{Pod: pod, State: "running", ConnectionState: "READY"}
		}
		return tg
	}
	// The issuer does not exist, so the streams of a running cluster never dial.
	running := readyCluster()
	running.Spec.API = &gnmicv1alpha1.APIConfig{RestPort: 7890, TLS: &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: "gone"}}
	stopped := readyCluster()
	stopped.Spec.Replicas = ptr.To(int32(0))

	for name, tt := range map[string]struct {
		cluster *gnmicv1alpha1.Cluster // nil: deleted
		want    []string               // Targets that still have an entry for c1
	}{
		"deleted":        {nil, nil},
		"scaled to zero": {stopped, nil},
		"scaled to one":  {running, []string{"kept", "shared"}},
	} {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{
				statefulSet(1),
				target("kept", map[string]string{"c1": "gnmic-c1-0"}),
				target("moved", map[string]string{"c1": "gnmic-c1-1"}),
				target("shared", map[string]string{"c1": "gnmic-c1-0", "c2": "gnmic-c2-3"}),
				target("other", map[string]string{"c2": "gnmic-c2-3"}),
			}
			if tt.cluster != nil {
				objs = append(objs, tt.cluster)
			}
			r, c := targetStateReconcilerWith(t, objs...)
			defer func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.stopStreamsForCluster("default", "c1")
			}()
			if _, err := r.Reconcile(ctx, c1Request); err != nil {
				t.Fatal(err)
			}

			var got []string
			for name, tg := range listTargets(t, c) {
				if _, ok := tg.Status.ClusterStates["c1"]; ok {
					got = append(got, name)
				}
				if _, ok := tg.Status.ClusterStates["c2"]; ok != (name == "shared" || name == "other") {
					t.Errorf("%s: the entry of the other cluster was changed: %v", name, tg.Status.ClusterStates)
				}
				// Targets the pass wrote to have a matching summary
				if name == "moved" && (tg.Status.Clusters != 0 || tg.Status.State != "") {
					t.Errorf("moved: %+v", tg.Status)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("entries for c1 on %v, want %v", got, tt.want)
			}
		})
	}
}
