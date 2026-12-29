package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/collector"
	"github.com/gnmic/operator/internal/gnmic"
)

// The tests in this file pin what the operator does today, end to end through a
// reconcile, so that a refactoring or a fix that changes more than it means to is
// caught. A failure here is a behaviour change: either undo it, or change the
// expectation on purpose and say so in the release notes.

func loadObjects(t *testing.T, file string) []client.Object {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var objs []client.Object
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(u); errors.Is(err, io.EOF) {
			return objs
		} else if err != nil {
			t.Fatal(err)
		}
		u.SetNamespace("default")
		objs = append(objs, u)
	}
}

// TestPlanGolden compares the whole plan with a reviewed copy. After an intended
// change, rewrite it with UPDATE_GOLDEN=1 and read the diff.
func TestPlanGolden(t *testing.T) {
	const golden = "testdata/plan/plan.golden.json"
	cluster := readyCluster()
	cluster.Spec.GRPCTunnel = &gnmicv1alpha1.GRPCTunnelConfig{Port: 57401}
	objs := append(loadObjects(t, "testdata/plan/input.yaml"), cluster, statefulSet(0))
	r := passReconciler(t, interceptor.Funcs{}, objs...)

	var first []byte
	// map iteration order must never show in the plan
	for range 5 {
		if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
			t.Fatal(err)
		}
		plan, err := r.GetClusterPlan("default", "c1")
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.MarshalIndent(plan, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(bytes.ReplaceAll(got, []byte(".svc."+gnmic.ClusterDomain()), []byte(".svc.cluster.local")), '\n')
		if first == nil {
			first = got
		} else if !bytes.Equal(first, got) {
			t.Fatalf("the same input gave two different plans:\n%s\n---\n%s", first, got)
		}
	}
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(golden, first, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, first) {
		t.Errorf("the plan changed; got:\n%s\nwant:\n%s", first, want)
	}

	for name, want := range map[string]gnmicv1alpha1.PipelineStatus{
		"core":     {Status: "Active", TargetsCount: 3, SubscriptionsCount: 1, OutputsCount: 2, TunnelTargetPoliciesCount: 1},
		"edge":     {Status: "Active", TargetsCount: 1, SubscriptionsCount: 2, OutputsCount: 2, InputsCount: 1},
		"disabled": {},
	} {
		got := livePipeline(t, r, name).Status
		got.Conditions = nil
		if !pipelineStatusEqual(got, want) {
			t.Errorf("pipeline %s status = %+v, want %+v", name, got, want)
		}
	}
}

func livePipeline(t *testing.T, r *ClusterReconciler, name string) *gnmicv1alpha1.Pipeline {
	t.Helper()
	var p gnmicv1alpha1.Pipeline
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestIncompleteAndTunnelPipelineStatus(t *testing.T) {
	base := func() []client.Object {
		return []client.Object{
			readyCluster(), statefulSet(0),
			&gnmicv1alpha1.Target{
				ObjectMeta: metav1.ObjectMeta{Name: "t1", Namespace: "default"},
				Spec:       gnmicv1alpha1.TargetSpec{Address: "10.0.0.1:57400", Profile: "prof"},
			},
			&gnmicv1alpha1.TargetProfile{ObjectMeta: metav1.ObjectMeta{Name: "prof", Namespace: "default"}},
			&gnmicv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "default"}, Spec: gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}}},
			&gnmicv1alpha1.Output{
				ObjectMeta: metav1.ObjectMeta{Name: "o1", Namespace: "default"},
				Spec:       gnmicv1alpha1.OutputSpec{Type: "file"},
			},
			&gnmicv1alpha1.TunnelTargetPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "tp", Namespace: "default"},
				Spec:       gnmicv1alpha1.TunnelTargetPolicySpec{Profile: "prof"},
			},
		}
	}
	outputs := gnmicv1alpha1.OutputSelector{OutputRefs: []string{"o1"}}
	for _, tt := range []struct {
		name    string
		spec    gnmicv1alpha1.PipelineSpec
		status  string
		reason  string
		message string
	}{
		{"no outputs", gnmicv1alpha1.PipelineSpec{TargetRefs: []string{"t1"}, SubscriptionRefs: []string{"s1"}},
			"Incomplete", "PipelineIncomplete", "Pipeline missing: outputs"},
		{"no subscriptions", gnmicv1alpha1.PipelineSpec{TargetRefs: []string{"t1"}, Outputs: outputs},
			"Incomplete", "PipelineIncomplete", "Pipeline missing: subscriptions"},
		{"no source", gnmicv1alpha1.PipelineSpec{SubscriptionRefs: []string{"s1"}, Outputs: outputs},
			"Incomplete", "PipelineIncomplete", "Pipeline missing: targets or inputs"},
		{"tunnel policy on a cluster without a tunnel",
			gnmicv1alpha1.PipelineSpec{TunnelTargetPolicyRefs: []string{"tp"}, SubscriptionRefs: []string{"s1"}, Outputs: outputs},
			"Error", "ClusterMissingTunnel", "Cluster c1 does not have gRPC tunnel configured"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.spec.ClusterRef, tt.spec.Enabled = "c1", true
			r := passReconciler(t, interceptor.Funcs{}, append(base(), &gnmicv1alpha1.Pipeline{
				ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}, Spec: tt.spec,
			})...)
			if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
				t.Fatal(err)
			}
			status := livePipeline(t, r, "p1").Status
			ready := findCondition(status.Conditions, PipelineConditionTypeReady)
			if status.Status != tt.status || ready == nil || ready.Status != metav1.ConditionFalse ||
				ready.Reason != tt.reason || !strings.Contains(ready.Message, tt.message) {
				t.Errorf("status = %q, Ready = %+v", status.Status, ready)
			}
		})
	}
}

func TestOutputServiceAddresses(t *testing.T) {
	service := func(namespace, name string, labels map[string]string, ports ...corev1.ServicePort) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
			Spec:       corev1.ServiceSpec{Ports: ports},
		}
	}
	http80, grpc90 := corev1.ServicePort{Name: "http", Port: 80}, corev1.ServicePort{Name: "grpc", Port: 90}
	brokers := map[string]string{"app": "broker"}
	r := reconcilerWith(t,
		service("default", "one", nil, http80, grpc90),
		service("other", "far", nil, http80),
		service("default", "b1", brokers, grpc90),
		service("default", "b2", brokers, grpc90),
		service("default", "b3", brokers, http80),
	)
	ref := func(name, namespace, port, url string) *gnmicv1alpha1.ServiceReference {
		return &gnmicv1alpha1.ServiceReference{Name: name, Namespace: namespace, Port: port, URL: url}
	}
	for _, tt := range []struct {
		name    string
		spec    gnmicv1alpha1.OutputSpec
		want    []string
		wantErr bool
	}{
		{name: "none configured", spec: gnmicv1alpha1.OutputSpec{Type: "nats"}},
		{name: "unsupported type", spec: gnmicv1alpha1.OutputSpec{Type: "file", ServiceRef: ref("one", "", "", "")}},
		{name: "first port by default", spec: gnmicv1alpha1.OutputSpec{Type: "nats", ServiceRef: ref("one", "", "", "")},
			want: []string{"nats://one.default.svc.DOMAIN:80"}},
		{name: "named port", spec: gnmicv1alpha1.OutputSpec{Type: "kafka", ServiceRef: ref("one", "", "grpc", "")},
			want: []string{"one.default.svc.DOMAIN:90"}},
		{name: "other namespace and url", spec: gnmicv1alpha1.OutputSpec{Type: "prometheus_write", ServiceRef: ref("far", "other", "80", "/api/v1/write")},
			want: []string{"http://far.other.svc.DOMAIN:80/api/v1/write"}},
		{name: "missing service", spec: gnmicv1alpha1.OutputSpec{Type: "nats", ServiceRef: ref("gone", "", "", "")}, wantErr: true},
		{name: "missing port", spec: gnmicv1alpha1.OutputSpec{Type: "nats", ServiceRef: ref("one", "", "nope", "")}, wantErr: true},
		{name: "selector skips services without the port", spec: gnmicv1alpha1.OutputSpec{Type: "kafka",
			ServiceSelector: &gnmicv1alpha1.ServiceSelector{MatchLabels: brokers, Port: "grpc", URL: "x"}},
			want: []string{"b1.default.svc.DOMAIN:90/x", "b2.default.svc.DOMAIN:90/x"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.resolveOutputServiceAddresses(context.Background(), &gnmicv1alpha1.Output{
				ObjectMeta: metav1.ObjectMeta{Name: "o", Namespace: "default"}, Spec: tt.spec,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			for i := range tt.want {
				tt.want[i] = strings.ReplaceAll(tt.want[i], "DOMAIN", gnmic.ClusterDomain())
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// Every resource a pipeline can use has to wake its cluster, by ref and by selector.
func TestWatchesWakeTheReferencingCluster(t *testing.T) {
	type spec = gnmicv1alpha1.PipelineSpec
	labels := map[string]string{"pick": "me"}
	selectors := []metav1.LabelSelector{{MatchLabels: labels}}
	refs := []string{"x"}
	named := metav1.ObjectMeta{Name: "x", Namespace: "default"}
	labelled := metav1.ObjectMeta{Name: "y", Namespace: "default", Labels: labels}
	type mapper = func(*ClusterReconciler, context.Context, client.Object) []reconcile.Request

	for _, tt := range []struct {
		name            string
		mapFunc         mapper
		object          func(metav1.ObjectMeta) client.Object
		byRef, bySelect spec
	}{
		{"target", (*ClusterReconciler).findClustersForTarget,
			func(m metav1.ObjectMeta) client.Object { return &gnmicv1alpha1.Target{ObjectMeta: m} },
			spec{TargetRefs: refs}, spec{TargetSelectors: selectors}},
		{"subscription", (*ClusterReconciler).findClustersForSubscription,
			func(m metav1.ObjectMeta) client.Object { return &gnmicv1alpha1.Subscription{ObjectMeta: m} },
			spec{SubscriptionRefs: refs}, spec{SubscriptionSelectors: selectors}},
		{"output", (*ClusterReconciler).findClustersForOutput,
			func(m metav1.ObjectMeta) client.Object { return &gnmicv1alpha1.Output{ObjectMeta: m} },
			spec{Outputs: gnmicv1alpha1.OutputSelector{OutputRefs: refs}},
			spec{Outputs: gnmicv1alpha1.OutputSelector{OutputSelectors: selectors}}},
		{"input", (*ClusterReconciler).findClustersForInput,
			func(m metav1.ObjectMeta) client.Object { return &gnmicv1alpha1.Input{ObjectMeta: m} },
			spec{Inputs: gnmicv1alpha1.InputSelector{InputRefs: refs}},
			spec{Inputs: gnmicv1alpha1.InputSelector{InputSelectors: selectors}}},
		{"output processor", (*ClusterReconciler).findClustersForProcessor,
			func(m metav1.ObjectMeta) client.Object { return &gnmicv1alpha1.Processor{ObjectMeta: m} },
			spec{Outputs: gnmicv1alpha1.OutputSelector{ProcessorRefs: refs}},
			spec{Outputs: gnmicv1alpha1.OutputSelector{ProcessorSelectors: selectors}}},
		{"input processor", (*ClusterReconciler).findClustersForProcessor,
			func(m metav1.ObjectMeta) client.Object { return &gnmicv1alpha1.Processor{ObjectMeta: m} },
			spec{Inputs: gnmicv1alpha1.InputSelector{ProcessorRefs: refs}},
			spec{Inputs: gnmicv1alpha1.InputSelector{ProcessorSelectors: selectors}}},
		{"tunnel target policy", (*ClusterReconciler).findClustersForTunnelTargetPolicy,
			func(m metav1.ObjectMeta) client.Object { return &gnmicv1alpha1.TunnelTargetPolicy{ObjectMeta: m} },
			spec{TunnelTargetPolicyRefs: refs}, spec{TunnelTargetPolicySelectors: selectors}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pipeline := func(name, cluster string, s spec) *gnmicv1alpha1.Pipeline {
				s.ClusterRef, s.Enabled = cluster, true
				return &gnmicv1alpha1.Pipeline{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: s}
			}
			r := reconcilerWith(t, pipeline("a", "by-ref", tt.byRef), pipeline("b", "by-selector", tt.bySelect))
			woken := func(m metav1.ObjectMeta) []string {
				var names []string
				for _, req := range tt.mapFunc(r, context.Background(), tt.object(m)) {
					names = append(names, req.Name)
				}
				return names
			}
			if got := woken(named); !slices.Equal(got, []string{"by-ref"}) {
				t.Errorf("by ref: woke %v", got)
			}
			if got := woken(labelled); !slices.Equal(got, []string{"by-selector"}) {
				t.Errorf("by selector: woke %v", got)
			}
			if got := woken(metav1.ObjectMeta{Name: "z", Namespace: "default"}); len(got) != 0 {
				t.Errorf("unrelated object woke %v", got)
			}
		})
	}
}

// podRecorder stands in for the collectors and keeps every plan they are sent, in order.
type podRecorder struct {
	posts []podPost
	fail  string // substring of the host that answers 500
}

type podPost struct {
	pod  string
	plan gnmic.ApplyPlan
}

func (p *podRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	var plan gnmic.ApplyPlan
	if err := json.NewDecoder(req.Body).Decode(&plan); err != nil {
		return nil, err
	}
	pod, _, _ := strings.Cut(req.URL.Host, ".")
	p.posts = append(p.posts, podPost{pod: pod, plan: plan})
	code := http.StatusOK
	if p.fail != "" && strings.Contains(pod, p.fail) {
		code = http.StatusInternalServerError
	}
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func recordPods(t *testing.T) *podRecorder {
	t.Helper()
	original := http.DefaultTransport
	rec := &podRecorder{}
	http.DefaultTransport = rec
	t.Cleanup(func() { http.DefaultTransport = original })
	return rec
}

func planWithAssignment(assignment map[int][]string) *gnmic.ApplyPlan {
	objs := gnmic.NewPipelineData()
	objs.TargetProfiles["default/prof"] = gnmicv1alpha1.TargetProfileSpec{}
	objs.Subscriptions["default/p/s"] = gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}}
	for pod, targets := range assignment {
		for _, name := range targets {
			objs.Targets["default/"+name] = gnmicv1alpha1.Target{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec:       gnmicv1alpha1.TargetSpec{Address: name + ":57400", Profile: "prof"},
				Status: gnmicv1alpha1.TargetStatus{ClusterStates: map[string]gnmicv1alpha1.ClusterTargetState{
					"c1": {Pod: "gnmic-c1-" + string(rune('0'+pod))},
				}},
			}
		}
	}
	plan, err := gnmic.NewPlanBuilder("c1", nil).AddPipeline("default/p", objs).Build()
	if err != nil {
		panic(err)
	}
	return plan
}

// While targets move between pods, no target may ever be configured on two of them,
// whatever the order in which the pods are updated.
func TestMovingTargetsNeverDoubleCollects(t *testing.T) {
	for name, tt := range map[string]struct {
		before   map[int][]string
		pods     int
		capacity int
	}{
		"scale up":   {before: map[int][]string{0: {"a", "b", "c", "d", "e", "f"}}, pods: 3, capacity: 2},
		"scale down": {before: map[int][]string{0: {"a"}, 1: {"b"}, 2: {"c", "d"}}, pods: 2, capacity: 2},
	} {
		t.Run(name, func(t *testing.T) {
			rec := recordPods(t)
			r := NewClusterReconcilerForTest()
			cluster := readyCluster()
			cluster.Spec.TargetDistribution = &gnmicv1alpha1.TargetDistributionConfig{PodCapacity: tt.capacity}

			holds := map[string]map[string]bool{}
			total := 0
			for pod, targets := range tt.before {
				set := map[string]bool{}
				for _, target := range targets {
					set["default/"+target] = true
					total++
				}
				holds["gnmic-c1-"+string(rune('0'+pod))] = set
			}
			unassigned, err := r.applyConfigToPods(context.Background(), cluster, planWithAssignment(tt.before), tt.pods)
			if err != nil || unassigned != 0 {
				t.Fatalf("unassigned = %d, err = %v", unassigned, err)
			}
			for i, post := range rec.posts {
				set := map[string]bool{}
				for target := range post.plan.Targets {
					set[target] = true
				}
				holds[post.pod] = set
				seen := map[string]string{}
				for pod, targets := range holds {
					for target := range targets {
						if other, twice := seen[target]; twice {
							t.Fatalf("after request %d (%s), %s is on both %s and %s", i, post.pod, target, pod, other)
						}
						seen[target] = pod
					}
				}
			}
			collected := 0
			for pod, targets := range holds {
				if int(pod[len(pod)-1]-'0') >= tt.pods && len(targets) > 0 {
					t.Errorf("%s is going away but still holds %v", pod, slices.Collect(maps.Keys(targets)))
				}
				collected += len(targets)
			}
			if collected != total {
				t.Errorf("%d targets end up collected, want %d", collected, total)
			}
		})
	}
}

// An unchanged plan is not sent again; a pod that failed is retried and the others are not.
func TestOnlyChangedPodsAreSentTheConfig(t *testing.T) {
	rec := recordPods(t)
	r := NewClusterReconcilerForTest()
	r.Applied = collector.NewApplyCache()
	cluster := readyCluster()
	cluster.Spec.Replicas = ptr.To[int32](2)
	plan := planWithAssignment(map[int][]string{0: {"a"}, 1: {"b"}})
	plan.CurrentTargetAssignment = nil // first apply: nothing to shrink
	apply := func() (pods []string, err error) {
		rec.posts = nil
		_, err = r.applyConfigToPods(context.Background(), cluster, plan, 2)
		for _, post := range rec.posts {
			pods = append(pods, post.pod)
		}
		return pods, err
	}

	rec.fail = "c1-1"
	if pods, err := apply(); err == nil || !slices.Equal(pods, []string{"gnmic-c1-0", "gnmic-c1-1"}) {
		t.Fatalf("sent to %v, err = %v", pods, err)
	}
	rec.fail = ""
	if pods, err := apply(); err != nil || !slices.Equal(pods, []string{"gnmic-c1-1"}) {
		t.Fatalf("retry sent to %v, err = %v; want only the pod that failed", pods, err)
	}
	if pods, err := apply(); err != nil || len(pods) != 0 {
		t.Fatalf("unchanged plan sent to %v, err = %v", pods, err)
	}
}

func TestPrometheusServiceFollowsItsOutput(t *testing.T) {
	ctx := context.Background()
	out := promOutput("o1", `{"listen": ":9999"}`)
	out.Spec.Service = &gnmicv1alpha1.OutputServiceSpec{
		Type:        corev1.ServiceTypeNodePort,
		Labels:      map[string]string{"team": "net", "operator.gnmic.dev/cluster": "hijack"},
		Annotations: map[string]string{"note": "a"},
	}
	cluster := readyCluster()
	cluster.UID = "cluster-uid"
	r := passReconciler(t, withUID, cluster, statefulSet(0), promPipelineCR("o1"), out,
		&gnmicv1alpha1.Target{
			ObjectMeta: metav1.ObjectMeta{Name: "t1", Namespace: "default"},
			Spec:       gnmicv1alpha1.TargetSpec{Address: "10.0.0.1:57400", Profile: "prof"},
		},
		&gnmicv1alpha1.TargetProfile{ObjectMeta: metav1.ObjectMeta{Name: "prof", Namespace: "default"}},
		&gnmicv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "s1", Namespace: "default"}, Spec: gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}}},
	)
	service := func() (*corev1.Service, error) {
		t.Helper()
		if _, err := r.Reconcile(ctx, c1Request); err != nil {
			t.Fatal(err)
		}
		var svc corev1.Service
		return &svc, r.Get(ctx, client.ObjectKey{Namespace: "default", Name: "gnmic-c1-prom-p1-o1"}, &svc)
	}

	svc, err := service()
	if err != nil {
		t.Fatal(err)
	}
	wantLabels := map[string]string{
		"team": "net", "app.kubernetes.io/name": "gnmic", "app.kubernetes.io/managed-by": "gnmic-operator",
		"operator.gnmic.dev/cluster": "c1", "operator.gnmic.dev/service-type": "prometheus-output",
		"operator.gnmic.dev/output": "o1", "operator.gnmic.dev/pipeline": "p1",
	}
	if !maps.Equal(svc.Labels, wantLabels) || svc.Spec.Type != corev1.ServiceTypeNodePort || svc.Annotations["note"] != "a" {
		t.Errorf("service = %+v", svc)
	}
	if again, err := service(); err != nil || again.ResourceVersion != svc.ResourceVersion {
		t.Errorf("an unchanged Service was rewritten (err = %v)", err)
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(out), out); err != nil {
		t.Fatal(err)
	}
	out.Spec.Service = nil
	out.Spec.Config.Raw = []byte(`{"listen": ":9998", "path": "/m"}`)
	if err := r.Update(ctx, out); err != nil {
		t.Fatal(err)
	}
	if svc, err = service(); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.Ports[0].Port != 9998 || svc.Labels["team"] != "" ||
		svc.Annotations["note"] != "" || svc.Annotations["prometheus.io/path"] != "/m" {
		t.Errorf("service did not follow the Output: %+v", svc)
	}

	// Once nothing uses the output, its Service goes.
	if err := r.Delete(ctx, livePipeline(t, r, "p1")); err != nil {
		t.Fatal(err)
	}
	if _, err := service(); client.IgnoreNotFound(err) != nil || err == nil {
		t.Errorf("service still there after its pipeline was deleted: %v", err)
	}
}
