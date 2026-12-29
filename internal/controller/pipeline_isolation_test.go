package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// isolationObjects is a cluster with one healthy pipeline, "good", and one that uses
// target t2, profile prof2 and output o2 and has been broken by breakIt.
func isolationObjects(breakIt func(p *gnmicv1alpha1.Pipeline, prof *gnmicv1alpha1.TargetProfile, out *gnmicv1alpha1.Output)) (healthy, broken []client.Object) {
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: "default"} }
	target := func(name, profile string) client.Object {
		return &gnmicv1alpha1.Target{ObjectMeta: meta(name), Spec: gnmicv1alpha1.TargetSpec{Address: name + ":57400", Profile: profile}}
	}
	pipeline := func(name, target, output string) *gnmicv1alpha1.Pipeline {
		return &gnmicv1alpha1.Pipeline{ObjectMeta: meta(name), Spec: gnmicv1alpha1.PipelineSpec{
			ClusterRef: "c1", Enabled: true, TargetRefs: []string{target}, SubscriptionRefs: []string{"s1"},
			Outputs: gnmicv1alpha1.OutputSelector{OutputRefs: []string{output}},
		}}
	}
	cluster := readyCluster()
	cluster.UID = "cluster-uid"
	healthy = []client.Object{
		cluster, statefulSet(1),
		&gnmicv1alpha1.Subscription{ObjectMeta: meta("s1"), Spec: gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}}},
		pipeline("good", "t1", "o1"), target("t1", "prof1"),
		&gnmicv1alpha1.TargetProfile{ObjectMeta: meta("prof1")}, promOutput("o1", ""),
	}
	p, prof, out := pipeline("bad", "t2", "o2"), &gnmicv1alpha1.TargetProfile{ObjectMeta: meta("prof2")}, promOutput("o2", "")
	if breakIt != nil {
		breakIt(p, prof, out)
	}
	return healthy, []client.Object{p, target("t2", "prof2"), prof, out}
}

var withUID = interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	// the fake client gives new objects no UID, and nothing is deleted without one
	obj.SetUID(types.UID(obj.GetName()))
	return c.Create(ctx, obj, opts...)
}}

var brokenPipelines = map[string]struct {
	breakIt func(*gnmicv1alpha1.Pipeline, *gnmicv1alpha1.TargetProfile, *gnmicv1alpha1.Output)
	reason  string
	message string
}{
	"missing credentials Secret": {
		func(_ *gnmicv1alpha1.Pipeline, prof *gnmicv1alpha1.TargetProfile, _ *gnmicv1alpha1.Output) {
			prof.Spec.CredentialsRef = "gone"
		}, "UnresolvedReferences", "secret/gone"},
	"numeric listen": {
		func(_ *gnmicv1alpha1.Pipeline, _ *gnmicv1alpha1.TargetProfile, out *gnmicv1alpha1.Output) {
			out.Spec.Config = apiextensionsv1.JSON{Raw: []byte(`{"listen": 9804}`)}
		}, "InvalidConfiguration", "listen must be a string"},
	"listen port out of range": {
		func(_ *gnmicv1alpha1.Pipeline, _ *gnmicv1alpha1.TargetProfile, out *gnmicv1alpha1.Output) {
			out.Spec.Config = apiextensionsv1.JSON{Raw: []byte(`{"listen": ":99999"}`)}
		}, "InvalidConfiguration", "99999"},
	"config is not an object": {
		func(_ *gnmicv1alpha1.Pipeline, _ *gnmicv1alpha1.TargetProfile, out *gnmicv1alpha1.Output) {
			out.Spec = gnmicv1alpha1.OutputSpec{Type: "file", Config: apiextensionsv1.JSON{Raw: []byte(`["a"]`)}}
		}, "InvalidConfiguration", "default/bad/o2"},
	"invalid selector": {
		func(p *gnmicv1alpha1.Pipeline, _ *gnmicv1alpha1.TargetProfile, _ *gnmicv1alpha1.Output) {
			p.Spec.TargetSelectors = []metav1.LabelSelector{{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Like"}}}}
		}, "InvalidConfiguration", "targetSelectors"},
	"invalid Service label": {
		func(_ *gnmicv1alpha1.Pipeline, _ *gnmicv1alpha1.TargetProfile, out *gnmicv1alpha1.Output) {
			out.Spec.Service = &gnmicv1alpha1.OutputServiceSpec{Labels: map[string]string{"team": "not valid!"}}
		}, "InvalidConfiguration", "not valid!"},
}

func hasCondition(p *gnmicv1alpha1.Pipeline, status metav1.ConditionStatus, reason, message string) bool {
	c := findCondition(p.Status.Conditions, PipelineConditionTypeReady)
	return c != nil && c.Status == status && c.Reason == reason && strings.Contains(c.Message, message)
}

// Whatever is wrong with one pipeline, the others are applied and the Cluster is fine.
func TestBrokenPipelineDoesNotStopTheOthers(t *testing.T) {
	for name, tt := range brokenPipelines {
		t.Run(name, func(t *testing.T) {
			pods := recordPods(t)
			healthy, broken := isolationObjects(tt.breakIt)
			r := passReconciler(t, withUID, append(healthy, broken...)...)
			if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
				t.Fatalf("one pipeline failed the whole pass: %v", err)
			}

			if len(pods.posts) == 0 {
				t.Fatal("nothing was sent to the pod")
			}
			sent := pods.posts[len(pods.posts)-1].plan
			if len(sent.Targets) != 1 || sent.Targets["default/t1"] == nil || len(sent.Outputs) != 1 {
				t.Errorf("sent targets %v, outputs %v", keysOf(sent.Targets), keysOf(sent.Outputs))
			}
			wantCondition(t, liveCluster(t, r), ConditionTypeReady, metav1.ConditionTrue, "ClusterReady")
			if good := livePipeline(t, r, "good"); !hasCondition(good, metav1.ConditionTrue, "PipelineReady", "") {
				t.Errorf("healthy pipeline: %+v", good.Status)
			}
			bad := livePipeline(t, r, "bad")
			if bad.Status.Status != "Error" || !hasCondition(bad, metav1.ConditionFalse, tt.reason, tt.message) {
				t.Errorf("broken pipeline: %+v", bad.Status)
			}

			// a pipeline that stays broken must not be written on every pass
			if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
				t.Fatal(err)
			}
			if again := livePipeline(t, r, "bad"); again.ResourceVersion != bad.ResourceVersion {
				t.Errorf("unchanged status was rewritten: %+v", again.Status)
			}
		})
	}
}

// With no pipeline left to apply, the pods keep what they have: an empty plan would
// stop all collection over one mistake.
func TestOnlyBrokenPipelinesLeaveTheCollectorsAlone(t *testing.T) {
	cases := map[string]func(*gnmicv1alpha1.Pipeline, *gnmicv1alpha1.TargetProfile, *gnmicv1alpha1.Output){
		"tunnel policy without a tunnel": func(p *gnmicv1alpha1.Pipeline, _ *gnmicv1alpha1.TargetProfile, _ *gnmicv1alpha1.Output) {
			p.Spec.TunnelTargetPolicyRefs = []string{"tp"}
		},
	}
	reasons := map[string]string{"tunnel policy without a tunnel": "InvalidPipelines"}
	for name, tt := range brokenPipelines {
		cases[name] = tt.breakIt
		reasons[name] = "InvalidPipelines"
		if tt.reason == "UnresolvedReferences" {
			reasons[name] = tt.reason
		}
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			pods := recordPods(t)
			healthy, broken := isolationObjects(breakIt)
			objs := append(broken, healthy[0], healthy[1], healthy[2], &gnmicv1alpha1.TunnelTargetPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "tp", Namespace: "default"},
				Spec:       gnmicv1alpha1.TunnelTargetPolicySpec{Profile: "prof2"},
			})
			r := passReconciler(t, withUID, objs...)
			if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
				t.Fatal(err)
			}
			if len(pods.posts) != 0 {
				t.Errorf("sent %d plan(s) to the pod", len(pods.posts))
			}
			wantCondition(t, liveCluster(t, r), ConditionTypeConfigApplied, metav1.ConditionFalse, reasons[name])
		})
	}
}

// Not being able to read a Secret says nothing about the pipeline. Dropping it would
// stop its targets during an API server hiccup, so the pass fails and is retried.
func TestFailureToReadASecretDoesNotDropThePipeline(t *testing.T) {
	pods := recordPods(t)
	healthy, broken := isolationObjects(brokenPipelines["missing credentials Secret"].breakIt)
	funcs := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Secret); ok {
			return errors.New("api server unavailable")
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	r := passReconciler(t, funcs, append(healthy, broken...)...)
	if _, err := r.Reconcile(context.Background(), c1Request); err == nil {
		t.Fatal("want an error, so that the pass is retried")
	}
	if len(pods.posts) != 0 {
		t.Errorf("sent %d plan(s) to the pod", len(pods.posts))
	}
	wantCondition(t, liveCluster(t, r), ConditionTypeConfigApplied, metav1.ConditionFalse, ReasonReconcileFailed)
}

// A Service can carry an address that people depend on. It survives while its pipeline
// is broken, and goes when its Output does.
func TestBrokenPipelineKeepsItsPrometheusService(t *testing.T) {
	ctx := context.Background()
	for name, tt := range brokenPipelines {
		if name == "config is not an object" {
			continue // breaks the pipeline by turning the output into another type
		}
		t.Run(name, func(t *testing.T) {
			recordPods(t)
			healthy, working := isolationObjects(nil)
			r := passReconciler(t, withUID, append(healthy, working...)...)
			service := func() error {
				t.Helper()
				if _, err := r.Reconcile(ctx, c1Request); err != nil {
					t.Fatal(err)
				}
				return r.Get(ctx, client.ObjectKey{Namespace: "default", Name: "gnmic-c1-prom-bad-o2"}, &corev1.Service{})
			}
			if err := service(); err != nil {
				t.Fatal(err)
			}

			p, prof, out := working[0].(*gnmicv1alpha1.Pipeline), working[2].(*gnmicv1alpha1.TargetProfile), working[3].(*gnmicv1alpha1.Output)
			for _, obj := range []client.Object{p, prof, out} {
				if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
					t.Fatal(err)
				}
			}
			tt.breakIt(p, prof, out)
			for _, obj := range []client.Object{p, prof, out} {
				if err := r.Update(ctx, obj); err != nil {
					t.Fatal(err)
				}
			}
			if err := service(); err != nil {
				t.Errorf("the Service went with the broken pipeline: %v", err)
			}

			if name == "invalid selector" {
				return // nothing of the pipeline is resolved, so its outputs are not known
			}
			if err := r.Delete(ctx, out); err != nil {
				t.Fatal(err)
			}
			if err := service(); err == nil {
				t.Error("the Service outlived its Output")
			}
		})
	}
}

func TestPrometheusServiceForDottedAndLongNames(t *testing.T) {
	long := strings.Repeat("a", 60) + ".example.com"
	recordPods(t)
	healthy, _ := isolationObjects(nil)
	healthy[3].(*gnmicv1alpha1.Pipeline).Spec.Outputs.OutputRefs = []string{"metrics.v1", long}
	r := passReconciler(t, withUID, append(healthy, promOutput("metrics.v1", ""), promOutput(long, ""))...)
	if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
		t.Fatal(err)
	}
	var services corev1.ServiceList
	if err := r.List(context.Background(), &services, client.MatchingLabels{"operator.gnmic.dev/service-type": "prometheus-output"}); err != nil {
		t.Fatal(err)
	}
	if len(services.Items) != 2 {
		t.Fatalf("%d services, want 2", len(services.Items))
	}
	for _, svc := range services.Items {
		if strings.Contains(svc.Name, ".") || len(svc.Name) > 63 || len(svc.Labels["operator.gnmic.dev/output"]) > 63 {
			t.Errorf("not a valid Service: %s %v", svc.Name, svc.Labels)
		}
	}
}

// gNMIc refuses the config of the whole cluster over one subscription with history, so
// only the pipeline that uses it is left out.
func TestHistoryStopsOnlyItsPipeline(t *testing.T) {
	pods := recordPods(t)
	healthy, broken := isolationObjects(func(p *gnmicv1alpha1.Pipeline, _ *gnmicv1alpha1.TargetProfile, _ *gnmicv1alpha1.Output) {
		p.Spec.SubscriptionRefs = append(p.Spec.SubscriptionRefs, "past")
	})
	past := &gnmicv1alpha1.Subscription{
		ObjectMeta: metav1.ObjectMeta{Name: "past", Namespace: "default"},
		Spec: gnmicv1alpha1.SubscriptionSpec{
			Paths: []string{"/"}, History: &gnmicv1alpha1.SubscriptionHistoryConfig{Snapshot: metav1.Now()},
		},
	}
	r := passReconciler(t, withUID, append(append(healthy, broken...), past)...)
	if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
		t.Fatal(err)
	}
	if len(pods.posts) == 0 || len(pods.posts[0].plan.Targets) != 1 || pods.posts[0].plan.Targets["default/t1"] == nil {
		t.Errorf("sent %+v, want only the healthy pipeline", pods.posts)
	}
	if bad := livePipeline(t, r, "bad"); !hasCondition(bad, metav1.ConditionFalse, "InvalidConfiguration", "history") {
		t.Errorf("status = %+v", bad.Status)
	}
}
