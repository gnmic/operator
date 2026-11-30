package controller

import (
	"fmt"
	"sync"

	"github.com/gnmic/operator/internal/gnmic"
	"github.com/gnmic/operator/internal/naming"
)

// NewClusterReconcilerForTest returns a ClusterReconciler with an initialized plan cache.
// It is intended for unit tests of components that read cached plans (e.g. the API server).
func NewClusterReconcilerForTest() *ClusterReconciler {
	return &ClusterReconciler{
		m:     &sync.RWMutex{},
		plans: make(map[string]*gnmic.ApplyPlan),
	}
}

// CachePlan stores an apply plan in the reconciler's in-memory cache.
func (r *ClusterReconciler) CachePlan(namespace, name string, plan *gnmic.ApplyPlan) {
	r.m.Lock()
	defer r.m.Unlock()
	r.plans[namespace+"/"+name] = plan
}

func (r *ClusterReconciler) GetClusterPlan(namespace, name string) (*gnmic.ApplyPlan, error) {
	r.m.RLock()
	defer r.m.RUnlock()

	plan, ok := r.plans[namespace+"/"+name]
	if !ok {
		return nil, fmt.Errorf("plan not found for cluster %s/%s", namespace, name)
	}
	return plan, nil
}

// RedactedClusterPlan is the plan as it may leave the process: a copy, with every
// credential masked. The API server serves this; nothing inside the operator
// should need it.
//
// The copy is taken under the read lock, so the caller never holds a pointer
// into r.plans and a later reconcile publishing a new plan cannot race with a
// marshal already in progress (the shared-pointer hazard GetClusterPlan carries).
func (r *ClusterReconciler) RedactedClusterPlan(namespace, name string) (*gnmic.ApplyPlan, error) {
	r.m.RLock()
	defer r.m.RUnlock()

	plan, ok := r.plans[namespace+"/"+name]
	if !ok {
		return nil, fmt.Errorf("plan not found for cluster %s/%s", namespace, name)
	}
	return plan.Redacted(), nil
}

func (r *ClusterReconciler) cleanupPlan(namespace, name string) {
	r.m.Lock()
	delete(r.plans, namespace+"/"+name)
	r.m.Unlock()
	// Per-pod apply records go with the plan, so a deleted cluster does not
	// leave entries behind, and a cluster recreated under the same name starts
	// from no assumptions about what its pods hold.
	r.Applied.InvalidateCluster(namespace, name)
	// The HTTP client goes with them, closing whatever it still holds open to pods
	// that no longer exist.
	r.clients.Evict(naming.ClusterKey(namespace, name))
}
