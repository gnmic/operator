package v1alpha1

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	operatorv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/testutil"
)

// The check is the wrong way round: it refuses the ranges it should accept.
func TestKnownBug_HistoryRangeIsInverted(t *testing.T) {
	early, late := metav1.NewTime(time.Unix(1000, 0)), metav1.NewTime(time.Unix(2000, 0))
	accepted := func(start, end metav1.Time) bool {
		return validateSubscriptionSpec("s1", &operatorv1alpha1.SubscriptionSpec{
			Paths:   []string{"/"},
			Mode:    "ONCE",
			History: &operatorv1alpha1.SubscriptionHistoryConfig{Start: start, End: end},
		}) == nil
	}
	testutil.KnownBug(t, accepted(early, late), false, true)
	testutil.KnownBug(t, accepted(late, early), true, false)
}

// Two listeners cannot share a port. Only gnmiPort against restPort is checked.
func TestKnownBug_TunnelPortMayClash(t *testing.T) {
	accepted := func(tunnel int32) bool {
		return validateClusterSpec(&operatorv1alpha1.ClusterSpec{
			Image:      "gnmic",
			API:        &operatorv1alpha1.APIConfig{RestPort: 7890, GNMIPort: 9339},
			GRPCTunnel: &operatorv1alpha1.GRPCTunnelConfig{Port: tunnel},
		}) == nil
	}
	if !accepted(57401) {
		t.Fatal("a free port was refused")
	}
	testutil.KnownBug(t, accepted(7890), true, false)
	testutil.KnownBug(t, accepted(9339), true, false)
}

// The documentation gives STREAM as the default mode; with streamSubscriptions the mode
// has to be spelled out.
func TestKnownBug_StreamSubscriptionsNeedAnExplicitMode(t *testing.T) {
	accepted := func(mode string) bool {
		return validateSubscriptionSpec("s1", &operatorv1alpha1.SubscriptionSpec{
			Mode: mode, StreamSubscriptions: []string{"child"},
		}) == nil
	}
	if !accepted("STREAM") {
		t.Fatal("STREAM was refused")
	}
	testutil.KnownBug(t, accepted(""), false, true)
}

// The Services and pods are named after the Cluster, which not every valid object name
// allows: no dots, and at most 46 characters, or the pods are refused because their
// revision label gets too long. The Cluster is accepted and can then never be deployed.
func TestKnownBug_UndeployableClusterNames(t *testing.T) {
	accepted := func(name string) bool {
		_, err := (&ClusterCustomValidator{}).ValidateCreate(context.Background(), &operatorv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       operatorv1alpha1.ClusterSpec{Image: "gnmic"},
		})
		return err == nil
	}
	if !accepted("dc1-edge") || !accepted(strings.Repeat("a", 46)) {
		t.Fatal("a usable name was refused")
	}
	testutil.KnownBug(t, accepted("dc1.edge"), true, false)
	testutil.KnownBug(t, accepted(strings.Repeat("a", 47)), true, false)
}
