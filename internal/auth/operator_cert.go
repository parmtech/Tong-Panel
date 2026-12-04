// Operator-certificate verification — the five Stage 5 checks
// (TP2 round 21, Comment A), as `tongctl setup` applies them to
// certificate paths the operator supplies directly (the
// --panel-tls-cert / --panel-tls-key flags). The installer applies
// the same five checks at Stage 5 (internal/installer/tls.go,
// VerifyOperatorCert); this copy mirrors that implementation
// check-for-check, including the round-28 Comment B (F3) tightening
// (the leaf must verify against the system root pool whether or not
// intermediates are supplied — a private-CA leaf no longer passes
// as "publicly-trusted"). The two copies must stay in sync: if
// Stage 5's checks change, this copy changes with them (the
// installer is the reference; the rule set is decided, the code is
// duplicated because the packages cannot share it — internal/auth
// is the panel's package, internal/installer is the installer's).
//
// The journal path does NOT go through this verification: a
// stage5-tls journal record is Stage 5's own verified record, and
// setup writes its paths as recorded (see cmd/tongctl/stage5_tls.go).
// Only flag-supplied (different) paths are verified here, fresh, at
// setup time.
package auth

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"time"
)

// OperatorCertProvenance is the recorded origin of an
// operator-provided panel certificate: what the panel serves, where
// it came from, and whether its chain was verified. It mirrors the
// installer's TLSCertProvenance (same fields, same String format),
// so a provenance line from either side reads the same.
type OperatorCertProvenance struct {
	// Mode is "operator" (operator-provided, publicly-trusted).
	Mode string
	// CertPath/KeyPath are the filesystem paths of the certificate
	// and key. VerifyOperatorCert leaves them empty — the caller
	// fills them from the paths it verified.
	CertPath string
	KeyPath  string
	// Fingerprint is the SHA-256 of the leaf certificate's DER encoding.
	Fingerprint string
	// Subject is the leaf's CommonName; Issuer is its issuer's
	// CommonName; ExpiresAt is the leaf's NotAfter.
	Subject   string
	Issuer    string
	ExpiresAt time.Time
	// ChainVerified is true when the leaf verifies to a trusted root
	// for the panel hostname (directly against the root pool when
	// no intermediates are supplied, or through the supplied chain).
	ChainVerified bool
	ChainNote     string
}

// String renders the provenance as one journal/report line, in the
// installer's format.
func (p OperatorCertProvenance) String() string {
	chain := "chain not supplied — trust established as not-self-signed only"
	if p.ChainVerified {
		chain = "chain verified to a trusted root"
	} else if p.ChainNote != "" {
		chain = p.ChainNote
	}
	return fmt.Sprintf("%s certificate: sha256 %s, subject %q, issuer %q, expires %s, cert %s, key %s; %s",
		p.Mode, p.Fingerprint, p.Subject, p.Issuer, p.ExpiresAt.Format(time.RFC3339), p.CertPath, p.KeyPath, chain)
}

// parseLeafCertificate parses the first certificate in a PEM file
// and returns it with any intermediates that follow. It does no trust
// check — VerifyOperatorCert and DescribeCertificate apply their own
// rules on top of the parsed leaf.
func parseLeafCertificate(certPEM []byte) (leaf *x509.Certificate, intermediates []*x509.Certificate, err error) {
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
			return nil, nil, fmt.Errorf("operator certificate could not be parsed: %w", err)
		}
		if leaf == nil {
			leaf = cert
		} else {
			intermediates = append(intermediates, cert)
		}
	}
	if leaf == nil {
		return nil, nil, fmt.Errorf("operator certificate file contains no certificate")
	}
	return leaf, intermediates, nil
}

// DescribeCertificate reads a leaf certificate's identity (SHA-256
// fingerprint of the DER encoding, subject + issuer CommonNames,
// expiry) without any trust check — it describes a certificate that
// is already installed (for example the one being replaced), including
// a lab self-signed certificate the five checks would refuse. It never
// decides whether the certificate is acceptable; the caller decides
// that. Mode/CertPath/KeyPath are left empty for the caller to fill.
func DescribeCertificate(certPEM []byte) (OperatorCertProvenance, error) {
	leaf, _, err := parseLeafCertificate(certPEM)
	if err != nil {
		return OperatorCertProvenance{}, err
	}
	fp := sha256.Sum256(leaf.Raw)
	return OperatorCertProvenance{
		Fingerprint: hex.EncodeToString(fp[:]),
		Subject:     leaf.Subject.CommonName,
		Issuer:      leaf.Issuer.CommonName,
		ExpiresAt:   leaf.NotAfter,
	}, nil
}

// VerifyOperatorCert verifies an operator-provided panel certificate
// + key, fail-closed (TP2 round 21, Comment A + round 28, Comment B
// F3). Every failure is a refusal; no failure is downgraded to a
// warning and there is no fallback to a self-signed certificate on
// this path. The checks, in order:
//
//  1. the certificate and key parse, and the key matches the
//     certificate (tls.X509KeyPair);
//  2. the certificate is valid for the panel hostname (SANs, with the
//     CommonName fallback Go applies when no SANs exist);
//  3. the certificate is not expired (and not yet valid);
//  4. the certificate is not self-signed (its signature does not verify
//     against its own public key);
//  5. the leaf verifies against the system root pool for the panel
//     hostname (ServerAuth) — through the supplied intermediates
//     when the PEM contains them, directly against the pool when it
//     does not (round-28 F3: a private-CA leaf whose issuer is not
//     in the root store fails, even with no intermediates supplied).
//     roots is the system pool when nil, so tests can pass a test pool.
//
// The key file's mode (0600) is a file property, not a PEM property,
// so it is checked separately by CheckOperatorKeyMode before this is
// called.
func VerifyOperatorCert(certPEM, keyPEM []byte, hostname string, roots *x509.CertPool) (OperatorCertProvenance, error) {
	var prov OperatorCertProvenance
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return prov, fmt.Errorf("operator certificate + key do not parse or do not match: %w", err)
	}
	// Parse the leaf (the first certificate in the PEM file) and any
	// intermediates that follow it.
	leaf, intermediates, err := parseLeafCertificate(certPEM)
	if err != nil {
		return prov, err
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
	prov = OperatorCertProvenance{
		Mode:        "operator",
		Fingerprint: hex.EncodeToString(fp[:]),
		Subject:     leaf.Subject.CommonName,
		Issuer:      leaf.Issuer.CommonName,
		ExpiresAt:   leaf.NotAfter,
	}
	// The leaf must verify against the root pool, whether or not
	// intermediates are supplied (TP2 round 28, Comment B — F3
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

// CheckOperatorKeyMode verifies an operator-provided private key file
// has mode exactly 0600 (TP2 round 21, Comment A). The key is
// operator-held, outside the DB and outside backups (round 19); the
// setup command never copies it and never relaxes its mode. A more
// permissive key fails setup.
func CheckOperatorKeyMode(keyPath string) error {
	fi, err := os.Stat(keyPath)
	if err != nil {
		return fmt.Errorf("operator TLS key unreadable: %w", err)
	}
	if fi.Mode().Perm() != 0o600 {
		return fmt.Errorf("operator TLS key %s has mode %o, want 0600", keyPath, fi.Mode().Perm())
	}
	return nil
}
