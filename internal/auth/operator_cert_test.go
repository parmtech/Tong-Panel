package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// testCA builds a test certificate authority (self-signed CA) plus a
// leaf certificate signed by it for the given hostname, and returns
// the leaf PEM (with and without the CA appended as the intermediate
// chain), the leaf key PEM, and a CertPool trusting the test CA. The
// CA is a TEST CA only — it never leaves the test. It mirrors the
// installer's test helper (same construction), so the two
// implementations are exercised against the same shapes.
func testCA(t *testing.T, hostname string, notAfter time.Time) (leafOnly, fullchain, leafKeyPEM []byte, roots *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Tong Panel CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	fullchainPEM := append(append([]byte{}, leafPEM...), caPEM...)
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})
	roots = x509.NewCertPool()
	roots.AddCert(caCert)
	return leafPEM, fullchainPEM, leafKeyPEM, roots
}

// testSelfSigned builds a self-signed leaf for the hostname (the
// lab shape): valid hostname and dates, but it signed itself, so it
// must fail the publicly-trusted check.
func testSelfSigned(t *testing.T, hostname string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestVerifyOperatorCert(t *testing.T) {
	hostname := "panel.example.com"
	leafOnly, fullchain, leafKey, roots := testCA(t, hostname, time.Now().Add(90*24*time.Hour))

	// Full chain supplied: verifies to the test root, chain recorded.
	prov, err := VerifyOperatorCert(fullchain, leafKey, hostname, roots)
	if err != nil {
		t.Fatalf("valid operator certificate with chain must verify: %v", err)
	}
	if !prov.ChainVerified {
		t.Fatalf("chain must be recorded verified: %+v", prov)
	}
	if prov.Mode != "operator" || prov.Subject != hostname || prov.Fingerprint == "" {
		t.Fatalf("provenance must carry mode/subject/fingerprint: %+v", prov)
	}
	if prov.ExpiresAt.IsZero() {
		t.Fatalf("provenance must carry the expiry: %+v", prov)
	}

	// Leaf only, issuer a root in the pool: verifies directly against
	// the pool (round-28 F3), chain recorded verified with the note.
	prov, err = VerifyOperatorCert(leafOnly, leafKey, hostname, roots)
	if err != nil {
		t.Fatalf("leaf-only operator certificate must verify: %v", err)
	}
	if !prov.ChainVerified {
		t.Fatalf("leaf-only certificate whose issuer is a root in the pool must be recorded verified: %+v", prov)
	}
	if prov.ChainNote == "" {
		t.Fatalf("leaf-only verification must record how the chain was established: %+v", prov)
	}

	// Leaf only from a CA that is NOT in the supplied roots: a
	// private-CA leaf that is merely not-self-signed must fail (F3).
	foreignLeaf, _, foreignLeafKey, _ := testCA(t, hostname, time.Now().Add(90*24*time.Hour))
	if _, err := VerifyOperatorCert(foreignLeaf, foreignLeafKey, hostname, roots); err == nil {
		t.Fatalf("leaf-only certificate from an untrusted CA must fail (F3)")
	}

	// A key that does not match the certificate fails.
	_, _, otherKey, _ := testCA(t, hostname, time.Now().Add(90*24*time.Hour))
	if _, err := VerifyOperatorCert(fullchain, otherKey, hostname, roots); err == nil {
		t.Fatalf("mismatched key must fail")
	}

	// A certificate for another hostname fails.
	if _, err := VerifyOperatorCert(fullchain, leafKey, "other.example.com", roots); err == nil {
		t.Fatalf("certificate for another hostname must fail")
	}

	// An expired certificate fails.
	_, expiredChain, expiredKey, expiredRoots := testCA(t, hostname, time.Now().Add(-time.Hour))
	if _, err := VerifyOperatorCert(expiredChain, expiredKey, hostname, expiredRoots); err == nil {
		t.Fatalf("expired certificate must fail")
	}

	// A self-signed certificate fails the publicly-trusted check.
	selfCert, selfKey := testSelfSigned(t, hostname)
	if _, err := VerifyOperatorCert(selfCert, selfKey, hostname, roots); err == nil {
		t.Fatalf("self-signed certificate must fail")
	}

	// Garbage PEM fails.
	if _, err := VerifyOperatorCert([]byte("not a certificate"), leafKey, hostname, roots); err == nil {
		t.Fatalf("unparseable certificate must fail")
	}
	if _, err := VerifyOperatorCert(fullchain, []byte("not a key"), hostname, roots); err == nil {
		t.Fatalf("unparseable key must fail")
	}
}

func TestDescribeCertificate(t *testing.T) {
	hostname := "panel.example.com"
	leafOnly, _, leafKey, roots := testCA(t, hostname, time.Now().Add(90*24*time.Hour))

	// A CA-signed leaf: the description matches the verified
	// provenance (same fingerprint/subject/expiry), without the
	// trust decision.
	prov, err := DescribeCertificate(leafOnly)
	if err != nil {
		t.Fatalf("describe CA leaf: %v", err)
	}
	verified, err := VerifyOperatorCert(leafOnly, leafKey, hostname, roots)
	if err != nil {
		t.Fatalf("verify CA leaf: %v", err)
	}
	if prov.Fingerprint != verified.Fingerprint || prov.Subject != verified.Subject || !prov.ExpiresAt.Equal(verified.ExpiresAt) {
		t.Fatalf("description %+v must match verified provenance %+v", prov, verified)
	}

	// A self-signed (lab) leaf: describing it must succeed — the
	// description carries no trust decision, so it is the read path
	// for the certificate being replaced.
	selfCert, _ := testSelfSigned(t, hostname)
	self, err := DescribeCertificate(selfCert)
	if err != nil {
		t.Fatalf("describe self-signed leaf: %v", err)
	}
	if self.Fingerprint == "" || self.Subject != hostname {
		t.Fatalf("self-signed description must carry fingerprint/subject: %+v", self)
	}
	if self.Fingerprint == prov.Fingerprint {
		t.Fatalf("different certificates must have different fingerprints")
	}

	// Garbage fails.
	if _, err := DescribeCertificate([]byte("not a certificate")); err == nil {
		t.Fatalf("unparseable certificate must fail to describe")
	}
}

func TestCheckOperatorKeyMode(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.key")
	if err := os.WriteFile(good, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckOperatorKeyMode(good); err != nil {
		t.Fatalf("0600 key must pass: %v", err)
	}
	loose := filepath.Join(dir, "loose.key")
	if err := os.WriteFile(loose, []byte("key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckOperatorKeyMode(loose); err == nil {
		t.Fatalf("0644 key must fail")
	}
	if err := CheckOperatorKeyMode(filepath.Join(dir, "missing.key")); err == nil {
		t.Fatalf("missing key must fail")
	}
}
