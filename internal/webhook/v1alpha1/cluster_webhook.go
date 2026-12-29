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

package v1alpha1

import (
	"context"
	"fmt"
	"strings"

	certmanager "github.com/cert-manager/cert-manager/pkg/apis/certmanager"
	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	operatorv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/naming"
)

// nolint:unused
// log is for logging in this package.
var clusterlog = logf.Log.WithName("cluster-resource")

// SetupClusterWebhookWithManager registers the webhook for Cluster in the manager.
func SetupClusterWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &operatorv1alpha1.Cluster{}).
		WithValidator(&ClusterCustomValidator{}).
		WithDefaulter(&ClusterCustomDefaulter{}).
		Complete()
}

// TODO(user): EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!

// +kubebuilder:webhook:path=/mutate-operator-gnmic-dev-v1alpha1-cluster,mutating=true,failurePolicy=fail,sideEffects=None,groups=operator.gnmic.dev,resources=clusters,verbs=create;update,versions=v1alpha1,name=mcluster-v1alpha1.kb.io,admissionReviewVersions=v1

// ClusterCustomDefaulter struct is responsible for setting default values on the custom resource of the
// Kind Cluster when those are created or updated.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type ClusterCustomDefaulter struct {
	// TODO(user): Add more fields as needed for defaulting
}

var _ admission.Defaulter[*operatorv1alpha1.Cluster] = &ClusterCustomDefaulter{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the Kind Cluster.
func (d *ClusterCustomDefaulter) Default(_ context.Context, cluster *operatorv1alpha1.Cluster) error {
	clusterlog.Info("Defaulting for Cluster", "name", cluster.GetName())

	// TODO(user): fill in your defaulting logic.

	return nil
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-operator-gnmic-dev-v1alpha1-cluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=operator.gnmic.dev,resources=clusters,verbs=create;update,versions=v1alpha1,name=vcluster-v1alpha1.kb.io,admissionReviewVersions=v1

// ClusterCustomValidator struct is responsible for validating the Cluster resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type ClusterCustomValidator struct{}

var _ admission.Validator[*operatorv1alpha1.Cluster] = &ClusterCustomValidator{}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type Cluster.
func (v *ClusterCustomValidator) ValidateCreate(_ context.Context, cluster *operatorv1alpha1.Cluster) (admission.Warnings, error) {
	clusterlog.Info("Validation for Cluster upon creation", "name", cluster.GetName())

	return unwatchedNamespaceWarning("Cluster", cluster.GetNamespace()), checkCreate("Cluster", cluster, validateCluster)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type Cluster.
func (v *ClusterCustomValidator) ValidateUpdate(_ context.Context, old *operatorv1alpha1.Cluster, cluster *operatorv1alpha1.Cluster) (admission.Warnings, error) {
	clusterlog.Info("Validation for Cluster upon update", "name", cluster.GetName())

	return checkUpdate("Cluster", old, cluster, validateCluster)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type Cluster.
func (v *ClusterCustomValidator) ValidateDelete(_ context.Context, cluster *operatorv1alpha1.Cluster) (admission.Warnings, error) {
	clusterlog.Info("Validation for Cluster upon deletion", "name", cluster.GetName())

	return nil, nil
}

func isValidPort(port int32) bool {
	return port >= 1 && port <= 65535
}

// validateClusterTLS validates a ClusterTLSConfig at the given field path.
func validateClusterTLS(tls *operatorv1alpha1.ClusterTLSConfig, fldPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	if tls == nil {
		return errs
	}
	if tls.IssuerRef == "" {
		errs = append(errs, field.Required(
			fldPath.Child("issuerRef"),
			"issuerRef is required when TLS is enabled",
		))
	}
	return errs
}

// validateAPIIssuer rejects an API TLS issuer the operator cannot read. It fetches the
// issuer's CA secret to verify the pods, and only a cert-manager.io Issuer has one.
func validateAPIIssuer(tls *operatorv1alpha1.ClusterTLSConfig, fldPath *field.Path) field.ErrorList {
	const reason = "api.tls needs a cert-manager.io Issuer, whose CA secret the operator reads to verify the pods"

	var errs field.ErrorList
	if tls == nil {
		return errs
	}

	if tls.IssuerKind != "" && tls.IssuerKind != certmanagerv1.IssuerKind {
		errs = append(errs, field.Invalid(fldPath.Child("issuerKind"), tls.IssuerKind, reason))
	}
	if tls.IssuerGroup != "" && tls.IssuerGroup != certmanager.GroupName {
		errs = append(errs, field.Invalid(fldPath.Child("issuerGroup"), tls.IssuerGroup, reason))
	}

	return errs
}

func validateCluster(cluster *operatorv1alpha1.Cluster) field.ErrorList {
	return append(validateClusterName(cluster), validateClusterSpec(&cluster.Spec)...)
}

// validateClusterName refuses names that no pod or Service can be named after. Existing
// Clusters are not affected: a name never changes, so an update adds no such problem.
func validateClusterName(cluster *operatorv1alpha1.Cluster) field.ErrorList {
	var errs field.ErrorList
	path := field.NewPath("metadata", "name")
	if strings.Contains(cluster.Name, ".") {
		errs = append(errs, field.Invalid(path, cluster.Name,
			"must not contain a dot: the cluster's Services are named after it"))
	}
	if longest := naming.MaxClusterNameLen(cluster); len(cluster.Name) > longest {
		errs = append(errs, field.Invalid(path, cluster.Name, fmt.Sprintf(
			"must be no more than %d characters: the cluster's pods and Services are named after it", longest)))
	}
	return errs
}

// validateClusterSpec validates the ClusterSpec fields.
func validateClusterSpec(spec *operatorv1alpha1.ClusterSpec) field.ErrorList {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	// image is required.
	if spec.Image == "" {
		allErrs = append(allErrs, field.Required(
			specPath.Child("image"),
			"image is required",
		))
	}

	// replicas must be >= 1 when set.
	if spec.Replicas != nil && *spec.Replicas < 1 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("replicas"),
			*spec.Replicas,
			"replicas must be at least 1",
		))
	}

	// validate API config.
	if spec.API != nil {
		apiPath := specPath.Child("api")

		if !isValidPort(spec.API.RestPort) {
			allErrs = append(allErrs, field.Invalid(
				apiPath.Child("restPort"),
				spec.API.RestPort,
				"restPort must be between 1 and 65535",
			))
		}

		if spec.API.GNMIPort != 0 {
			if !isValidPort(spec.API.GNMIPort) {
				allErrs = append(allErrs, field.Invalid(
					apiPath.Child("gnmiPort"),
					spec.API.GNMIPort,
					"gnmiPort must be between 1 and 65535",
				))
			}
			if spec.API.GNMIPort == spec.API.RestPort {
				allErrs = append(allErrs, field.Invalid(
					apiPath.Child("gnmiPort"),
					spec.API.GNMIPort,
					"gnmiPort must not be the same as restPort",
				))
			}
		}

		allErrs = append(allErrs, validateClusterTLS(spec.API.TLS, apiPath.Child("tls"))...)
		allErrs = append(allErrs, validateAPIIssuer(spec.API.TLS, apiPath.Child("tls"))...)
	}

	// validate clientTLS.
	allErrs = append(allErrs, validateClusterTLS(spec.ClientTLS, specPath.Child("clientTLS"))...)

	// validate gRPC tunnel config.
	if spec.GRPCTunnel != nil {
		tunnelPath := specPath.Child("grpcTunnel")

		if !isValidPort(spec.GRPCTunnel.Port) {
			allErrs = append(allErrs, field.Invalid(
				tunnelPath.Child("port"),
				spec.GRPCTunnel.Port,
				"port must be between 1 and 65535",
			))
		}

		// every listener of a pod needs a port of its own
		if spec.GRPCTunnel.Port == naming.RestPort(&operatorv1alpha1.Cluster{Spec: *spec}) {
			allErrs = append(allErrs, field.Invalid(
				tunnelPath.Child("port"),
				spec.GRPCTunnel.Port,
				"port must not be the same as the REST port",
			))
		}
		if spec.API != nil && spec.API.GNMIPort != 0 && spec.GRPCTunnel.Port == spec.API.GNMIPort {
			allErrs = append(allErrs, field.Invalid(
				tunnelPath.Child("port"),
				spec.GRPCTunnel.Port,
				"port must not be the same as gnmiPort",
			))
		}

		allErrs = append(allErrs, validateClusterTLS(spec.GRPCTunnel.TLS, tunnelPath.Child("tls"))...)
	}

	return allErrs
}
