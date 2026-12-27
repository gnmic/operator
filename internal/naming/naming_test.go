package naming

import (
	"regexp"
	"strings"
	"testing"

	"k8s.io/utils/ptr"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// #35: the Service name is three user-chosen names joined; Kubernetes caps it
// at 63 characters and a too-long Create fails without pointing at the length.
func TestPrometheusServiceNameFitsTheServiceLimit(t *testing.T) {
	label := regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

	short := PrometheusServiceName("c1", "p1", "o1")
	if short != "gnmic-c1-prom-p1-o1" {
		t.Fatalf("a name that fits must be unchanged, got %q", short)
	}

	long := PrometheusServiceName("telemetry-collectors-production-eu-west", "core-routers-interfaces-counters", "prometheus-remote-write-main")
	if len(long) > maxNameLen {
		t.Fatalf("len(%q) = %d, over %d", long, len(long), maxNameLen)
	}
	if !label.MatchString(long) {
		t.Fatalf("%q is not a DNS-1035 label", long)
	}
	if again := PrometheusServiceName("telemetry-collectors-production-eu-west", "core-routers-interfaces-counters", "prometheus-remote-write-main"); again != long {
		t.Fatalf("not stable: %q then %q", long, again)
	}
	other := PrometheusServiceName("telemetry-collectors-production-eu-west", "core-routers-interfaces-counters", "prometheus-remote-write-other")
	if other == long {
		t.Fatalf("two outputs that only differ past the cut collapsed onto %q", long)
	}

	// A cut that lands on a separator must not leave a trailing "-" before the hash.
	edge := PrometheusServiceName("abcdefghijklmnopqrstuvwxyz0123456789abcdefghij", "a", "b")
	if !label.MatchString(edge) || len(edge) > maxNameLen {
		t.Fatalf("%q (len %d) is not a valid label", edge, len(edge))
	}
}

// Names in use on running clusters. Renaming a Service on upgrade breaks whoever
// scrapes it, so these must never change.
func TestPrometheusServiceNamesInUseAreStable(t *testing.T) {
	for _, tt := range []struct{ cluster, pipeline, output, want string }{
		{"c1", "p1", "o1", "gnmic-c1-prom-p1-o1"},
		{"abcdefghijklmnopqrst", "abcdefghijklmnopqrst", "abcdefghij", "gnmic-abcdefghijklmnopqrst-prom-abcdefghijklmnopqrst-abcdefghij"},
		{"telemetry-collectors-production-eu-west", "core-routers-interfaces-counters", "prometheus-main",
			"gnmic-telemetry-collectors-production-eu-west-prom-cor-8ecb8e97"},
		// valid already, because the dot is past the cut
		{"telemetry-collectors-production-eu-west", "core-routers-interfaces-counters", "prom.main",
			"gnmic-telemetry-collectors-production-eu-west-prom-cor-a91d6522"},
	} {
		if got := PrometheusServiceName(tt.cluster, tt.pipeline, tt.output); got != tt.want {
			t.Errorf("PrometheusServiceName(%q, %q, %q) = %q, want %q", tt.cluster, tt.pipeline, tt.output, got, tt.want)
		}
	}
}

func TestPrometheusServiceNameWithDots(t *testing.T) {
	label := regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	seen := map[string]string{}
	for _, output := range []string{"a.b", "a-b", "a.b.c", "a.b-c", "a.b-c.0123456789012345678901234567890123456789012345678901234567890"} {
		name := PrometheusServiceName("c1", "p1", output)
		if !label.MatchString(name) || len(name) > maxNameLen {
			t.Errorf("%q gives %q, which is not a Service name", output, name)
		}
		if other, taken := seen[name]; taken {
			t.Errorf("%q and %q share the name %q", output, other, name)
		}
		seen[name] = output
	}
}

func TestLabelValue(t *testing.T) {
	if got := LabelValue("metrics.v1"); got != "metrics.v1" {
		t.Errorf("a valid value was changed to %q", got)
	}
	long := strings.Repeat("a", 53) + "." + strings.Repeat("b", 30)
	got := LabelValue(long)
	if !regexp.MustCompile(`^[a-z0-9]([-.a-z0-9]*[a-z0-9])?$`).MatchString(got) || len(got) > maxNameLen {
		t.Errorf("%q is not a label value", got)
	}
	if got == LabelValue(long+"c") {
		t.Error("two names share a label value")
	}
}

// #31: every reader of spec.replicas agrees on what nil means.
func TestDesiredReplicas(t *testing.T) {
	if got := DesiredReplicas(&gnmicv1alpha1.Cluster{}); got != 1 {
		t.Fatalf("nil replicas = %d, want the CRD default 1", got)
	}
	if got := DesiredReplicas(&gnmicv1alpha1.Cluster{Spec: gnmicv1alpha1.ClusterSpec{Replicas: ptr.To[int32](3)}}); got != 3 {
		t.Fatalf("replicas = %d, want 3", got)
	}
}

func TestRestPort(t *testing.T) {
	if got := RestPort(&gnmicv1alpha1.Cluster{}); got != DefaultRestPort {
		t.Fatalf("no API spec: port = %d, want %d", got, DefaultRestPort)
	}
	c := &gnmicv1alpha1.Cluster{Spec: gnmicv1alpha1.ClusterSpec{API: &gnmicv1alpha1.APIConfig{RestPort: 8080}}}
	if got := RestPort(c); got != 8080 {
		t.Fatalf("port = %d, want 8080", got)
	}
}
