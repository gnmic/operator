package gnmic

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	gapi "github.com/openconfig/gnmic/pkg/api/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// unknownKeys lists the keys in value that gNMIc has no field for. gNMIc reads the config
// by its mapstructure names, and after 0.50.0 refuses all of it over one unknown key.
func unknownKeys(typ reflect.Type, value any, at string) []string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	var unknown []string
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			unknown = append(unknown, unknownKeys(typ.Elem(), item, at+"[]")...)
		}
	case map[string]any:
		if typ.Kind() == reflect.Map {
			for key, item := range v {
				unknown = append(unknown, unknownKeys(typ.Elem(), item, at+"."+key)...)
			}
			break
		}
		fields := map[string]reflect.Type{}
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("mapstructure"), ",")
			if name == "retry" {
				name = "retry-timer" // a typo in this version of the library, in no gNMIc release since 0.47.0
			}
			fields[name] = typ.Field(i).Type
		}
		for key, item := range v {
			if field, ok := fields[key]; !ok || key == "" {
				unknown = append(unknown, at+"."+key)
			} else {
				unknown = append(unknown, unknownKeys(field, item, at+"."+key)...)
			}
		}
	}
	return unknown
}

// fill sets every exported field, so that a new one in the API is tested without a change here.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Struct:
		if t, ok := v.Addr().Interface().(*metav1.Time); ok {
			*t = metav1.Now()
			return
		}
		for i := range v.NumField() {
			if v.Field(i).CanSet() {
				fill(v.Field(i))
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		key, item := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(key)
		fill(item)
		v.SetMapIndex(key, item)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint32:
		v.SetUint(1)
	}
}

func TestEveryKeyIsKnownToGNMIc(t *testing.T) {
	var profile gnmicv1alpha1.TargetProfileSpec
	var target gnmicv1alpha1.TargetSpec
	var sub gnmicv1alpha1.SubscriptionSpec
	fill(reflect.ValueOf(&profile).Elem())
	fill(reflect.ValueOf(&target).Elem())
	fill(reflect.ValueOf(&sub).Elem())
	target.Profile = "prof"
	sub.Mode, sub.History = "STREAM/SAMPLE", nil // history is refused anyway
	member := sub
	sub.StreamSubscriptions, member.StreamSubscriptions = []string{"member"}, nil

	data := NewPipelineData()
	data.TargetProfiles["ns/prof"] = profile
	data.Targets["ns/t"] = gnmicv1alpha1.Target{Spec: target}
	data.TunnelTargetPolicies["ns/tp"] = gnmicv1alpha1.TunnelTargetPolicySpec{Profile: "prof"}
	data.Subscriptions["ns/p/group"] = sub
	data.Subscriptions["ns/p/member"] = member
	plan, err := NewPlanBuilder("c1", fuzzCreds{}).WithClientTLS(&ClientTLSPaths{CertFile: "c", KeyFile: "k", CAFile: "a"}).
		AddPipeline("ns/p", data).Build()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Targets, Subscriptions map[string]any
		TunnelTargetMatches    map[string]struct{ Config any } `json:"tunnel-target-matches"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Targets) != 1 || len(sent.Subscriptions) != 2 || len(sent.TunnelTargetMatches) != 1 {
		t.Fatalf("incomplete plan: %s", raw)
	}
	unknown := unknownKeys(reflect.TypeFor[map[string]*gapi.TargetConfig](), sent.Targets, "targets")
	unknown = append(unknown, unknownKeys(reflect.TypeFor[map[string]*gapi.SubscriptionConfig](), sent.Subscriptions, "subscriptions")...)
	for _, match := range sent.TunnelTargetMatches {
		unknown = append(unknown, unknownKeys(reflect.TypeFor[*gapi.TargetConfig](), match.Config, "tunnel")...)
	}
	if len(unknown) > 0 {
		t.Errorf("gNMIc does not know %v", unknown)
	}
}

func TestKeepaliveOnTheWire(t *testing.T) {
	profile := &gnmicv1alpha1.TargetProfileSpec{GRCPKeepAlive: &gnmicv1alpha1.GRPCKeepAliveConfig{
		Time: metav1.Duration{Duration: time.Second}, Timeout: metav1.Duration{Duration: 2}, PermitWithoutStream: true,
	}}
	config := buildTargetConfig(&gnmicv1alpha1.Target{}, profile, nil, nil)
	const want = `"grpc-keepalive":{"time":1000000000,"timeout":2,"permit-without-stream":true}`
	for name, plan := range map[string]ApplyPlan{
		"target": {Targets: map[string]*gapi.TargetConfig{"t": config}},
		"tunnel": {TunnelTargetMatches: map[string]*TunnelTargetMatch{"t": {Type: "x", ID: "y", Config: config}}},
	} {
		raw, err := json.Marshal(plan)
		if err != nil || strings.Count(string(raw), want) != 1 {
			t.Errorf("%s: %s (%v)", name, raw, err)
		}
	}
	raw, _ := json.Marshal(ApplyPlan{Targets: map[string]*gapi.TargetConfig{"none": {Name: "n", Token: ptr.To("x")}, "nil": nil}})
	if string(raw) != `{"targets":{"nil":null,"none":{"name":"n","token":"x"}}}` {
		t.Errorf("without keepalive: %s", raw)
	}
}
