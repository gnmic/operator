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
	"context"
	"fmt"
	"sync"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/collector"
	"github.com/gnmic/operator/internal/gnmic"
)

// ClusterReconciler reconciles a Cluster object
type ClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	m *sync.RWMutex
	// key is namespace/name of the cluster
	// value is the apply plan for the cluster
	plans map[string]*gnmic.ApplyPlan

	// Applied records what each pod was last known to hold, so an unchanged
	// plan is not re-POSTed to every pod on every reconcile. Shared with the
	// TargetState controller, which invalidates a pod's entry when its SSE
	// stream drops or connects. Nil disables the short-circuit.
	Applied *collector.ApplyCache

	// clients keeps one HTTP client per cluster so an apply reuses its
	// connections instead of building a transport per reconcile. Nil builds a
	// fresh client every time.
	clients *collector.ClientCache

	// TLS holds the operator's own certificate and CA, kept current by file
	// watchers so no reconcile has to read them.
	TLS *collector.TLSMaterial

	// Recorder records events on Pipelines; tests may leave it out.
	Recorder record.EventRecorder
}

const (
	clusterFinalizer = "operator.gnmic.dev/cluster-finalizer"

	// readinessBackstopInterval is how often to re-check StatefulSet readiness when it is
	// not yet satisfied. Readiness changes already arrive via the Owns(&appsv1.StatefulSet{})
	// watch, so this only needs to cover a missed event, not to drive the wait.
	readinessBackstopInterval = 20 * time.Second

	// reconcileBackstopInterval bounds how long a Cluster can go un-reconciled
	// when every watch fires as expected. Referenced-resource changes (a
	// Subscription/Output/Target/etc. edit) reach this controller only
	// through the mapping funcs registered via Watches(...); a watch event
	// dropped by the API server or missed by an informer during a relist has
	// nothing else to re-trigger it, and the manager's cache resync period is
	// far too coarse to be a useful safety net on its own. Re-checking on this
	// cadence caps the damage from a dropped event to one interval instead of
	// leaving the cluster's applied config stale indefinitely.
	reconcileBackstopInterval = 20 * time.Second
)

// Condition types for Cluster status
const (
	// ConditionTypeReady indicates the cluster is fully operational
	ConditionTypeReady = "Ready"
	// ConditionTypeCertificatesReady indicates TLS certificates are ready
	ConditionTypeCertificatesReady = "CertificatesReady"
	// ConditionTypeConfigApplied indicates configuration was applied to pods
	ConditionTypeConfigApplied = "ConfigApplied"
	// ConditionTypeCapacityExhausted indicates some targets could not be assigned
	ConditionTypeCapacityExhausted = "CapacityExhausted"
)

// Condition types for Pipeline status
const (
	// PipelineConditionTypeReady indicates the pipeline is active and has resources
	PipelineConditionTypeReady = "Ready"
	// PipelineConditionTypeResourcesResolved indicates all resources were resolved
	PipelineConditionTypeResourcesResolved = "ResourcesResolved"
	// PipelineConditionTypeWarning is there while something about an applied pipeline
	// needs attention. It does not affect Ready.
	PipelineConditionTypeWarning = "Warning"
	// ReasonSubscriptionProblem says that a subscription, or a member of its group, is
	// left out because gNMIc cannot use it.
	ReasonSubscriptionProblem = "SubscriptionProblem"
	// ReasonIncompleteUnsupported says that the next release treats this incomplete
	// pipeline differently.
	ReasonIncompleteUnsupported = "IncompletePipelineUnsupported"

	// ReasonUnresolvedReferences is set on both Pipeline conditions when one or more
	// *Refs entries name a resource that does not exist. The pipeline is left out of
	// the apply plan entirely while this holds.
	ReasonUnresolvedReferences = "UnresolvedReferences"

	// ReasonInvalidConfiguration is set on Ready when a pipeline, or a resource it
	// uses, holds something no configuration can be built from. Like a pipeline with
	// unresolved references, it is left out of the apply plan.
	ReasonInvalidConfiguration = "InvalidConfiguration"
	// ReasonClusterMissingTunnel is set on Ready when a pipeline uses tunnel target
	// policies on a Cluster that has no gRPC tunnel.
	ReasonClusterMissingTunnel = "ClusterMissingTunnel"
)

// Reasons for ConfigApplied=False on a Cluster when a pass ended before anything was
// sent to the collectors. A rejected or failed apply is "ConfigurationFailed" instead.
const (
	// ReasonWaitingForCertificates means cert-manager has not issued a certificate the pods mount.
	ReasonWaitingForCertificates = "WaitingForCertificates"
	// ReasonWaitingForPods means the apply is held until every replica is ready.
	ReasonWaitingForPods = "WaitingForPods"
	// ReasonInvalidPipelines means no pipeline could be applied, and at least one of them
	// for another reason than unresolved references.
	ReasonInvalidPipelines = "InvalidPipelines"
	// ReasonNoSubscriptions means the pipelines select targets but no subscriptions.
	ReasonNoSubscriptions = "NoSubscriptions"
	// ReasonReconcileFailed means an error stopped the pass before the apply.
	ReasonReconcileFailed = "ReconcileFailed"
)

//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=clusters,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=clusters/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=clusters/finalizers,verbs=update
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=pipelines,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=pipelines/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=targets,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=targetprofiles,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=subscriptions,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=outputs,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=inputs,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=processors,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.gnmic.dev,resources=tunneltargetpolicies,verbs=get;list;watch
//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// Secrets are read-only everywhere in this operator (credential and issuer-CA lookups);
// list and watch are required because they are served from the informer cache.
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cert-manager.io,resources=issuers,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// A pass runs in phases, each owned by a method in its own file: lifecycle
// (fetch, finalizer), infrastructure (Services, certificates), the StatefulSet,
// pipeline resolution into an apply plan, the apply itself, and status.
func (r *ClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	cluster, found, err := r.fetchCluster(ctx, req)
	if err != nil || !found {
		return ctrl.Result{}, err
	}
	logger = logger.WithValues("cluster", cluster.Name, "namespace", cluster.Namespace)
	ctx = log.IntoContext(ctx, logger)

	// handle deletion with a finalizer to guarantee statefulset, headless service and Prometheus output services cleanup
	if !cluster.DeletionTimestamp.IsZero() {
		return r.finalizeCluster(ctx, cluster)
	}
	if res, done, err := r.ensureFinalizer(ctx, cluster); done {
		return res, err
	}

	pass := &clusterPass{}
	res, err := r.runPass(ctx, cluster, pass)
	return r.finishPass(ctx, cluster, pass, res, err)
}

// runPass takes a live Cluster through infrastructure, StatefulSet, pipeline
// resolution and apply, recording in pass how far it got. It may return at any point:
// finishPass writes the status from whatever pass holds.
func (r *ClusterReconciler) runPass(ctx context.Context, cluster *gnmicv1alpha1.Cluster, pass *clusterPass) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	pendingCertificates, err := r.reconcileInfrastructure(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	pass.infrastructureChecked = true
	if pendingCertificates != "" {
		logger.Info("waiting for " + pendingCertificates + " certificates to be ready")
		pass.outcome.pendingCertificates = pendingCertificates
		pass.outcome.blocked = &blockedApply{
			reason:  ReasonWaitingForCertificates,
			message: fmt.Sprintf("Waiting for %s certificates to be ready", pendingCertificates),
		}
		return ctrl.Result{RequeueAfter: certificateReadyRequeue}, nil
	}

	statefulSet, err := r.reconcileStatefulSet(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	pass.statefulSet = statefulSet
	logger.Info("reconciled cluster statefulset", "replicas", ptr.Deref(statefulSet.Spec.Replicas, 0), "image", statefulSet.Spec.Template.Spec.Containers[0].Image)

	// Per-pod certificates from an earlier operator are removed only once every
	// pod runs the template that mounts the cluster-wide ones; an old pod still
	// projects the old Secrets. Best effort: a failure here is logged and
	// retried on the next pass, it must not hold up the apply.
	if (certManagerIssued(apiTLS(cluster)) || certManagerIssued(tunnelTLS(cluster))) && statefulSetRolledOut(statefulSet) {
		if err := r.cleanupLegacyPodCertificates(ctx, cluster); err != nil {
			logger.Error(err, "failed to clean up legacy per-pod certificates")
		}
	}

	// resolve the enabled pipelines referencing this cluster into an apply plan
	pipelines, err := r.listPipelinesForCluster(ctx, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	resolved, err := r.resolvePipelines(ctx, cluster, pipelines)
	if err != nil {
		return ctrl.Result{}, err
	}
	pass.pipelineCount = len(pipelines)
	pass.resolved = resolved
	r.CachePlan(cluster.Namespace, cluster.Name, resolved.plan)

	if resolved.targetsWithoutSubscriptions() {
		logger.Info("apply plan has targets but no subscriptions, skipping apply (likely a transient cache read) and requeueing")
		pass.outcome.blocked = &blockedApply{
			reason:  ReasonNoSubscriptions,
			message: "Pipelines select targets but no subscriptions; the collectors keep their current configuration",
		}
		return ctrl.Result{RequeueAfter: transientReadRequeue}, nil
	}
	if resolved.suppressApply() {
		logger.Info("all pipelines skipped, leaving the collectors' current config in place",
			"pipelines", len(pipelines), "skipped", len(resolved.skipped))
	}

	// Prometheus output Services are reconciled even when the apply is withheld,
	// so a deleted Output is garbage collected either way.
	if err := r.reconcilePrometheusServices(ctx, cluster, resolved.data, resolved.skipped, resolved.plan.PrometheusPorts); err != nil {
		logger.Error(err, "failed to reconcile Prometheus output services")
		return ctrl.Result{}, err
	}

	outcome, res, wait, err := r.applyPlan(ctx, cluster, statefulSet, pipelines, resolved)
	pass.outcome = outcome
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait {
		// Without a reason to report, the pass was overtaken by a Pipeline change
		// and runs again at once; its counters are already out of date.
		pass.superseded = outcome.blocked == nil
		return res, nil
	}
	return requeueFor(outcome, len(pipelines)), nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.m = &sync.RWMutex{}
	r.plans = make(map[string]*gnmic.ApplyPlan)
	r.clients = collector.NewClientCache()

	specOrLabelsPredicate := generationOrLabelsChangedPredicate{}
	return ctrl.NewControllerManagedBy(mgr).
		For(&gnmicv1alpha1.Cluster{},
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{},
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Owns(&certmanagerv1.Certificate{}). // Watch owned certificates (status updates trigger reconcile for readiness)
		Watches(
			&gnmicv1alpha1.Pipeline{},
			handler.EnqueueRequestsFromMapFunc(r.findClusterForPipeline),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		Watches(
			&gnmicv1alpha1.Target{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForTarget),
			builder.WithPredicates(specOrLabelsPredicate),
		).
		Watches(
			&gnmicv1alpha1.Subscription{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForSubscription),
			builder.WithPredicates(specOrLabelsPredicate),
		).
		Watches(
			&gnmicv1alpha1.Output{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForOutput),
			builder.WithPredicates(specOrLabelsPredicate),
		).
		Watches(
			&gnmicv1alpha1.Input{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForInput),
			builder.WithPredicates(specOrLabelsPredicate),
		).
		Watches(
			&gnmicv1alpha1.Processor{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForProcessor),
			builder.WithPredicates(specOrLabelsPredicate),
		).
		Watches(
			&gnmicv1alpha1.TargetProfile{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForTargetProfile),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}), // TargetProfile is referenced by name, not labels
		).
		Watches(
			&gnmicv1alpha1.TunnelTargetPolicy{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForTunnelTargetPolicy),
			builder.WithPredicates(specOrLabelsPredicate),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findClustersForSecret),
			builder.WithPredicates(secretDataChangedPredicate{}),
		).
		Complete(r)
}
