package agentidentity

import (
	"crypto/rand"
	"crypto/x509"
	"errors"
	"time"
)

// Automatic renewal (ADR-0028): a machine renews its certificate itself, over its current
// mutual-TLS connection, so no one has to mint a token every month.

// RenewAfter is when a machine certificate is due for renewal: two thirds through its life,
// leaving the last third to retry in.
func RenewAfter(cert *x509.Certificate) time.Time {
	return cert.NotBefore.Add(cert.NotAfter.Sub(cert.NotBefore) / 3 * 2)
}

// RenewableAfter is the earliest the control plane renews a certificate: halfway through its
// life, so a machine can't churn through certificates.
func RenewableAfter(cert *x509.Certificate) time.Time {
	return cert.NotBefore.Add(cert.NotAfter.Sub(cert.NotBefore) / 2)
}

// Leaf is the saved machine certificate.
func (c Credentials) Leaf() (*x509.Certificate, error) {
	leaf, err := x509.ParseCertificate(c.Certificate)
	if err != nil {
		return nil, errors.New("invalid saved agent certificate")
	}
	return leaf, nil
}

// WithRenewalKey returns c with a key for its next certificate, keeping one it already has: a
// renewal whose answer was lost is asked for again with the same key.
func (c Credentials) WithRenewalKey() (Credentials, error) {
	if len(c.Certificate) == 0 {
		return Credentials{}, errors.New("only an enrolled machine renews its certificate")
	}
	if len(c.PendingKey) != 0 {
		return c, nil
	}
	pending, err := Pending(c.ServerURL, c.CASHA256)
	if err != nil {
		return Credentials{}, err
	}
	c.PendingKey = pending.PrivateKey
	return c, nil
}

// RenewalRequest is the request for the pending key's certificate.
func (c Credentials) RenewalRequest() (RenewalRequest, error) {
	next := Credentials{Version: c.Version, PrivateKey: c.PendingKey}
	key, err := next.key()
	if err != nil || len(c.PendingKey) == 0 {
		return RenewalRequest{}, errors.New("no valid key saved for the next certificate")
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return RenewalRequest{}, err
	}
	return RenewalRequest{CSR: csr}, nil
}

// Renewed returns c with the certificate issued for its pending key, once it's checked to be this
// machine's, from the pinned authority, for that key, and valid now.
func (c Credentials) Renewed(resp EnrollmentResponse, now time.Time) (Credentials, error) {
	if resp.MachineID != c.MachineID {
		return Credentials{}, errors.New("renewed certificate belongs to a different machine")
	}
	if Fingerprint(resp.CA) != c.CASHA256 {
		return Credentials{}, errors.New("renewed certificate comes from a different authority")
	}
	next := c
	next.PrivateKey, next.PendingKey, next.Certificate, next.CA = c.PendingKey, nil, resp.Certificate, resp.CA
	if _, err := next.TLS(now); err != nil {
		return Credentials{}, err
	}
	return next, nil
}
