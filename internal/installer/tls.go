package installer

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"time"
)

// GenerateSelfSignedCert creates a temporary self-signed certificate for
// the panel's own hostname (design §4.5 fallback). It applies ONLY to the
// panel's hostname certificate, never to tenant certificates: tenant
// certificates are issued only via ACME (in tests, only via the staging
// CA, per the P2 acceptance plan S5). The installer never self-signs a
// tenant certificate, and a panel that could not obtain ACME for its own
// hostname still refuses to issue tenant certificates until ACME succeeds.
//
// The certificate is clearly temporary: 90-day validity, flagged in the
// panel and in the install report as temporary, with ACME retry as a
// post-install task. It must never be presented as production TLS.
//
// ACME issuance is NOT implemented here: the branch has ACME preflight
// checks (internal/sites, internal/api) but no issuance client. That is a
// build-phase dependency, recorded in the install report.
func GenerateSelfSignedCert(hostname string, validDays int) (certPEM, keyPEM []byte, err error) {
	if hostname == "" {
		return nil, nil, fmt.Errorf("panel hostname is required for the TLS certificate")
	}
	if validDays <= 0 {
		validDays = 90
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate TLS key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, fmt.Errorf("generate certificate serial: %w", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(time.Duration(validDays) * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("create self-signed certificate: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("encode TLS key: %w", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// TLSCertProvenance is the recorded origin of the panel certificate
// (TP2 round 21, Comment A): what the panel serves, where it came from,
// and whether its chain was verified. It is written to the install
// journal (stage5-tls detail) and the install report, so the operator
// and `tongctl setup` can see — and setup can write into panel.conf —
// exactly the certificate Stage 5 verified.
type TLSCertProvenance struct {
	// Mode is "operator" (operator-provided, publicly-trusted) or
	// "lab-self-signed" (explicit --lab opt-in, never production).
	Mode string
	// CertPath/KeyPath are the filesystem paths of the certificate and
	// key the panel serves (the operator's paths, or the installer's
	// TLS files in lab mode).
	CertPath string
	KeyPath  string
	// Fingerprint is the SHA-256 of the leaf certificate's DER encoding.
	Fingerprint string
	// Subject is the leaf's CommonName; Issuer is its issuer's
	// CommonName; ExpiresAt is the leaf's NotAfter.
	Subject   string
	Issuer    string
	ExpiresAt time.Time
	// ChainVerified is true when the leaf verified to a trusted root
	// for the panel hostname — either via the intermediate chain
	// supplied in the PEM file, or directly against the system root
	// pool when only the leaf was supplied (its issuer is a root in
	// the pool; TP2 round 28, Comment B — F3 tightening). ChainNote
	// records which path was taken. A private-CA leaf whose issuer is
	// not in the pool does not verify and fails Stage 5.
	ChainVerified bool
	ChainNote     string
}

// String renders the provenance as one journal/report line.
func (p TLSCertProvenance) String() string {
	chain := "chain not verified"
	if p.ChainVerified {
		chain = "chain verified to a trusted root"
	} else if p.ChainNote != "" {
		chain = p.ChainNote
	}
	return fmt.Sprintf("%s certificate: sha256 %s, subject %q, issuer %q, expires %s, cert %s, key %s; %s",
		p.Mode, p.Fingerprint, p.Subject, p.Issuer, p.ExpiresAt.Format(time.RFC3339), p.CertPath, p.KeyPath, chain)
}

// VerifyOperatorCert verifies an operator-provided panel certificate +
// key, fail-closed (TP2 round 21, Comment A, F1). Every failure is a
// Stage 5 failure; no failure is downgraded to a warning and there is no
// fallback to a self-signed certificate on this path. The checks, in
// order:
//
//  1. the certificate and key parse, and the key matches the
//     certificate (tls.X509KeyPair);
//  2. the certificate is valid for the panel hostname (SANs, with the
//     CommonName fallback Go applies when no SANs exist);
//  3. the certificate is not expired (and not yet valid);
//  4. the certificate is not self-signed (its signature does not verify
//     against its own public key);
//  5. the leaf verifies against the system root pool for the panel
//     hostname (ServerAuth), whether or not intermediates are supplied
//     (TP2 round 28, Comment B — F3 tightening): when the PEM file
//     contains intermediates, the chain verifies to a trusted root
//     (roots: the system pool when roots is nil, so tests can pass a
//     test pool); when only the leaf is supplied, the leaf alone must
//     verify against the pool — its issuer must be a root in the pool,
//     otherwise Stage 5 fails closed. A private-CA leaf that is merely
//     not-self-signed no longer passes as "publicly-trusted".
//
// The key file's mode (0600) is a file property, not a PEM property, so
// it is checked separately by CheckOperatorKeyMode before this is
// called.
func VerifyOperatorCert(certPEM, keyPEM []byte, hostname string, roots *x509.CertPool) (TLSCertProvenance, error) {
	var prov TLSCertProvenance
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return prov, fmt.Errorf("operator certificate + key do not parse or do not match: %w", err)
	}
	// Parse the leaf (the first certificate in the PEM file) and any
	// intermediates that follow it.
	var leaf *x509.Certificate
	var intermediates []*x509.Certificate
	for rest := certPEM; len(rest) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return prov, fmt.Errorf("operator certificate could not be parsed: %w", err)
		}
		if leaf == nil {
			leaf = cert
		} else {
			intermediates = append(intermediates, cert)
		}
	}
	if leaf == nil {
		return prov, fmt.Errorf("operator certificate file contains no certificate")
	}
	if err := leaf.VerifyHostname(hostname); err != nil {
		return prov, fmt.Errorf("operator certificate is not valid for panel hostname %q: %w", hostname, err)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) {
		return prov, fmt.Errorf("operator certificate is not yet valid (NotBefore %s)", leaf.NotBefore.Format(time.RFC3339))
	}
	if now.After(leaf.NotAfter) {
		return prov, fmt.Errorf("operator certificate expired at %s", leaf.NotAfter.Format(time.RFC3339))
	}
	if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err == nil {
		// The signature verifies against the certificate's OWN public
		// key: it signed itself, so it is self-signed — not
		// publicly-trusted. (CheckSignatureFrom cannot be used here:
		// it also requires the parent to be a CA, and a self-signed
		// server certificate is usually not one.)
		return prov, fmt.Errorf("operator certificate is self-signed — a production panel certificate must be publicly-trusted (use --lab for a lab-only self-signed install)")
	}
	fp := sha256.Sum256(leaf.Raw)
	prov = TLSCertProvenance{
		Mode:        "operator",
		Fingerprint: hex.EncodeToString(fp[:]),
		Subject:     leaf.Subject.CommonName,
		Issuer:      leaf.Issuer.CommonName,
		ExpiresAt:   leaf.NotAfter,
	}
	// The leaf must verify against the system root pool, whether or
	// not intermediates are supplied (TP2 round 28, Comment B — F3
	// tightening). The roots are loaded once here: the system pool
	// when roots is nil (production), a test pool when the caller
	// passes one.
	if roots == nil {
		var err error
		roots, err = x509.SystemCertPool()
		if err != nil {
			return prov, fmt.Errorf("system trust store unreadable: %w", err)
		}
	}
	if len(intermediates) == 0 {
		// No intermediates supplied: the leaf alone must verify
		// against the pool — its issuer must be a root in the pool.
		// A private-CA leaf (its issuer not in the root store) fails
		// here, which is the mistake the old not-self-signed-only
		// check missed.
		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:       roots,
			DNSName:     hostname,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			CurrentTime: now,
		}); err != nil {
			return prov, fmt.Errorf("operator certificate does not verify against the system root pool (its issuer is not a publicly-trusted root — supply the full chain or use a CA whose root is in the system pool): %w", err)
		}
		prov.ChainVerified = true
		prov.ChainNote = "leaf verifies directly against the system root pool (no intermediates supplied; the issuer is a root in the pool)"
		return prov, nil
	}
	pool := x509.NewCertPool()
	for _, ic := range intermediates {
		pool.AddCert(ic)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: pool,
		DNSName:       hostname,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		CurrentTime:   now,
	}); err != nil {
		return prov, fmt.Errorf("operator certificate chain does not verify to a trusted root: %w", err)
	}
	prov.ChainVerified = true
	return prov, nil
}

// CheckOperatorKeyMode verifies the operator-provided private key file
// has mode exactly 0600 (TP2 round 21, Comment A). The key is
// operator-held, outside the DB and outside backups (round 19); the
// installer never copies it and never relaxes its mode. A more
// permissive key fails Stage 5.
func CheckOperatorKeyMode(keyPath string) error {
	fi, err := os.Stat(keyPath)
	if err != nil {
		return fmt.Errorf("operator TLS key unreadable: %w", err)
	}
	if fi.Mode().Perm() != SecretFileMode {
		return fmt.Errorf("operator TLS key %s has mode %o, want 0600", keyPath, fi.Mode().Perm())
	}
	return nil
}

// WriteTLSFiles writes the panel certificate and private key under root
// (0600 key, 0644 cert, directory 0700). Keys are generated on the host,
// never shipped in the release (design §4.5).
func WriteTLSFiles(root string, certPEM, keyPEM []byte) (certPath, keyPath string, err error) {
	dir := join(root, TLSDir)
	if err := os.MkdirAll(dir, InstallerDirMode); err != nil {
		return "", "", fmt.Errorf("create TLS directory: %w", err)
	}
	certPath = join(root, TLSCertFile)
	keyPath = join(root, TLSKeyFile)
	if err := WriteFileStaged(certPath, certPEM, 0o644, nil); err != nil {
		return "", "", err
	}
	if err := WriteFileStaged(keyPath, keyPEM, SecretFileMode, nil); err != nil {
		return "", "", err
	}
	return certPath, keyPath, nil
}
