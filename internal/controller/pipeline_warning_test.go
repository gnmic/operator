package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/gnmic"
)

func TestPipelineWarningForIncompletePipelines(t *testing.T) {
	plain := &gnmicv1alpha1.Cluster{}
	gnmi := &gnmicv1alpha1.Cluster{Spec: gnmicv1alpha1.ClusterSpec{API: &gnmicv1alpha1.APIConfig{GNMIPort: 9393}}}
	for _, tt := range []struct {
		name    string
		cluster *gnmicv1alpha1.Cluster
		has     string // t(arget), p(olicy), s(ubscription), i(nput), o(utput)
		want    string // "" for no warning
	}{
		{"complete", plain, "tso", ""},
		{"complete tunnel", plain, "pso", ""},
		{"only inputs", plain, "io", ""},
		{"nothing to collect", plain, "so", ""},
		{"empty", plain, "", ""},
		{"no outputs", plain, "ts", "from 0.8.0 on it is left out"},
		{"no outputs, tunnel", plain, "ps", "from 0.8.0 on it is left out"},
		{"no outputs, served over gNMI", gnmi, "ts", "only served over gNMI"},
		{"no subscriptions", gnmi, "to", "no subscriptions"},
		{"inputs without outputs", gnmi, "i", "inputs but no outputs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := gnmic.NewPipelineData()
			for _, kind := range tt.has {
				switch kind {
				case 't':
					data.Targets["default/x"] = gnmicv1alpha1.Target{}
				case 'p':
					data.TunnelTargetPolicies["default/x"] = gnmicv1alpha1.TunnelTargetPolicySpec{}
				case 's':
					data.Subscriptions["default/p/x"] = gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}}
				case 'i':
					data.Inputs["default/p/x"] = gnmicv1alpha1.InputSpec{}
				case 'o':
					data.Outputs["default/p/x"] = gnmicv1alpha1.OutputSpec{}
				}
			}
			got := pipelineWarning(tt.cluster, data)
			if tt.want == "" {
				if got != nil {
					t.Errorf("unexpected warning: %+v", got)
				}
				return
			}
			if got == nil || got.reason != ReasonIncompleteUnsupported || !strings.Contains(got.message, tt.want) {
				t.Errorf("warning = %+v, want one with %q", got, tt.want)
			}
		})
	}
}

// A subscription that cannot be used is reported once, the rest of the pipeline is applied,
// and the warning goes away with its cause.
func TestPipelineWarningIsReportedOnce(t *testing.T) {
	pods := recordPods(t)
	events := record.NewFakeRecorder(10)
	objs, _ := isolationObjects(nil)
	group := &gnmicv1alpha1.Subscription{ObjectMeta: metav1.ObjectMeta{Name: "group", Namespace: "default"}, Spec: gnmicv1alpha1.SubscriptionSpec{StreamSubscriptions: []string{"gone"}}}
	for _, obj := range objs {
		if p, ok := obj.(*gnmicv1alpha1.Pipeline); ok {
			p.Spec.SubscriptionRefs = append(p.Spec.SubscriptionRefs, "group")
		}
	}
	r := passReconciler(t, withUID, append(objs, client.Object(group))...)
	r.Recorder = events
	for range 2 {
		if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
			t.Fatal(err)
		}
	}
	good := livePipeline(t, r, "good")
	warning := findCondition(good.Status.Conditions, PipelineConditionTypeWarning)
	if warning == nil || warning.Reason != ReasonSubscriptionProblem || !strings.Contains(warning.Message, `"group" is left out`) {
		t.Errorf("Warning = %+v", warning)
	}
	if !hasCondition(good, metav1.ConditionTrue, "PipelineReady", "") {
		t.Errorf("the pipeline is not ready: %+v", good.Status)
	}
	if n := len(events.Events); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
	if len(pods.posts) == 0 || len(pods.posts[0].plan.Subscriptions) != 1 {
		t.Errorf("want one subscription sent: %+v", pods.posts)
	}

	var live gnmicv1alpha1.Subscription
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(group), &live); err != nil {
		t.Fatal(err)
	}
	live.Spec = gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}}
	if err := r.Update(context.Background(), &live); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), c1Request); err != nil {
		t.Fatal(err)
	}
	if w := findCondition(livePipeline(t, r, "good").Status.Conditions, PipelineConditionTypeWarning); w != nil {
		t.Errorf("the warning stays: %+v", w)
	}
}
