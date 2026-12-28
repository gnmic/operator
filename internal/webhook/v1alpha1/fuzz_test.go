package v1alpha1

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/randfill"

	operatorv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// The values the rules look at, both good and bad. Random strings would hardly ever get
// past the first check.
var fuzzWords = []string{
	"", "a", "p", "c1", "dc1.edge", "STREAM", "STREAM/SAMPLE", "ONCE", "POLL", "JSON", "json", "1.2", "9.9",
	"r1:57400", "r1", ":1", "[::1]:57400", "r1:99999", "HTTP", "Static", "ConfigMap", "Secret", "GET", "POST",
	"http://inv", "ftp://inv", "item.name", "item.(", "Skip", "Fail", "sha256", "md5", "(", "leaf.*", "Issuer",
	"ClusterIssuer", "cert-manager.io", "example.com", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
}

var fuzzNumbers = []int32{-1, 0, 1, 2, 7890, 57400, 65535, 65536}

func specFiller(data []byte) *randfill.Filler {
	pick := func(c randfill.Continue) int32 { return fuzzNumbers[c.Intn(len(fuzzNumbers))] }
	return randfill.NewFromGoFuzz(data).NilChance(0.4).NumElements(0, 3).MaxDepth(12).Funcs(
		func(s *string, c randfill.Continue) {
			if c.Intn(8) == 0 {
				*s = c.String(0)
				return
			}
			*s = fuzzWords[c.Intn(len(fuzzWords))]
		},
		func(n *int32, c randfill.Continue) { *n = pick(c) },
		func(n *int, c randfill.Continue) { *n = int(pick(c)) },
		func(d *metav1.Duration, c randfill.Continue) {
			d.Duration = []time.Duration{-time.Second, 0, time.Millisecond, time.Second, time.Minute}[c.Intn(5)]
		},
		func(at *metav1.Time, c randfill.Continue) {
			if n := c.Intn(4); n > 0 {
				*at = metav1.Unix(int64(1700000000+n), 0)
			}
		},
	)
}

// stored is obj as the API server hands it to the webhook.
func stored[T client.Object](t *testing.T, obj T) T {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Skip(err)
	}
	out := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(T)
	if err := json.Unmarshal(raw, out); err != nil {
		t.Skip(err)
	}
	return out
}

// checkAdmission holds one pair of objects, the second written over the first, against
// what every kind with rules promises.
func checkAdmission[T client.Object](t *testing.T, v admission.Validator[T], validate func(T) field.ErrorList, old, obj T) {
	t.Helper()
	ctx := context.Background()
	old, obj = stored(t, old), stored(t, obj)

	edited := stored(t, old)
	edited.SetLabels(map[string]string{"edited": "true"})
	edited.SetFinalizers(nil)
	warnings, err := v.ValidateUpdate(ctx, old, edited)
	if err != nil {
		t.Errorf("an edit of the metadata is refused: %v", err)
	}
	if problems := validate(old); len(warnings) != len(problems) {
		t.Errorf("%d warnings for %d existing problems: %q, %v", len(warnings), len(problems), warnings, problems)
	}

	warnings, err = v.ValidateUpdate(ctx, old, obj)
	problems := validate(obj)
	if len(problems) == 0 && (err != nil || len(warnings) > 0) {
		t.Errorf("an update to a valid object is refused or warned about: %q, %v", warnings, err)
	}
	if len(problems) > 0 && err == nil && len(warnings) == 0 {
		t.Errorf("an update to an invalid object passes silently: %v", problems)
	}
	if len(validate(old)) == 0 && (err == nil) != (len(problems) == 0) {
		t.Errorf("a valid object can be made invalid: %v, %v", problems, err)
	}

	deleting := stored(t, obj)
	deleting.SetDeletionTimestamp(ptr.To(metav1.Unix(1700000000, 0)))
	if warnings, err := v.ValidateUpdate(ctx, old, deleting); err != nil || len(warnings) > 0 {
		t.Errorf("an object being deleted is checked: %q, %v", warnings, err)
	}
	if _, err := v.ValidateDelete(ctx, obj); err != nil {
		t.Errorf("the delete is refused: %v", err)
	}
}

// fuzzKind fills two specs of one kind from the fuzzer's bytes; with same, the second is
// a copy of the first.
func fuzzKind[T client.Object](t *testing.T, a, b []byte, same bool, v admission.Validator[T], validate func(T) field.ErrorList, fill func(T, *randfill.Filler)) {
	t.Helper()
	first := reflect.New(reflect.TypeFor[T]().Elem()).Interface().(T)
	fill(first, specFiller(a))
	second := first.DeepCopyObject().(T)
	if !same {
		second = reflect.New(reflect.TypeFor[T]().Elem()).Interface().(T)
		fill(second, specFiller(b))
	}
	// a name never changes
	name := "c1"
	if len(a) > 0 {
		name = []string{"c1", "dc1.edge", fuzzWords[len(fuzzWords)-1], fuzzWords[len(fuzzWords)-2]}[int(a[0])%4]
	}
	first.SetName(name)
	second.SetName(name)
	first.SetNamespace("default")
	second.SetNamespace("default")
	checkAdmission(t, v, validate, first, second)
}

// Whatever is stored and whatever is written over it, an existing problem never blocks an
// edit or a deletion, a repair is always accepted, and a new problem never is.
func FuzzAdmission(f *testing.F) {
	for i := range 64 {
		a, b := make([]byte, 160), make([]byte, 160)
		for j := range a {
			a[j], b[j] = byte(i*31+j*17+j*j), byte(i*13+j*29+j*j*3)
		}
		for kind := range byte(6) {
			f.Add(kind, a, b, i%4 == 0)
		}
	}
	f.Fuzz(func(t *testing.T, kind byte, a, b []byte, same bool) {
		switch kind % 6 {
		case 0:
			fuzzKind(t, a, b, same, &ClusterCustomValidator{}, validateCluster,
				func(o *operatorv1alpha1.Cluster, r *randfill.Filler) {
					// not Env and Resources: no rule reads them
					r.Fill(&o.Spec.Image)
					r.Fill(&o.Spec.Replicas)
					r.Fill(&o.Spec.API)
					r.Fill(&o.Spec.ClientTLS)
					r.Fill(&o.Spec.GRPCTunnel)
					r.Fill(&o.Spec.TargetDistribution)
				})
		case 1:
			fuzzKind(t, a, b, same, &PipelineCustomValidator{}, validatePipeline,
				func(o *operatorv1alpha1.Pipeline, r *randfill.Filler) { r.Fill(&o.Spec) })
		case 2:
			fuzzKind(t, a, b, same, &SubscriptionCustomValidator{}, validateSubscription,
				func(o *operatorv1alpha1.Subscription, r *randfill.Filler) { r.Fill(&o.Spec) })
		case 3:
			fuzzKind(t, a, b, same, &TargetProfileCustomValidator{}, validateTargetProfile,
				func(o *operatorv1alpha1.TargetProfile, r *randfill.Filler) { r.Fill(&o.Spec) })
		case 4:
			fuzzKind(t, a, b, same, &TunnelTargetPolicyCustomValidator{}, validateTunnelTargetPolicy,
				func(o *operatorv1alpha1.TunnelTargetPolicy, r *randfill.Filler) { r.Fill(&o.Spec) })
		case 5:
			fuzzKind(t, a, b, same, &TargetSourceCustomValidator{}, validateTargetSource,
				func(o *operatorv1alpha1.TargetSource, r *randfill.Filler) { r.Fill(&o.Spec) })
		}
	})
}

// Any address can be stored, edited and deleted.
func FuzzTargetAddress(f *testing.F) {
	for _, w := range fuzzWords {
		f.Add(w)
	}
	f.Fuzz(func(t *testing.T, address string) {
		target := &operatorv1alpha1.Target{Spec: operatorv1alpha1.TargetSpec{Address: address, Profile: "p"}}
		checkAdmission(t, &TargetCustomValidator{}, validateTarget, target, target.DeepCopy())
	})
}
