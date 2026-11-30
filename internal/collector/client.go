package collector

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
	"github.com/gnmic/operator/internal/naming"
)

// ForCluster returns the client for reaching a cluster's collector pods,
// building it only when the trust material it captured has changed.
//
// Everything on this path is either an informer read or an in-memory lookup.
// The client certificate is resolved per handshake by TLSMaterial, and the
// controller CA is held by its file watcher, so neither is read here. That
// matters most for Streaming, whose caller asks on every reconnect attempt.
func (c *ClientCache) ForCluster(
	ctx context.Context,
	reader client.Reader,
	material *TLSMaterial,
	cluster *gnmicv1alpha1.Cluster,
	kind Kind,
) (*http.Client, error) {
	if cluster.Spec.API == nil || cluster.Spec.API.TLS == nil {
		// No TLS material to key a cache on, and a nil Transport uses
		// http.DefaultTransport, which already pools connections.
		return &http.Client{Timeout: kind.timeout()}, nil
	}

	var issuerCA []byte
	var issuerRevision string
	if ref := cluster.Spec.API.TLS.IssuerRef; ref != "" {
		var err error
		issuerCA, issuerRevision, err = IssuerCA(ctx, reader, cluster.Namespace, ref)
		if err != nil {
			return nil, fmt.Errorf("failed to get issuer CA: %w", err)
		}
	}
	bundlePEM, bundleRevision := material.CA()

	revision := issuerRevision + "|" + bundleRevision
	return c.Get(naming.ClusterKey(cluster.Namespace, cluster.Name), revision, kind,
		func() (*tls.Config, error) {
			return TLSConfig(material, issuerCA, cluster.Spec.API.TLS, bundlePEM)
		})
}

// TLSConfig assembles the TLS config the operator uses to reach a cluster's
// collector pods. Only called on a cache miss.
func TLSConfig(
	material *TLSMaterial,
	issuerCA []byte,
	clusterTLS *gnmicv1alpha1.ClusterTLSConfig,
	bundlePEM []byte,
) (*tls.Config, error) {
	tlsConfig := &tls.Config{}

	if clusterTLS.IssuerRef != "" {
		// The certificate is fetched at handshake time, so a rotation applies
		// without rebuilding this config.
		if getCert := material.ClientCertificate(); getCert != nil {
			tlsConfig.GetClientCertificate = getCert
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(issuerCA) {
			return nil, fmt.Errorf("issuer %s CA contains no usable certificate", clusterTLS.IssuerRef)
		}
	}

	if clusterTLS.BundleRef != "" {
		if tlsConfig.RootCAs == nil {
			tlsConfig.RootCAs = x509.NewCertPool()
		}
		if !tlsConfig.RootCAs.AppendCertsFromPEM(bundlePEM) {
			return nil, fmt.Errorf("CA bundle %s contains no usable certificate", clusterTLS.BundleRef)
		}
	}

	return tlsConfig, nil
}
