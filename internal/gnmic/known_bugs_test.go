package gnmic

import (
	"testing"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/testutil"
)

// gNMIc refuses a subscription whose stream-subscriptions have a mode or an encoding of
// their own ("'mode' attribute cannot be set"), and then collects nothing for it. The
// operator copies both from the child. It takes a child without either to work.
func TestKnownBug_StreamSubscriptionChildren(t *testing.T) {
	child := gnmicv1alpha1.SubscriptionSpec{Paths: []string{"/"}, Mode: "STREAM/SAMPLE", Encoding: "JSON"}
	config := buildSubscriptionConfig("ns/p/group",
		&gnmicv1alpha1.SubscriptionSpec{Mode: "STREAM", StreamSubscriptions: []string{"child"}},
		nil, map[string]gnmicv1alpha1.SubscriptionSpec{"ns/p/child": child})
	got := config.StreamSubscriptions[0]
	if got.StreamMode != "SAMPLE" {
		t.Fatalf("stream mode = %q, want SAMPLE", got.StreamMode)
	}
	testutil.KnownBug(t, got.Mode, "STREAM", "")
	testutil.KnownBug(t, got.Encoding != nil, true, false)
}
