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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/naming"
)

// clusterOwner is the Cluster a child must be controlled by before cleanup may
// delete it. UID is empty when the Cluster object is already gone; the owner
// reference's name, kind, and API version are the check in that case.
type clusterOwner struct {
	namespace string
	name      string
	uid       types.UID
}

func clusterOwnerOf(cluster *gnmicv1alpha1.Cluster) clusterOwner {
	return clusterOwner{namespace: cluster.Namespace, name: cluster.Name, uid: cluster.UID}
}

// owns reports whether obj's controller is this Cluster. Garbage collection
// removes owned children after the Cluster itself is gone; this is the check
// for the explicit delete that runs before that, and for a reconcile that
// arrives after the Cluster has already disappeared.
func (o clusterOwner) owns(obj client.Object) bool {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || ref.Name != o.name || ref.Kind != "Cluster" || ref.APIVersion != gnmicv1alpha1.GroupVersion.String() {
		return false
	}
	return o.uid == "" || ref.UID == o.uid
}

// deleteOwned deletes obj when this Cluster controls it. The UID precondition
// leaves a same-named object recreated between the read and the delete.
func (r *ClusterReconciler) deleteOwned(ctx context.Context, obj client.Object, owner clusterOwner) error {
	if !owner.owns(obj) {
		return nil
	}
	uid := obj.GetUID()
	if uid == "" {
		return fmt.Errorf("refusing to delete %s/%s without a UID", obj.GetNamespace(), obj.GetName())
	}
	log.FromContext(ctx).Info("deleting owned cluster child", "name", obj.GetName(), "namespace", obj.GetNamespace())
	err := r.Delete(ctx, obj, client.Preconditions{UID: &uid})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// deleteOwnedByName fetches name and deletes it only when this Cluster controls it.
func (r *ClusterReconciler) deleteOwnedByName(ctx context.Context, obj client.Object, key types.NamespacedName, owner clusterOwner) error {
	if err := r.Get(ctx, key, obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	return r.deleteOwned(ctx, obj, owner)
}

func (r *ClusterReconciler) ensureStatefulSetAbsent(ctx context.Context, nn types.NamespacedName, owner clusterOwner) error {
	return r.deleteOwnedByName(ctx, &appsv1.StatefulSet{}, nn, owner)
}

func (r *ClusterReconciler) ensureServiceAbsent(ctx context.Context, nn types.NamespacedName, owner clusterOwner) error {
	return r.deleteOwnedByName(ctx, &corev1.Service{}, nn, owner)
}

// fetchCluster loads the Cluster named by req. When it is already gone, children
// whose controller is that Cluster are removed here, since no finalizer will run
// for it. A same-named object with no such owner is left alone. found is false
// whenever the caller should stop, error or not.
func (r *ClusterReconciler) fetchCluster(ctx context.Context, req ctrl.Request) (*gnmicv1alpha1.Cluster, bool, error) {
	var cluster gnmicv1alpha1.Cluster
	if err := r.Get(ctx, req.NamespacedName, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.cleanupClusterResources(ctx, req.Namespace, req.Name, nil); err != nil {
				return nil, false, err
			}
			r.cleanupPlan(req.Namespace, req.Name)
		}
		return nil, false, client.IgnoreNotFound(err)
	}
	return &cluster, true, nil
}

// finalizeCluster handles a Cluster carrying a deletion timestamp: remove everything
// the operator created for it, then drop the finalizer so the API server can delete it.
func (r *ClusterReconciler) finalizeCluster(ctx context.Context, cluster *gnmicv1alpha1.Cluster) (ctrl.Result, error) {
	r.cleanupPlan(cluster.Namespace, cluster.Name)
	if !controllerutil.ContainsFinalizer(cluster, clusterFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.cleanupClusterResources(ctx, cluster.Namespace, cluster.Name, cluster); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(cluster, clusterFinalizer)
	if err := r.Update(ctx, cluster); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// ensureFinalizer adds the cluster finalizer when it is missing. done is true when the
// object was written and the caller must return: reconciles trigger on generation
// change, so the next pass has to run against the updated object.
func (r *ClusterReconciler) ensureFinalizer(ctx context.Context, cluster *gnmicv1alpha1.Cluster) (ctrl.Result, bool, error) {
	if controllerutil.ContainsFinalizer(cluster, clusterFinalizer) {
		return ctrl.Result{}, false, nil
	}
	controllerutil.AddFinalizer(cluster, clusterFinalizer)
	if err := r.Update(ctx, cluster); err != nil {
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{Requeue: true}, true, nil
}

// cleanupClusterResources deletes the StatefulSet, headless Service and Prometheus
// output Services controlled by the named cluster. When the Cluster object is still
// available its TLS certificates, controller CA copy and tunnel Service go too; on the
// not-found path there is no spec to consult, so those are skipped. Every delete
// requires that controller owner, so a same-named object this Cluster does not own
// is left in place for garbage collection to ignore as well.
func (r *ClusterReconciler) cleanupClusterResources(ctx context.Context, namespace, name string, cluster *gnmicv1alpha1.Cluster) error {
	owner := clusterOwner{namespace: namespace, name: name}
	if cluster != nil {
		owner.uid = cluster.UID
	}
	nn := types.NamespacedName{Name: naming.StatefulSetName(name), Namespace: namespace}
	if err := r.ensureStatefulSetAbsent(ctx, nn, owner); err != nil {
		return err
	}
	if err := r.ensureServiceAbsent(ctx, nn, owner); err != nil {
		return err
	}
	if err := r.cleanupPrometheusServices(ctx, owner); err != nil {
		return err
	}
	if cluster == nil {
		return nil
	}
	// certificates are only owned by the operator when cert-manager issues them;
	// with the CSI driver there is nothing of ours to remove.
	if certManagerIssued(apiTLS(cluster)) {
		if err := r.cleanupCertificates(ctx, cluster); err != nil {
			return err
		}
	}
	if tls := apiTLS(cluster); tls != nil && tls.IssuerRef != "" {
		if err := r.cleanupControllerCA(ctx, cluster); err != nil {
			return err
		}
	}
	if certManagerIssued(tunnelTLS(cluster)) {
		if err := r.cleanupTunnelCertificates(ctx, cluster); err != nil {
			return err
		}
	}
	if certManagerIssued(cluster.Spec.ClientTLS) {
		if err := r.cleanupClientTLSCertificates(ctx, cluster); err != nil {
			return err
		}
	}
	if cluster.Spec.GRPCTunnel != nil {
		if err := r.cleanupTunnelService(ctx, cluster); err != nil {
			return err
		}
	}
	return nil
}
