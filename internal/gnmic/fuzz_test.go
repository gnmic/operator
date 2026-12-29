package gnmic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gapi "github.com/openconfig/gnmic/pkg/api/types"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

var fuzzConfigs = []string{
	``, `null`, `{}`, `{"listen": ":9804"}`, `{"listen": ""}`, `{"listen": ":0"}`, `{"listen": "x"}`, `{"listen": 9804}`,
	`{"listen": ":10812"}`, `{"listen": "[::1]:9805"}`, `{"type": "file"}`, `{"path": null}`, `{"tls": {"a": [1, {"b": null}]}}`,
	`{"event-processors": ["x"], "outputs": "y"}`, `[]`, `"text"`, `{`, `1e400`, `{"n": 1e999}`,
}

type fuzzCreds struct{}

func (fuzzCreds) FetchCredentials(namespace, ref string) (*Credentials, error) {
	return &Credentials{Username: ref, Password: "secret-" + ref, Token: "secret-token"}, nil
}

// randomPipelines makes pipelines the way the Cluster controller does: everything a
// pipeline refers to exists, keys follow the same scheme, and resources are shared.
func randomPipelines(rng *rand.Rand, config string) map[string]*PipelineData {
	configFor := func() apiextensionsv1.JSON {
		if rng.Intn(4) == 0 {
			return apiextensionsv1.JSON{Raw: []byte(config)}
		}
		return apiextensionsv1.JSON{Raw: []byte(fuzzConfigs[rng.Intn(len(fuzzConfigs))])}
	}
	some := func(n int) []int { return rng.Perm(n)[:rng.Intn(n+1)] }
	outputTypes := []string{"prometheus", "file", "kafka", "nats", "prometheus_write", "influxdb", ""}

	pipelines := map[string]*PipelineData{}
	for p := range 1 + rng.Intn(4) {
		name := fmt.Sprintf("default/p%d", p)
		data := NewPipelineData()
		for i := range 3 {
			data.TargetProfiles[fmt.Sprintf("default/profile%d", i)] = gnmicv1alpha1.TargetProfileSpec{
				Encoding: "JSON", CredentialsRef: []string{"", "creds"}[i%2],
			}
		}
		for _, i := range some(8) {
			target := gnmicv1alpha1.Target{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("t%d", i), Namespace: "default"}}
			target.Spec = gnmicv1alpha1.TargetSpec{Address: "r:57400", Profile: fmt.Sprintf("profile%d", i%3)}
			target.Status.ClusterStates = map[string]gnmicv1alpha1.ClusterTargetState{
				"c1": {Pod: []string{"", "gnmic-c1-0", "gnmic-c1-7", "x", "gnmic-c1--1", "gnmic-c1-99999999999999999999"}[i%6]},
			}
			data.Targets["default/"+target.Name] = target
		}
		for _, i := range some(4) {
			var children []string
			for _, c := range some(4) {
				children = append(children, fmt.Sprintf("s%d", c)) // also itself, and ones that are not selected
			}
			data.Subscriptions[fmt.Sprintf("%s/s%d", name, i)] = gnmicv1alpha1.SubscriptionSpec{
				Paths:    [][]string{{"/"}, {"/a", "oc:/b"}, nil}[rng.Intn(3)],
				Prefix:   []string{"", "", "/p", "oc:/q"}[rng.Intn(4)],
				Mode:     []string{"", "STREAM", "STREAM/SAMPLE", "ONCE"}[rng.Intn(4)],
				Encoding: []string{"", "JSON"}[rng.Intn(2)], UpdatesOnly: rng.Intn(2) == 0,
				StreamSubscriptions: children,
			}
		}
		for _, i := range some(4) {
			data.Outputs[fmt.Sprintf("%s/o%d", name, i)] = gnmicv1alpha1.OutputSpec{
				Type: outputTypes[rng.Intn(len(outputTypes))], Config: configFor(),
			}
			data.ResolvedOutputAddresses[fmt.Sprintf("%s/o%d", name, i)] = []string{"a:1", "b:2"}
		}
		for _, i := range some(2) {
			data.Inputs[fmt.Sprintf("%s/i%d", name, i)] = gnmicv1alpha1.InputSpec{Type: "nats", Config: configFor()}
		}
		for _, i := range some(3) {
			nn := fmt.Sprintf("%s/proc%d", name, i)
			data.OutputProcessors[nn] = gnmicv1alpha1.ProcessorSpec{Type: "event-drop", Config: configFor()}
			data.OutputProcessorOrder = append(data.OutputProcessorOrder, nn)
		}
		for _, i := range some(2) {
			data.TunnelTargetPolicies[fmt.Sprintf("default/tp%d", i)] = gnmicv1alpha1.TunnelTargetPolicySpec{Profile: "profile1"}
		}
		pipelines[name] = data
	}
	return pipelines
}

// gnmicRefuses follows ValidateSubscriptionConfig in gNMIc's pkg/utils.
func gnmicRefuses(sub *gapi.SubscriptionConfig) error {
	children := sub.StreamSubscriptions
	switch {
	case sub.Prefix == "" && len(sub.Paths) == 0 && len(children) == 0:
		return errors.New("missing path(s)")
	case len(sub.Paths) > 0 && len(children) > 0:
		return errors.New("paths and stream-subscriptions")
	case len(children) > 0 && sub.Mode != "" && sub.Mode != "STREAM":
		return errors.New("stream-subscriptions and mode")
	}
	for i, c := range children {
		if c == nil || len(c.Paths) == 0 || c.Mode != "" || c.Prefix != "" || c.Target != "" || c.SetTarget || c.Encoding != nil ||
			c.History != nil || c.Models != nil || c.UpdatesOnly || c.StreamSubscriptions != nil || c.Qos != nil {
			return fmt.Errorf("member %d: %+v", i, c)
		}
	}
	return nil
}

// A pipeline that passes ValidatePipeline cannot stop the plan of the cluster, whatever
// is in the free-form configs. The plan refers only to things it contains, gives no port
// away twice, comes out the same every time and shows no secret once redacted.
func FuzzPlan(f *testing.F) {
	for i, config := range fuzzConfigs {
		for seed := range int64(20) {
			f.Add(int64(i)*100+seed, config, uint8(seed))
		}
	}
	f.Fuzz(func(t *testing.T, seed int64, config string, pods uint8) {
		rng := rand.New(rand.NewSource(seed))
		pipelines := randomPipelines(rng, config)
		for name, data := range pipelines {
			first := ValidatePipeline(data)
			if again := ValidatePipeline(data); fmt.Sprint(first) != fmt.Sprint(again) {
				t.Fatalf("the reason changes from one pass to the next:\n%v\n%v", first, again)
			}
			if first != nil {
				delete(pipelines, name)
			}
		}
		build := func() *ApplyPlan {
			b := NewPlanBuilder("c1", fuzzCreds{})
			for name, data := range pipelines {
				b.AddPipeline(name, data)
			}
			plan, err := b.Build()
			if err != nil {
				t.Fatalf("validated pipelines do not build: %v", err)
			}
			return plan
		}
		marshal := func(v any) []byte {
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("the plan cannot be sent: %v", err)
			}
			return raw
		}
		plan := build()
		if a, b := marshal(plan), marshal(build()); !bytes.Equal(a, b) {
			t.Fatalf("the same pipelines give two plans:\n%s\n%s", a, b)
		}

		for name, target := range plan.Targets {
			for pipeline, data := range pipelines {
				_, selected := data.Targets[name]
				if selected && len(data.Subscriptions) > 0 && len(target.Subscriptions) == 0 {
					t.Errorf("target %s of %s lost its subscriptions", name, pipeline)
				}
			}
			for _, sub := range target.Subscriptions {
				if plan.Subscriptions[sub] == nil {
					t.Errorf("target %s has the unknown subscription %s", name, sub)
				}
			}
		}
		for name, sub := range plan.Subscriptions {
			for _, output := range sub.Outputs {
				if plan.Outputs[output] == nil {
					t.Errorf("subscription %s has the unknown output %s", name, output)
				}
			}
			if err := gnmicRefuses(sub); err != nil {
				t.Errorf("subscription %s: %v", name, err)
			}
		}
		handedOut := map[int32]string{}
		for name, port := range plan.PrometheusPorts {
			if port < 1 || port > 65535 {
				t.Errorf("output %s listens on port %d", name, port)
			}
			got, err := prometheusListenPort(plan.Outputs[name])
			if err != nil || got != port {
				t.Errorf("output %s listens on %d (%v), its Service sends to %d", name, got, err, port)
			}
			// two outputs may ask for the same port, but the operator never makes a clash
			if other, taken := handedOut[port]; taken && (!pinsPort(pipelines, name) || !pinsPort(pipelines, other)) {
				t.Errorf("outputs %s and %s both got port %d", name, other, port)
			}
			handedOut[port] = name
		}
		if raw := marshal(plan.Redacted()); bytes.Contains(raw, []byte(`"secret-`)) {
			t.Errorf("the redacted plan shows a secret: %s", raw)
		}

		res := DistributeTargets(plan, int(pods%5), nil)
		placed := 0
		for pod, podPlan := range res.PerPodPlans {
			for name, target := range podPlan.Targets {
				if target == nil {
					t.Errorf("pod %d gets %s without a configuration", pod, name)
				}
				placed++
			}
			marshal(podPlan)
		}
		if placed != len(plan.Targets) || len(res.UnassignedTargets) != 0 {
			t.Errorf("%d of %d targets placed, %v left out", placed, len(plan.Targets), res.UnassignedTargets)
		}
	})
}

func pinsPort(pipelines map[string]*PipelineData, output string) bool {
	for _, data := range pipelines {
		if spec, ok := data.Outputs[output]; ok {
			config, _ := decodeConfig(spec.Config.Raw)
			port, _ := prometheusListenPort(config)
			return port != 0
		}
	}
	return false
}

func FuzzParseListenPort(f *testing.F) {
	for _, s := range []string{"", ":9804", "0.0.0.0:9804", "[::1]:9804", "::1", ":", ":-1", ":+5", ":65536", " :1 ", ":99999999999"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, listen string) {
		if port, err := ParseListenPort(listen); port < 0 || port > 65535 || (err != nil && port != 0) {
			t.Errorf("ParseListenPort(%q) = %d, %v", listen, port, err)
		}
	})
}

type cannedResponse []byte

func (c cannedResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(c)), Request: req}, nil
}

// A pod can send anything, and be cut off anywhere: the readers neither panic nor hang,
// and garbage before an event does not hide the event.
func FuzzCollectorResponses(f *testing.F) {
	const event = "event: update\ndata: {\"store\":\"state\",\"kind\":\"targets\",\"name\":\"default/t1\",\"object\":{\"state\":\"running\"}}\n\n"
	for _, s := range []string{"", "\n", event, event[:40], ":keepalive\n\n", "data\n\n", "data: null\n\n", "data: []\n\n", "event\ndata:{}\n",
		`[{"name":"default/t1","state":null}]`, `[null]`, `{}`, `[{"name":"x","state":{"subscriptions":{"a":null}}}]`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		ctx := context.Background()
		events := make(chan SSEEvent, len(body)+2)
		stream := append(append([]byte{}, body...), "\n\n"+event...)
		err := StreamTargetState(ctx, &http.Client{Transport: cannedResponse(stream)}, "http://pod", events)
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		close(events)
		var last SSEEvent
		for e := range events {
			last = e
			_, _ = ParseTargetStateObject(e.Data.Object)
		}
		if last.Data.Name != "default/t1" || last.EventType != "update" {
			t.Errorf("the event after the garbage is lost: %+v", last)
		}
		_, _ = PollTargetState(ctx, &http.Client{Transport: cannedResponse(body)}, "http://pod")
	})
}
