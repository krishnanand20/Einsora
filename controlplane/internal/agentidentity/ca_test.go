package agentidentity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestIssuanceBindsOnlyRegisteredIdentity(t *testing.T) {
	now := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	ca, err := New(now)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "administrator"}, DNSNames: []string{"another.example"}, URIs: []*url.URL{IdentityURI(uuid.New())}}, key)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	der, err := ca.Issue(id, csr, now)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := MachineID(cert); err != nil || got != id || cert.Subject.CommonName != "" || len(cert.DNSNames) != 0 || cert.IsCA {
		t.Fatal("certificate copied CSR policy")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.certificate)
	if _, err = cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
		t.Fatal("machine certificate authenticated a server")
	}
	certDER, keyDER, err := ca.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Parse(certDER, keyDER, now)
	if err != nil || Fingerprint(loaded.Certificate()) != Fingerprint(certDER) {
		t.Fatal("authority round trip failed")
	}
	if _, err = Parse(certDER, keyDER, now.AddDate(11, 0, 0)); err == nil {
		t.Fatal("loaded expired authority")
	}
	csr[len(csr)-1] ^= 1
	if _, err = ca.Issue(id, csr, now); err == nil {
		t.Fatal("issued from tampered CSR")
	}
}
