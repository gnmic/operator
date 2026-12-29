package v1alpha1

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	operatorv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// expect fails the test unless what was accepted exactly when it should be.
func expect(t *testing.T, what string, err error, accepted bool) {
	t.Helper()
	if (err == nil) != accepted {
		t.Errorf("%s: accepted = %t, want %t (%v)", what, err == nil, accepted, err)
	}
}

// update runs the update validation of one kind.
func update[T client.Object](v admission.Validator[T], old, obj T) func() (admission.Warnings, error) {
	return func() (admission.Warnings, error) { return v.ValidateUpdate(context.Background(), old, obj) }
}

// An object that breaks a rule can still be edited, with a warning, and deleted: it may be
// older than the rule. Breaking a rule with the update itself is refused, for every kind
// that has rules.
func TestExistingProblemsDoNotBlockUpdates(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "x", Namespace: "default"}
	deleting := metav1.ObjectMeta{Name: "x", Namespace: "default", DeletionTimestamp: ptr.To(metav1.Now())}

	badCluster := &operatorv1alpha1.Cluster{ObjectMeta: meta, Spec: operatorv1alpha1.ClusterSpec{Image: "gnmic", Replicas: ptr.To(int32(0))}}
	goodCluster := badCluster.DeepCopy()
	goodCluster.Spec.Replicas = ptr.To(int32(1))
	badPipeline := &operatorv1alpha1.Pipeline{ObjectMeta: meta}
	goodPipeline := &operatorv1alpha1.Pipeline{ObjectMeta: meta, Spec: operatorv1alpha1.PipelineSpec{
		ClusterRef: "c1", TargetRefs: []string{"t"}, SubscriptionRefs: []string{"s"},
		Outputs: operatorv1alpha1.OutputSelector{OutputRefs: []string{"o"}},
	}}
	badTarget := &operatorv1alpha1.Target{ObjectMeta: meta}
	goodTarget := &operatorv1alpha1.Target{ObjectMeta: meta, Spec: operatorv1alpha1.TargetSpec{Address: "r1:57400", Profile: "p"}}
	badSubscription := &operatorv1alpha1.Subscription{ObjectMeta: meta}
	goodSubscription := &operatorv1alpha1.Subscription{ObjectMeta: meta, Spec: operatorv1alpha1.SubscriptionSpec{Paths: []string{"/"}}}
	badPolicy := &operatorv1alpha1.TunnelTargetPolicy{ObjectMeta: meta}
	goodPolicy := &operatorv1alpha1.TunnelTargetPolicy{ObjectMeta: meta, Spec: operatorv1alpha1.TunnelTargetPolicySpec{Profile: "p"}}
	badProfile := &operatorv1alpha1.TargetProfile{ObjectMeta: meta}
	goodProfile := &operatorv1alpha1.TargetProfile{ObjectMeta: meta, Spec: operatorv1alpha1.TargetProfileSpec{
		Encoding: "JSON", Timeout: metav1.Duration{Duration: time.Second}, RetryTimer: metav1.Duration{Duration: 2 * time.Second},
	}}
	// the list of supported types used to come in random order
	badSource := &operatorv1alpha1.TargetSource{ObjectMeta: meta, Spec: operatorv1alpha1.TargetSourceSpec{Source: operatorv1alpha1.SourceSpec{Type: "Unknown"}}}
	goodSource := &operatorv1alpha1.TargetSource{ObjectMeta: meta, Spec: operatorv1alpha1.TargetSourceSpec{Source: operatorv1alpha1.SourceSpec{
		Type:   operatorv1alpha1.SourceTypeStatic,
		Static: &operatorv1alpha1.StaticSource{Devices: []operatorv1alpha1.StaticDevice{{Name: "r1", Address: "r1"}}},
	}}}

	deletingCluster, deletingPipeline, deletingTarget := badCluster.DeepCopy(), badPipeline.DeepCopy(), badTarget.DeepCopy()
	deletingSubscription, deletingPolicy := badSubscription.DeepCopy(), badPolicy.DeepCopy()
	deletingProfile, deletingSource := badProfile.DeepCopy(), badSource.DeepCopy()
	for _, obj := range []*metav1.ObjectMeta{
		&deletingCluster.ObjectMeta, &deletingPipeline.ObjectMeta, &deletingTarget.ObjectMeta, &deletingSubscription.ObjectMeta,
		&deletingPolicy.ObjectMeta, &deletingProfile.ObjectMeta, &deletingSource.ObjectMeta,
	} {
		*obj = deleting
	}

	type check = func() (admission.Warnings, error)
	for kind, c := range map[string]struct{ unchanged, broken, repaired, deleted check }{
		"Cluster": {
			update(&ClusterCustomValidator{}, badCluster, badCluster), update(&ClusterCustomValidator{}, goodCluster, badCluster),
			update(&ClusterCustomValidator{}, badCluster, goodCluster), update(&ClusterCustomValidator{}, goodCluster, deletingCluster),
		},
		"Pipeline": {
			update(&PipelineCustomValidator{}, badPipeline, badPipeline), update(&PipelineCustomValidator{}, goodPipeline, badPipeline),
			update(&PipelineCustomValidator{}, badPipeline, goodPipeline), update(&PipelineCustomValidator{}, goodPipeline, deletingPipeline),
		},
		"Target": {
			update(&TargetCustomValidator{}, badTarget, badTarget), update(&TargetCustomValidator{}, goodTarget, badTarget),
			update(&TargetCustomValidator{}, badTarget, goodTarget), update(&TargetCustomValidator{}, goodTarget, deletingTarget),
		},
		"Subscription": {
			update(&SubscriptionCustomValidator{}, badSubscription, badSubscription), update(&SubscriptionCustomValidator{}, goodSubscription, badSubscription),
			update(&SubscriptionCustomValidator{}, badSubscription, goodSubscription), update(&SubscriptionCustomValidator{}, goodSubscription, deletingSubscription),
		},
		"TunnelTargetPolicy": {
			update(&TunnelTargetPolicyCustomValidator{}, badPolicy, badPolicy), update(&TunnelTargetPolicyCustomValidator{}, goodPolicy, badPolicy),
			update(&TunnelTargetPolicyCustomValidator{}, badPolicy, goodPolicy), update(&TunnelTargetPolicyCustomValidator{}, goodPolicy, deletingPolicy),
		},
		"TargetProfile": {
			update(&TargetProfileCustomValidator{}, badProfile, badProfile), update(&TargetProfileCustomValidator{}, goodProfile, badProfile),
			update(&TargetProfileCustomValidator{}, badProfile, goodProfile), update(&TargetProfileCustomValidator{}, goodProfile, deletingProfile),
		},
		"TargetSource": {
			update(&TargetSourceCustomValidator{}, badSource, badSource), update(&TargetSourceCustomValidator{}, goodSource, badSource),
			update(&TargetSourceCustomValidator{}, badSource, goodSource), update(&TargetSourceCustomValidator{}, goodSource, deletingSource),
		},
	} {
		for range 20 {
			warnings, err := c.unchanged()
			expect(t, kind+" with an old problem", err, true)
			if len(warnings) == 0 {
				t.Errorf("%s: no warning about the old problem", kind)
			}
		}
		_, err := c.broken()
		expect(t, kind+" broken by the update", err, false)
		warnings, err := c.repaired()
		expect(t, kind+" repaired by the update", err, true)
		if len(warnings) != 0 {
			t.Errorf("%s: warnings after the repair: %v", kind, warnings)
		}
		_, err = c.deleted()
		expect(t, kind+" being deleted", err, true)
	}
}

// Of several problems, only the new one is refused.
func TestOldAndNewProblemInOneUpdate(t *testing.T) {
	old := &operatorv1alpha1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1"},
		Spec:       operatorv1alpha1.ClusterSpec{Image: "gnmic", Replicas: ptr.To(int32(0))},
	}
	obj := old.DeepCopy()
	obj.Spec.Image = ""
	warnings, err := (&ClusterCustomValidator{}).ValidateUpdate(context.Background(), old, obj)
	if err == nil || !strings.Contains(err.Error(), "spec.image") || strings.Contains(err.Error(), "replicas") {
		t.Errorf("error = %v, want one about the image only", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "spec.replicas") {
		t.Errorf("warnings = %v, want one about the replicas", warnings)
	}
	// a different bad value is a new problem
	obj = old.DeepCopy()
	obj.Spec.Replicas = ptr.To(int32(-1))
	_, err = (&ClusterCustomValidator{}).ValidateUpdate(context.Background(), old, obj)
	expect(t, "another bad value", err, false)
}

func TestHistoryRange(t *testing.T) {
	early, late := metav1.NewTime(time.Unix(1000, 0)), metav1.NewTime(time.Unix(2000, 0))
	check := func(start, end metav1.Time) error {
		return validateSubscriptionSpec(&operatorv1alpha1.SubscriptionSpec{
			Paths:   []string{"/"},
			Mode:    "ONCE",
			History: &operatorv1alpha1.SubscriptionHistoryConfig{Start: start, End: end},
		}).ToAggregate()
	}
	expect(t, "start before end", check(early, late), true)
	expect(t, "start equal to end", check(early, early), true)
	expect(t, "only a start", check(early, metav1.Time{}), true)
	expect(t, "only an end", check(metav1.Time{}, early), true)
	expect(t, "start after end", check(late, early), false)
}

// Two listeners of a pod cannot share a port.
func TestTunnelPortClash(t *testing.T) {
	api := &operatorv1alpha1.APIConfig{RestPort: 7891, GNMIPort: 9339}
	for _, c := range []struct {
		what     string
		api      *operatorv1alpha1.APIConfig
		tunnel   int32
		accepted bool
	}{
		{"free port", api, 57401, true},
		{"restPort", api, 7891, false},
		{"gnmiPort", api, 9339, false},
		{"the default REST port, which is not in use", api, 7890, true},
		{"the default REST port, which is in use", nil, 7890, false},
	} {
		err := validateClusterSpec(&operatorv1alpha1.ClusterSpec{
			Image: "gnmic", API: c.api, GRPCTunnel: &operatorv1alpha1.GRPCTunnelConfig{Port: c.tunnel},
		}).ToAggregate()
		expect(t, c.what, err, c.accepted)
	}
}

func TestStreamSubscriptionsMode(t *testing.T) {
	for mode, accepted := range map[string]bool{"": true, "STREAM": true, "STREAM/SAMPLE": true, "ONCE": false, "POLL": false} {
		err := validateSubscriptionSpec(&operatorv1alpha1.SubscriptionSpec{
			Mode: mode, StreamSubscriptions: []string{"child"},
		}).ToAggregate()
		expect(t, "mode "+mode, err, accepted)
	}
}

// The pods and Services are named after the Cluster, which not every valid object name
// allows. Clusters that already have such a name can still be edited.
func TestClusterNames(t *testing.T) {
	tunnel := &operatorv1alpha1.GRPCTunnelConfig{Port: 57401}
	named := func(name string, tunnel *operatorv1alpha1.GRPCTunnelConfig) *operatorv1alpha1.Cluster {
		return &operatorv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       operatorv1alpha1.ClusterSpec{Image: "gnmic", GRPCTunnel: tunnel},
		}
	}
	v := &ClusterCustomValidator{}
	for _, c := range []struct {
		name     string
		tunnel   *operatorv1alpha1.GRPCTunnelConfig
		accepted bool
	}{
		{"dc1-edge", nil, true},
		{"dc1.edge", nil, false},
		{strings.Repeat("a", 46), nil, true},
		{strings.Repeat("a", 47), nil, false},
		{strings.Repeat("a", 45), tunnel, true},
		{strings.Repeat("a", 46), tunnel, false},
	} {
		_, err := v.ValidateCreate(context.Background(), named(c.name, c.tunnel))
		expect(t, c.name, err, c.accepted)
		_, err = v.ValidateUpdate(context.Background(), named(c.name, c.tunnel), named(c.name, c.tunnel))
		expect(t, "updating "+c.name, err, true)
	}
	longest := strings.Repeat("a", 46)
	_, err := v.ValidateUpdate(context.Background(), named(longest, nil), named(longest, tunnel))
	expect(t, "adding a tunnel whose Service name is too long", err, false)
}
