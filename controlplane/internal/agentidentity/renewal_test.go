package agentidentity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRenewalSchedule(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	cert := &x509.Certificate{NotBefore: start, NotAfter: start.Add(30 * 24 * time.Hour)}
	if got := RenewAfter(cert); !got.Equal(start.Add(20 * 24 * time.Hour)) {
		t.Errorf("RenewAfter = %v, want two thirds through", got)
	}
	if got := RenewableAfter(cert); !got.Equal(start.Add(15 * 24 * time.Hour)) {
		t.Errorf("RenewableAfter = %v, want halfway", got)
	}
}

// Renewed takes only a certificate for this machine, from the pinned authority, for the pending key.
func TestRenewed(t *testing.T) {
	now := time.Now()
	ca, err := New(now)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	creds, err := Pending("https://lab.example:8443", Fingerprint(ca.Certificate()))
	if err != nil {
		t.Fatal(err)
	}
	key, err := creds.key()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	if creds.Certificate, err = ca.Issue(id, csr, now); err != nil {
		t.Fatal(err)
	}
	creds.MachineID, creds.CA = id, ca.Certificate()
	if _, err := creds.TLS(now); err != nil {
		t.Fatal(err)
	}

	pending, err := creds.WithRenewalKey()
	if err != nil || len(pending.PendingKey) == 0 {
		t.Fatalf("WithRenewalKey = %v", err)
	}
	if again, _ := pending.WithRenewalKey(); string(again.PendingKey) != string(pending.PendingKey) {
		t.Error("a second WithRenewalKey replaced the saved key; a lost answer could never be fetched again")
	}
	req, err := pending.RenewalRequest()
	if err != nil {
		t.Fatal(err)
	}
	issued, err := ca.Issue(id, req.CSR, now)
	if err != nil {
		t.Fatal(err)
	}
	next, err := pending.Renewed(EnrollmentResponse{MachineID: id, Certificate: issued, CA: ca.Certificate()}, now)
	if err != nil || len(next.PendingKey) != 0 || string(next.PrivateKey) != string(pending.PendingKey) {
		t.Fatalf("Renewed = %v; want the pending key in use, and none pending", err)
	}

	otherCA, err := New(now)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherCSR, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	forOtherKey, err := ca.Issue(id, otherCSR, now)
	if err != nil {
		t.Fatal(err)
	}
	fromOtherCA, err := otherCA.Issue(id, req.CSR, now)
	if err != nil {
		t.Fatal(err)
	}
	for name, resp := range map[string]EnrollmentResponse{
		"another machine's": {MachineID: uuid.New(), Certificate: issued, CA: ca.Certificate()},
		"another key's":     {MachineID: id, Certificate: forOtherKey, CA: ca.Certificate()},
		"another authority": {MachineID: id, Certificate: fromOtherCA, CA: otherCA.Certificate()},
		"unpinned CA":       {MachineID: id, Certificate: issued, CA: otherCA.Certificate()},
	} {
		if _, err := pending.Renewed(resp, now); err == nil {
			t.Errorf("Renewed took %s certificate", name)
		}
	}
}
