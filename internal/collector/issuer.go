package collector

import (
	"context"
	"fmt"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// IssuerCA fetches the CA certificate from a cert-manager CA Issuer's backing
// Secret, along with a revision that changes with it.
func IssuerCA(ctx context.Context, reader client.Reader, namespace, issuerName string) ([]byte, string, error) {
	issuer := &certmanagerv1.Issuer{}
	if err := reader.Get(ctx, types.NamespacedName{Name: issuerName, Namespace: namespace}, issuer); err != nil {
		return nil, "", fmt.Errorf("failed to get issuer %s: %w", issuerName, err)
	}
	if issuer.Spec.CA == nil || issuer.Spec.CA.SecretName == "" {
		return nil, "", fmt.Errorf("issuer %s is not a CA issuer or has no secret configured", issuerName)
	}

	secretName := issuer.Spec.CA.SecretName
	caSecret := &corev1.Secret{}
	if err := reader.Get(ctx, types.NamespacedName{Name: secretName, Namespace: namespace}, caSecret); err != nil {
		return nil, "", fmt.Errorf("failed to get CA secret %s: %w", secretName, err)
	}
	caCert, ok := caSecret.Data["tls.crt"]
	if !ok {
		return nil, "", fmt.Errorf("CA secret %s does not contain tls.crt", secretName)
	}

	// The Secret's resourceVersion is a change token the informer already tracks,
	// so callers can tell "same CA" from "same issuer" without hashing anything.
	return caCert, caSecret.ResourceVersion, nil
}
