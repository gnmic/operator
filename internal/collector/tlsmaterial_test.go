package collector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	gnmicv1alpha1 "github.com/gnmic/operator/api/v1alpha1"
)

// ---------------------------------------------------------------- TLS material

// The CA revision must change with the bytes and only with the bytes, so an
// unchanged file never invalidates a cached client.
func TestTLSMaterialCARevisionTracksContent(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &TLSMaterial{caPath: caPath}

	m.reloadCA(context.Background())
	pem, rev1 := m.CA()
	if string(pem) != "first" || rev1 == "" {
		t.Fatalf("pem=%q rev=%q", pem, rev1)
	}

	// Re-reading identical content must not move the revision.
	m.reloadCA(context.Background())
	if _, rev := m.CA(); rev != rev1 {
		t.Errorf("unchanged CA changed the revision: %q -> %q", rev1, rev)
	}

	if err := os.WriteFile(caPath, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.reloadCA(context.Background())
	pem, rev2 := m.CA()
	if string(pem) != "second" {
		t.Errorf("pem = %q, want the new content", pem)
	}
	if rev2 == rev1 {
		t.Error("a changed CA kept the same revision; clients would never rebuild")
	}
}

// An operator with no TLS material must not fail: nil accessors all the way down.
func TestTLSMaterialAbsentIsUsable(t *testing.T) {
	m := &TLSMaterial{caPath: filepath.Join(t.TempDir(), "missing.crt")}
	m.reloadCA(context.Background())
	if pem, rev := m.CA(); pem != nil || rev == "" {
		t.Errorf("absent CA: pem=%v rev=%q (a revision is still expected)", pem, rev)
	}
	if m.ClientCertificate() != nil {
		t.Error("no keypair was configured, so there should be no callback")
	}

	var nilMaterial *TLSMaterial
	if pem, rev := nilMaterial.CA(); pem != nil || rev != "" {
		t.Errorf("nil material returned %v/%q", pem, rev)
	}
	if nilMaterial.ClientCertificate() != nil {
		t.Error("nil material returned a certificate callback")
	}
}

// The watcher runs for the lifetime of the process, on every replica.
func TestTLSMaterialIsNotLeaderElected(t *testing.T) {
	m := &TLSMaterial{}
	if m.NeedLeaderElection() {
		t.Error("a standby replica still needs its own material current")
	}
}

// Start must return when its context is cancelled rather than blocking shutdown.
func TestTLSMaterialStartStops(t *testing.T) {
	m := &TLSMaterial{caPath: filepath.Join(t.TempDir(), "ca.crt")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Start(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after its context was cancelled")
	}
}

// writeKeypair writes a self-signed cert/key pair and returns their paths.
func writeKeypair(t *testing.T, dir, cn string) (certPath, keyPath string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// The client certificate must be resolved per handshake, not captured into the
// tls.Config. That is what lets a rotation apply without rebuilding any client, and
// it is the whole reason the reconcile path no longer reads the files.
func TestClientCertificateIsResolvedPerHandshake(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeKeypair(t, dir, "first")
	t.Setenv("GNMIC_TLS_CERT", certPath)
	t.Setenv("GNMIC_TLS_KEY", keyPath)
	t.Setenv("GNMIC_TLS_CA", filepath.Join(dir, "ca.crt"))

	m := NewTLSMaterial()
	getCert := m.ClientCertificate()
	if getCert == nil {
		t.Fatal("no certificate callback despite a keypair on disk")
	}

	cfg, err := TLSConfig(m, testCAPEM(t), &gnmicv1alpha1.ClusterTLSConfig{IssuerRef: testIssuer}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GetClientCertificate == nil {
		t.Error("tls.Config captured no per-handshake callback")
	}
	if len(cfg.Certificates) != 0 {
		t.Error("certificate was captured by value; a rotation would need a rebuild")
	}

	before, err := getCert(nil)
	if err != nil || before == nil {
		t.Fatalf("cert=%v err=%v", before, err)
	}

	// Rotate on disk. The same callback, and so the same tls.Config and the same
	// client, must now serve the new certificate.
	writeKeypair(t, dir, "second")
	if err := m.certWatcher.ReadCertificate(); err != nil {
		t.Fatal(err)
	}
	after, err := getCert(nil)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before.Certificate[0], after.Certificate[0]) {
		t.Fatal("the callback still serves the old certificate after a rotation")
	}
}

func testCAPEM(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	certPath, _ := writeKeypair(t, dir, "ca")
	b, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
