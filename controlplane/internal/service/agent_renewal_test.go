package service_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// keyCSR is a certificate request for key, so a test can ask twice for the same key.
func keyCSR(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return csr
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func parseLeaf(t *testing.T, der []byte) *x509.Certificate {
	t.Helper()
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// A machine renews its own certificate over mTLS (ADR-0028): only its current certificate, past
// half its life, for a new key. The replaced certificate may fetch the same answer again, and
// nothing else; revocation and another region stop renewal.
func TestRenewAgentCertificate(t *testing.T) {
	ctx := context.Background()
	st := testutil.SeededStore(t)
	clock := testutil.NewClock(testutil.T0)
	ca, err := agentidentity.New(clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := service.New(st, testutil.Catalog(t), clock.Now).WithAgentEnrollment(ca, "https://lab.example:8443", domain.RegionLocal)
	if err != nil {
		t.Fatal(err)
	}
	created, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{Name: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	first := newKey(t)
	enrolled, err := svc.EnrollAgent(ctx, created.Token, agentidentity.EnrollmentRequest{CSR: keyCSR(t, first), OS: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	id, leaf := enrolled.MachineID, parseLeaf(t, enrolled.Certificate)
	second := newKey(t)
	renewal := agentidentity.RenewalRequest{CSR: keyCSR(t, second)}
	refused := func(what string, id uuid.UUID, leaf *x509.Certificate, in agentidentity.RenewalRequest, svc *service.Service) {
		t.Helper()
		if _, err := svc.RenewAgentCertificate(ctx, id, leaf, in); err == nil {
			t.Errorf("%s: renewed", what)
		}
	}

	refused("before half its life", id, leaf, renewal, svc)
	clock.Advance(16 * 24 * time.Hour) // certificates last 30 days
	refused("with the same key", id, leaf, agentidentity.RenewalRequest{CSR: keyCSR(t, first)}, svc)
	refused("for another machine", uuid.New(), leaf, renewal, svc)
	refused("with a malformed request", id, leaf, agentidentity.RenewalRequest{CSR: []byte("nope")}, svc)

	next, err := svc.RenewAgentCertificate(ctx, id, leaf, renewal)
	if err != nil {
		t.Fatal(err)
	}
	nextLeaf := parseLeaf(t, next.Certificate)
	if next.MachineID != id || bytes.Equal(next.Certificate, enrolled.Certificate) || !nextLeaf.NotAfter.After(leaf.NotAfter) ||
		!bytes.Equal(next.CA, ca.Certificate()) {
		t.Fatalf("renewal = machine %s, new certificate %v, until %v", next.MachineID, !bytes.Equal(next.Certificate, enrolled.Certificate), nextLeaf.NotAfter)
	}
	if err := svc.AuthorizeAgent(ctx, id, leaf); err == nil {
		t.Error("the replaced certificate still authorizes Sync and Output")
	}
	if err := svc.AuthorizeAgent(ctx, id, nextLeaf); err != nil {
		t.Errorf("the renewed certificate doesn't authorize: %v", err)
	}

	// The answer was lost: the replaced certificate gets the same one again, for the same key only.
	again, err := svc.RenewAgentCertificate(ctx, id, leaf, renewal)
	if err != nil || !bytes.Equal(again.Certificate, next.Certificate) {
		t.Errorf("asking again after a lost answer = %v; want the same certificate", err)
	}
	refused("the replaced certificate, for another key", id, leaf, agentidentity.RenewalRequest{CSR: keyCSR(t, newKey(t))}, svc)
	refused("the new certificate, straight away", id, nextLeaf, agentidentity.RenewalRequest{CSR: keyCSR(t, newKey(t))}, svc)

	otherRegion, err := service.New(st, testutil.Catalog(t), clock.Now).WithAgentEnrollment(ca, "https://elsewhere.example", "elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(16 * 24 * time.Hour)
	refused("in another region", id, nextLeaf, agentidentity.RenewalRequest{CSR: keyCSR(t, newKey(t))}, otherRegion)

	if err := svc.RevokeAgentCertificate(ctx, testutil.Internal, id); err != nil {
		t.Fatal(err)
	}
	refused("after revocation", id, nextLeaf, agentidentity.RenewalRequest{CSR: keyCSR(t, newKey(t))}, svc)
	refused("after revocation, asking again", id, leaf, renewal, svc)
}
