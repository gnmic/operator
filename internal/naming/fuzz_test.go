package naming

import (
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/gnmic/operator/internal/testutil"
)

// The dashes that join the names can also be part of them, so two outputs can end up with
// one Service. It then belongs to whichever was written last, and the other output cannot
// be scraped.
func TestKnownBug_TwoOutputsShareAService(t *testing.T) {
	testutil.KnownBug(t, PrometheusServiceName("c1", "a-b", "c") == PrometheusServiceName("c1", "a", "b-c"), true, false)
	// also across Clusters of one namespace
	testutil.KnownBug(t, PrometheusServiceName("c1", "x-prom-p", "o") == PrometheusServiceName("c1-prom-x", "p", "o"), true, false)
}

// Every combination of names the API server accepts gives a Service and labels it accepts.
// Cutting and hashing a name never makes two different ones equal.
func FuzzNames(f *testing.F) {
	f.Add("c1", "p.1", "out", "c1", "p-1", "out")
	f.Add("a", "b-prom-c", "d", "a", "b", "c-prom-d")
	f.Add("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "p", "o", "a", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.a", "o")
	f.Fuzz(func(t *testing.T, cluster, pipeline, output, cluster2, pipeline2, output2 string) {
		for _, c := range []string{cluster, cluster2} {
			if len(validation.IsDNS1123Label(c)) > 0 || len(c) > 46 {
				t.Skip()
			}
		}
		for _, n := range []string{pipeline, output, pipeline2, output2} {
			if len(validation.IsDNS1123Subdomain(n)) > 0 {
				t.Skip()
			}
		}
		a, b := PrometheusServiceName(cluster, pipeline, output), PrometheusServiceName(cluster2, pipeline2, output2)
		if errs := validation.IsDNS1035Label(a); len(errs) > 0 {
			t.Errorf("Service %q: %v", a, errs)
		}
		if errs := validation.IsValidLabelValue(LabelValue(pipeline)); len(errs) > 0 {
			t.Errorf("label %q: %v", LabelValue(pipeline), errs)
		}
		joined := func(c, p, o string) string { return c + "-prom-" + p + "-" + o } // equal: the known bug above
		if a == b && joined(cluster, pipeline, output) != joined(cluster2, pipeline2, output2) {
			t.Errorf("%s/%s/%s and %s/%s/%s share the Service %s", cluster, pipeline, output, cluster2, pipeline2, output2, a)
		}
	})
}
