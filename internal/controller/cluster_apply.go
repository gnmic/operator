/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gapi "github.com/openconfig/gnmic/pkg/api/types"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/collector"
	"github.com/gnmic/operator/internal/gnmic"
)

// applyConfigToPods sends the apply plan to all gNMIc pods with distributed targets.
// Returns the number of targets that could not be assigned due to capacity limits.
func (r *ClusterReconciler) applyConfigToPods(ctx context.Context, cluster *gnmicv1alpha1.Cluster, plan *gnmic.ApplyPlan, numPods int) (int32, error) {
	logger := log.FromContext(ctx)

	// create an HTTP client to send the apply plan to the gNMIc pods
	httpClient, err := r.clients.ForCluster(ctx, r.Client, r.TLS, cluster, collector.Pooled)
	if err != nil {
		return 0, fmt.Errorf("failed to create HTTP client: %w", err)
	}
	distResult := gnmic.DistributeTargets(plan, numPods, cluster.Spec.TargetDistribution)

	podURL := func(podIndex int) string {
		return collector.PodBaseURL(cluster, podIndex) + collector.ApplyPath
	}

	// Work out which pods actually need the plan before sending anything. With
	// the two-phase apply every reconcile otherwise costs 2 x numPods full
	// config POSTs, each carrying the shared subscriptions/outputs/processors
	// maps, and all of it is waste when nothing moved.
	//
	// Skipping the shrink pass for an unchanged pod is safe: a target moving
	// from one pod to another changes the desired set of both, so a pod whose
	// desired set is unchanged is holding no mover for anyone else to wait on.
	bodies := make(map[int][]byte, numPods)
	hashes := make(map[int]string, numPods)
	changed := make(map[int]bool, numPods)
	anyChanged := false
	for podIndex := 0; podIndex < numPods; podIndex++ {
		podPlan, ok := distResult.PerPodPlans[podIndex]
		if !ok {
			continue
		}
		body, err := json.Marshal(podPlan)
		if err != nil {
			return 0, fmt.Errorf("failed to marshal apply plan for pod %d: %w", podIndex, err)
		}
		hash := collector.Fingerprint(body)
		bodies[podIndex] = body
		hashes[podIndex] = hash
		if !r.Applied.Unchanged(collector.PodKey(cluster.Namespace, cluster.Name, podIndex), hash) {
			changed[podIndex] = true
			anyChanged = true
		}
	}
	if !anyChanged {
		return int32(len(distResult.UnassignedTargets)), nil
	}

	// Two-phase apply avoids double-collection when a target moves between pods.
	// A single ordered pass can start the new owner before the old owner has
	// dropped the target (e.g. moving from pod 2 to pod 0). Phase 1 shrinks
	// each pod to the intersection of its previous and next assignment so
	// movers are stopped everywhere; phase 2 installs the full new sets.
	// Pods that are about to disappear on scale-down are drained explicitly.
	if len(plan.CurrentTargetAssignment) > 0 {
		template, ok := distResult.PerPodPlans[0]
		if !ok {
			for _, p := range distResult.PerPodPlans {
				template = p
				break
			}
		}
		for podIndex := range plan.CurrentTargetAssignment {
			if podIndex < numPods {
				continue
			}
			if template == nil {
				break
			}
			drain := shrinkPodPlan(template, nil)
			url := podURL(podIndex)
			logger.Info("draining gNMIc pod before scale-down", "url", url)
			if err := r.sendApplyRequest(ctx, url, drain, httpClient); err != nil {
				// The pod may already be gone; do not fail the reconcile for that.
				logger.Info("drain of scaled-down pod failed (continuing)", "pod", podIndex, "error", err)
			}
		}
		for podIndex := 0; podIndex < numPods; podIndex++ {
			podPlan, ok := distResult.PerPodPlans[podIndex]
			if !ok || !changed[podIndex] {
				continue
			}
			shrink := shrinkPodPlan(podPlan, plan.CurrentTargetAssignment[podIndex])
			url := podURL(podIndex)
			logger.Info("shrinking gNMIc pod targets before reassignment", "url", url, "targets", len(shrink.Targets))
			if err := r.sendApplyRequest(ctx, url, shrink, httpClient); err != nil {
				return 0, fmt.Errorf("failed to shrink config on pod %d: %w", podIndex, err)
			}
		}
		// gNMIc's config/apply returns before Subscribe streams are fully torn
		// down. Give movers a beat to drop on the old owner before phase 2
		// starts them on the new one; otherwise a scale transition briefly
		// double-collects.
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(time.Second):
		}
	}

	for podIndex := 0; podIndex < numPods; podIndex++ {
		podPlan, ok := distResult.PerPodPlans[podIndex]
		if !ok || !changed[podIndex] {
			continue
		}
		url := podURL(podIndex)
		logger.Info("sending config to gNMIc pod", "url", url)
		if err := r.sendApplyBody(ctx, url, bodies[podIndex], httpClient); err != nil {
			return 0, fmt.Errorf("failed to apply config to pod %d: %w", podIndex, err)
		}
		// Recorded only after the POST succeeds. Recording the attempt would
		// make a failed apply look applied until the plan changes again.
		r.Applied.Record(collector.PodKey(cluster.Namespace, cluster.Name, podIndex), hashes[podIndex])
		logger.Info("config applied to pod", "pod", podIndex, "targets", len(podPlan.Targets))
	}

	unassigned := int32(len(distResult.UnassignedTargets))
	if unassigned > 0 {
		logger.Info("targets unassigned due to capacity limits", "count", unassigned)
	}

	return unassigned, nil
}

// shrinkPodPlan returns a copy of podPlan whose Targets are the intersection of
// the desired set and the pod's previously assigned targets. A nil previous set
// yields an empty target map — used to drain a pod.
func shrinkPodPlan(podPlan *gnmic.ApplyPlan, previous map[string]struct{}) *gnmic.ApplyPlan {
	out := &gnmic.ApplyPlan{
		Targets:             make(map[string]*gapi.TargetConfig, len(previous)),
		Subscriptions:       podPlan.Subscriptions,
		Outputs:             podPlan.Outputs,
		Inputs:              podPlan.Inputs,
		Processors:          podPlan.Processors,
		TunnelTargetMatches: podPlan.TunnelTargetMatches,
	}
	if previous == nil {
		return out
	}
	for name, cfg := range podPlan.Targets {
		if _, ok := previous[name]; ok {
			out.Targets[name] = cfg
		}
	}
	return out
}

// sendApplyRequest sends an apply plan to a single gNMIc pod.
func (r *ClusterReconciler) sendApplyRequest(ctx context.Context, url string, plan *gnmic.ApplyPlan, httpClient *http.Client) error {
	jsonData, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("failed to marshal apply plan: %w", err)
	}
	return r.sendApplyBody(ctx, url, jsonData, httpClient)
}

// sendApplyBody POSTs an already-marshalled plan. The install pass marshals up
// front to fingerprint the payload, so re-marshalling here would double the
// cost of the thing this change exists to reduce.
func (r *ClusterReconciler) sendApplyBody(ctx context.Context, url string, jsonData []byte, httpClient *http.Client) error {
	logger := log.FromContext(ctx)

	logger.Info("sending config to gNMIc pod", "url", url, "payloadSize", len(jsonData))

	// create the request
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	// send the request
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	// check response status
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// TODO: stream read the body to avoid loading it all into memory
		rspErr := fmt.Errorf("gNMIc pod returned non-success status: %d", resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response body: %w", err)
		}
		logger.Error(rspErr, "", "body", string(body))
		return rspErr
	}

	return nil
}

// applyOutcome records what the apply phase did, for the status and requeue decisions.
type applyOutcome struct {
	// applied is true when the plan reached every pod.
	applied bool
	// err is the apply failure, when there was one.
	err error
	// unassignedTargets is how many targets found no pod with capacity.
	unassignedTargets int32
	// suppressed is true when nothing was sent because every pipeline was skipped;
	// the pods keep the configuration they already hold.
	suppressed bool
	// skippedPipelines is the number of pipelines left out of the plan, and
	// invalidPipelines how many of those for more than unresolved references.
	skippedPipelines int
	invalidPipelines int
	// numPods is how many pods the plan was distributed over.
	numPods int
	// blocked is set when the pass ended before the apply, and says why.
	blocked *blockedApply
	// pendingCertificates names the certificates the pass is waiting for, if any.
	pendingCertificates string
}

// blockedApply is why a pass never got to send the plan, as reported on ConfigApplied.
type blockedApply struct {
	reason  string
	message string
}

// applyPlan pushes the plan to the collector pods once they are all ready. wait is
// true when the apply has to be postponed, with the result to return: pods still
// rolling out (outcome.blocked is set), or Pipeline membership changed while the plan
// was being built (it is not).
func (r *ClusterReconciler) applyPlan(ctx context.Context, cluster *gnmicv1alpha1.Cluster, statefulSet *appsv1.StatefulSet, pipelines []gnmicv1alpha1.Pipeline, resolved *resolvedPipelines) (applyOutcome, ctrl.Result, bool, error) {
	logger := log.FromContext(ctx)
	outcome := applyOutcome{
		suppressed:       resolved.suppressApply(),
		skippedPipelines: len(resolved.skipped),
		invalidPipelines: resolved.invalid,
	}

	// only apply new config when all desired replicas are ready
	desiredReplicas := ptr.Deref(statefulSet.Spec.Replicas, 0)
	if statefulSet.Status.ReadyReplicas < desiredReplicas {
		logger.Info("waiting for gNMIc pods to be ready before applying config",
			"readyReplicas", statefulSet.Status.ReadyReplicas, "desiredReplicas", desiredReplicas)
		// The StatefulSet is watched via Owns() with no predicate, so ReadyReplicas
		// transitions already wake this controller. This requeue is only a backstop for a
		// missed event; at 1s it re-ran the entire plan build once per second for the whole
		// duration of a rollout.
		outcome.blocked = &blockedApply{
			reason:  ReasonWaitingForPods,
			message: fmt.Sprintf("Waiting for pods to be ready: %d of %d", statefulSet.Status.ReadyReplicas, desiredReplicas),
		}
		return outcome, ctrl.Result{RequeueAfter: readinessBackstopInterval}, true, nil
	}
	// A reconcile queued while Pipelines were empty can run after a newer
	// reconcile already applied a non-empty plan. Re-list immediately before
	// apply and bail out if membership moved under us.
	if fresh, err := r.listPipelinesForCluster(ctx, cluster); err != nil {
		return outcome, ctrl.Result{}, true, err
	} else if !pipelineSetEqual(pipelines, fresh) {
		logger.Info("pipelines changed during reconcile, requeueing before apply")
		return outcome, ctrl.Result{Requeue: true}, true, nil
	}

	// distribute to desired replicas only, this makes redistribution fast in case of scaling down.
	outcome.numPods = int(desiredReplicas)
	if outcome.suppressed {
		return outcome, ctrl.Result{}, false, nil
	}
	unassigned, err := r.applyConfigToPods(ctx, cluster, resolved.plan, outcome.numPods)
	if err != nil {
		logger.Error(err, "failed to apply config to gNMIc pods")
		outcome.err = err
		return outcome, ctrl.Result{}, false, nil
	}
	outcome.applied = true
	outcome.unassignedTargets = unassigned
	logger.Info("successfully applied config to gNMIc cluster", "pods", outcome.numPods)
	return outcome, ctrl.Result{}, false, nil
}
