package discovery

import (
	"net"
	"strconv"
	"strings"
	"testing"

	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/discovery/provider"
)

// Whatever an inventory lists, a device becomes a Target the API server accepts, or is
// reported as invalid. One odd device must never fail the write of a whole run.
func FuzzDeviceToTarget(f *testing.F) {
	f.Add("inv", "Leaf 1", "10.0.0.1", int32(0), "default", "rack", "R 42")
	f.Add("inv", "a..b", "::1", int32(57400), "", "example.com/x", "")
	f.Add("inv.x", "---", "r1:99999", int32(-1), "p", "/", "é")
	f.Add("inv", strings.Repeat("a", 300), "[::1]:1", int32(70000), "p", strings.Repeat("k", 80), strings.Repeat("v-", 60))
	f.Add("inv", strings.Repeat("a-", 130), "r1", int32(1), "p", strings.Repeat("a.", 150)+"/k", "\x00")
	f.Fuzz(func(t *testing.T, source, name, address string, port int32, profile, key, value string) {
		if len(validation.IsDNS1123Label(source)) > 0 {
			t.Skip("not a name a TargetSource can have")
		}
		if _, _, err := net.SplitHostPort(address); err != nil && strings.ContainsAny(address, "[]") {
			t.Skip("known: see TestKnownBug_BracketedIPv6WithoutPort")
		}
		ts := &gnmicv1alpha1.TargetSource{ObjectMeta: metav1.ObjectMeta{Name: source, Namespace: "default"}}
		device := provider.Device{Name: name, Address: address, Port: port, Profile: profile, Labels: map[string]string{key: value}}
		// the same device in another place in the list, and one that is always fine
		healthy := provider.Device{Name: "healthy", Address: "10.9.9.9", Profile: "p"}
		res := Build(ts, []provider.Device{device, healthy})
		again := Build(ts, []provider.Device{healthy, device})
		if len(res.Desired)+len(res.Invalid) != 2 {
			t.Fatalf("2 devices, %d Targets and %d invalid", len(res.Desired), len(res.Invalid))
		}
		for i, d := range res.Desired {
			if again.Desired[i].Hash != d.Hash || again.Desired[i].Name != d.Name {
				t.Errorf("the result depends on the order: %+v, %+v", d, again.Desired[i])
			}
			if errs := validation.IsDNS1123Subdomain(d.Name); len(errs) > 0 {
				t.Errorf("name %q: %v", d.Name, errs)
			}
			if errs := metav1validation.ValidateLabels(d.Labels, field.NewPath("labels")); len(errs) > 0 {
				t.Error(errs)
			}
			if errs := apivalidation.ValidateAnnotations(d.Annotations, field.NewPath("annotations")); len(errs) > 0 {
				t.Error(errs)
			}
			host, p, err := net.SplitHostPort(d.Address)
			if err != nil || host == "" {
				t.Errorf("address %q (from %q): %v", d.Address, address, err)
			} else if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				t.Errorf("address %q has a bad port", d.Address)
			}
		}
	})
}
