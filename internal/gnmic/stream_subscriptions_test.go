package gnmic

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

type subs map[string]gnmicv1alpha1.SubscriptionSpec

func groupOf(t *testing.T, s subs) string {
	t.Helper()
	group := s["group"]
	all := subs{}
	for name, spec := range s {
		all["ns/p/"+name] = spec
	}
	config := buildSubscriptionConfig("ns/p/group", &group, nil, all)
	config.Name = ""
	for _, member := range config.StreamSubscriptions {
		member.Name = ""
	}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// gNMIc refuses a member that sets anything that belongs to the whole subscription, and a
// group with paths of its own.
func TestStreamSubscriptionGroup(t *testing.T) {
	everything := gnmicv1alpha1.SubscriptionSpec{
		Paths: []string{"/a"}, Mode: "STREAM/SAMPLE", Encoding: "PROTO", Target: "x", UpdatesOnly: true, Qos: ptr.To[uint32](3), Depth: 2,
		SampleInterval: metav1.Duration{Duration: time.Second}, HeartbeatInterval: metav1.Duration{Duration: time.Minute}, SuppressRedundant: true,
		StreamSubscriptions: []string{"other"},
	}
	child := func(prefix string, paths ...string) gnmicv1alpha1.SubscriptionSpec {
		return gnmicv1alpha1.SubscriptionSpec{Prefix: prefix, Paths: paths}
	}
	for name, tt := range map[string]struct {
		subs subs
		want string
	}{
		"members keep only what is theirs": {
			subs{"group": {Encoding: "JSON", StreamSubscriptions: []string{"child"}}, "child": everything},
			`{"encoding":"JSON","stream-subscriptions":[{"paths":["/a"],"stream-mode":"SAMPLE","sample-interval":1000000000,"heartbeat-interval":60000000000,"suppress-redundant":true}]}`,
		},
		"the group's own paths": {
			subs{"group": {Mode: "STREAM/ON_CHANGE", Prefix: "/x", Paths: []string{"/own"}, StreamSubscriptions: []string{"child"}}, "child": child("", "/a")},
			`{"prefix":"/x","mode":"STREAM","stream-mode":"ON_CHANGE","stream-subscriptions":[{"paths":["/own"],"stream-mode":"ON_CHANGE"},{"paths":["/a"]}]}`,
		},
		"a prefix becomes part of the paths": {
			subs{"group": {StreamSubscriptions: []string{"child"}}, "child": child("oc:/if/", "/state/", "name", "/", "x[a=b:c]/y")},
			`{"stream-subscriptions":[{"paths":["oc:/if/state","oc:/if/name","oc:/if","oc:/if/x[a=b:c]/y"]}]}`,
		},
		"the same prefix": {
			subs{"group": {Prefix: "/if", StreamSubscriptions: []string{"child"}}, "child": child("/if", "/state")},
			`{"prefix":"/if","stream-subscriptions":[{"paths":["/state"]}]}`,
		},
		"another prefix": {
			subs{"group": {Prefix: "/if", StreamSubscriptions: []string{"child", "good"}}, "child": child("/sys", "/state"), "good": child("", "/a")},
			`{"prefix":"/if","stream-subscriptions":[{"paths":["/a"]}]}`,
		},
		"a prefix and a path with an origin": {
			subs{"group": {StreamSubscriptions: []string{"child", "good"}}, "child": child("/sys", "oc:/state"), "good": child("", "/a")},
			`{"stream-subscriptions":[{"paths":["/a"]}]}`,
		},
		"itself, a group and a missing one": {
			subs{"group": {Paths: []string{"/own"}, StreamSubscriptions: []string{"group", "nested", "gone"}}, "nested": {StreamSubscriptions: []string{"group"}}},
			`{"paths":["/own"]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := groupOf(t, tt.subs); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

// What gNMIc cannot use is left out of the plan, and of the targets. If that is all a
// pipeline has, the pipeline is refused: a target without subscriptions gets them all.
func TestUnusableSubscriptionsAreLeftOut(t *testing.T) {
	data := NewPipelineData()
	data.TargetProfiles["ns/prof"] = gnmicv1alpha1.TargetProfileSpec{}
	data.Targets["ns/t"] = gnmicv1alpha1.Target{Spec: gnmicv1alpha1.TargetSpec{Address: "a:1", Profile: "prof"}}
	data.Subscriptions["ns/p/empty"] = gnmicv1alpha1.SubscriptionSpec{StreamSubscriptions: []string{"gone"}}
	data.Subscriptions["ns/p/once"] = gnmicv1alpha1.SubscriptionSpec{Mode: "ONCE", StreamSubscriptions: []string{"good"}}
	data.Subscriptions["ns/p/good"] = gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/a"}}
	if err := ValidatePipeline(data); err != nil {
		t.Fatal(err)
	}
	plan, err := NewPlanBuilder("c1", nil).AddPipeline("ns/p", data).Build()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(plan.Targets["ns/t"].Subscriptions); got != "[ns/p/good]" || len(plan.Subscriptions) != 1 {
		t.Errorf("target has %s, plan has %d subscriptions", got, len(plan.Subscriptions))
	}
	want := `subscription "empty": stream subscription "gone" is not selected by the pipeline; ` +
		`subscription "empty" is left out: nothing to subscribe to; ` +
		`subscription "once" is left out: mode ONCE cannot have stream subscriptions`
	if got := strings.Join(SubscriptionProblems(data), "; "); got != want {
		t.Errorf("problems:\n%s\nwant:\n%s", got, want)
	}

	delete(data.Subscriptions, "ns/p/good")
	if err := ValidatePipeline(data); err == nil || !strings.Contains(err.Error(), "nothing to subscribe to") {
		t.Errorf("a pipeline without a usable subscription passes: %v", err)
	}
}

// gNMIc cannot decode the times in history and refuses the whole config. Without any time
// set there is nothing to send.
func TestHistoryIsRefused(t *testing.T) {
	data := NewPipelineData()
	spec := gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/a"}, History: &gnmicv1alpha1.SubscriptionHistoryConfig{}}
	data.Subscriptions["ns/p/s"] = spec
	if err := ValidatePipeline(data); err != nil {
		t.Errorf("empty history: %v", err)
	}
	if config := buildSubscriptionConfig("ns/p/s", &spec, nil, nil); config.History != nil {
		t.Errorf("empty history is sent: %+v", config.History)
	}
	spec.History.Start = metav1.Now()
	if err := ValidatePipeline(data); err == nil || !strings.Contains(err.Error(), "history") {
		t.Errorf("history passes: %v", err)
	}
}
