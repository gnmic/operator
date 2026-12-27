package gnmic

import (
	"fmt"
	"math/rand"
	"testing"

	gapi "github.com/openconfig/gnmic/pkg/api/types"

	"github.com/gnmic/operator/api/v1alpha1"
)

// asAssignment is what the next pass reads back from the Target statuses.
func asAssignment(res *DistributeResult) map[int]map[string]struct{} {
	out := make(map[int]map[string]struct{})
	for pod, plan := range res.PerPodPlans {
		out[pod] = make(map[string]struct{})
		for name := range plan.Targets {
			out[pod][name] = struct{}{}
		}
	}
	return out
}

// Whatever sequence of target and replica changes a cluster goes through, every target is on
// at most one pod, no pod is over capacity, targets are left out only when all pods are
// full, a pass without changes moves nothing, and a kept target stays put when it can.
func TestDistributionInvariants(t *testing.T) {
	for seed := int64(0); seed < 60; seed++ {
		rng := rand.New(rand.NewSource(seed))
		capacity := 0
		if rng.Intn(2) == 0 {
			capacity = 1 + rng.Intn(12)
		}
		var current map[int]map[string]struct{}
		for step := 0; step < 12; step++ {
			pods := 1 + rng.Intn(6)
			targets := make(map[string]*gapi.TargetConfig)
			for i := 0; i < 40; i++ {
				if rng.Intn(3) > 0 {
					name := fmt.Sprintf("default/t%d", i)
					targets[name] = &gapi.TargetConfig{Name: name}
				}
			}
			// The plan only knows the assignment of the targets it has.
			for _, names := range current {
				for name := range names {
					if targets[name] == nil {
						delete(names, name)
					}
				}
			}
			distribute := func(current map[int]map[string]struct{}) *DistributeResult {
				return DistributeTargets(&ApplyPlan{Targets: targets, CurrentTargetAssignment: current}, pods,
					&v1alpha1.TargetDistributionConfig{PodCapacity: capacity})
			}
			res := distribute(current)

			limit := capacity
			if limit == 0 {
				limit = (len(targets) + pods - 1) / pods
			}
			at := fmt.Sprintf("seed %d step %d (%d targets, %d pods, capacity %d)", seed, step, len(targets), pods, capacity)
			podOf := make(map[string]int)
			full := true
			for pod := 0; pod < pods; pod++ {
				plan := res.PerPodPlans[pod]
				if plan == nil {
					t.Fatalf("%s: pod %d has no plan", at, pod)
				}
				if len(plan.Targets) > limit {
					t.Fatalf("%s: pod %d has %d targets", at, pod, len(plan.Targets))
				}
				full = full && len(plan.Targets) == limit
				for name, config := range plan.Targets {
					if config == nil {
						t.Fatalf("%s: %s has no config", at, name)
					}
					if other, twice := podOf[name]; twice {
						t.Fatalf("%s: %s is on pods %d and %d", at, name, other, pod)
					}
					podOf[name] = pod
				}
			}
			if len(podOf)+len(res.UnassignedTargets) != len(targets) {
				t.Fatalf("%s: %d placed, %d unassigned", at, len(podOf), len(res.UnassignedTargets))
			}
			if len(res.UnassignedTargets) > 0 && !full {
				t.Fatalf("%s: targets are left out while a pod has room", at)
			}
			for pod, names := range current {
				if pod >= pods || len(names) > limit {
					continue
				}
				for name := range names {
					if podOf[name] != pod {
						t.Fatalf("%s: %s left pod %d, which had room for it", at, name, pod)
					}
				}
			}

			current = asAssignment(res)
			again := distribute(current)
			for name, pod := range podOf {
				if again.PerPodPlans[pod].Targets[name] == nil {
					t.Fatalf("%s: %s moved although nothing changed", at, name)
				}
			}
		}
	}
}
