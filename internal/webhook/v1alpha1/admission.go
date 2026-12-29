package v1alpha1

import (
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	operatorv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// checkCreate applies the rules of a kind to a new object.
func checkCreate[T client.Object](kind string, obj T, validate func(T) field.ErrorList) error {
	return refuse(kind, obj, validate(obj))
}

// checkUpdate refuses an update only for problems it introduces. What was already wrong
// comes back as a warning: the object may be older than the rule, or have been changed in
// a way that is not checked, such as through the scale subresource, and refusing every
// later write would leave its owner unable to change even a label.
//
// An object being deleted is not checked at all. The operator removes its finalizer with
// an update, and refusing that one would make the object impossible to delete.
func checkUpdate[T client.Object](kind string, old, obj T, validate func(T) field.ErrorList) (admission.Warnings, error) {
	if obj.GetDeletionTimestamp() != nil {
		return nil, nil
	}
	errs := validate(obj)
	if len(errs) == 0 {
		return nil, nil
	}
	known := map[string]bool{}
	for _, err := range validate(old) {
		known[err.Error()] = true
	}
	var warnings admission.Warnings
	var added field.ErrorList
	for _, err := range errs {
		if known[err.Error()] {
			warnings = append(warnings, "existing problem: "+err.Error())
		} else {
			added = append(added, err)
		}
	}
	return warnings, refuse(kind, obj, added)
}

func refuse(kind string, obj client.Object, errs field.ErrorList) error {
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(schema.GroupKind{Group: operatorv1alpha1.GroupVersion.Group, Kind: kind}, obj.GetName(), errs)
}
