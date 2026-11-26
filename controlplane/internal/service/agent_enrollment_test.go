package service_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func enrollmentCSR(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return csr
}

func TestAgentEnrollmentPolicyRetryRenewalAndRevocation(t *testing.T) {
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
	mint := func(in service.CreateAgentEnrollmentInput) service.CreatedAgentEnrollment {
		t.Helper()
		e, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", in)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := mint(service.CreateAgentEnrollmentInput{Name: "remote"})
	if _, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{Name: "other", Region: "other-region"}); err == nil {
		t.Fatal("minted in another region")
	}
	in := agentidentity.EnrollmentRequest{CSR: enrollmentCSR(t), OS: "darwin", Arch: "arm64"}
	wrongMachine := in
	wrongMachine.ExpectedMachineID = uuid.New()
	if _, err := svc.EnrollAgent(ctx, e.Token, wrongMachine); err == nil {
		t.Fatal("renewal assertion consumed another machine's token")
	}
	first, err := svc.EnrollAgent(ctx, e.Token, in)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := svc.EnrollAgent(ctx, e.Token, in)
	if err != nil || string(first.Certificate) != string(retry.Certificate) {
		t.Fatalf("same-key retry changed certificate: %v", err)
	}
	otherKey := in
	otherKey.CSR = enrollmentCSR(t)
	if _, err = svc.EnrollAgent(ctx, e.Token, otherKey); err == nil {
		t.Fatal("reused token with another key")
	}
	leaf, err := x509.ParseCertificate(first.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.AuthorizeAgent(ctx, first.MachineID, leaf); err != nil {
		t.Fatal(err)
	}
	if err = svc.AuthorizeAgent(ctx, uuid.New(), leaf); err == nil {
		t.Fatal("certificate impersonated another machine")
	}
	otherRegion, err := service.New(st, testutil.Catalog(t), clock.Now).WithAgentEnrollment(ca, "https://elsewhere.example", "elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	if err = otherRegion.AuthorizeAgent(ctx, first.MachineID, leaf); err == nil {
		t.Fatal("certificate accepted in another region")
	}
	err = st.InTx(ctx, func(q store.Queries) error {
		m, err := q.MachineByID(ctx, first.MachineID)
		if err != nil {
			return err
		}
		if m.Name != "remote" || m.Region != domain.RegionLocal || m.Sharing != domain.SharingPrivate {
			t.Fatal("registration policy changed")
		}
		tenant, err := q.TenantBySlug(ctx, "internal")
		if err != nil {
			return err
		}
		if m.TenantID != tenant.ID {
			t.Fatal("wrong owner")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.RevokeAgentCertificate(ctx, testutil.Acme, first.MachineID); !domain.IsNotFound(err) {
		t.Fatalf("cross-tenant certificate revocation: %v", err)
	}
	if err = svc.RevokeAgentEnrollment(ctx, testutil.Acme, e.Enrollment.ID); !domain.IsNotFound(err) {
		t.Fatalf("cross-tenant token revocation: %v", err)
	}
	if _, err = svc.CreateAgentEnrollmentLocal(ctx, "acme", service.CreateAgentEnrollmentInput{MachineID: first.MachineID}); !domain.IsNotFound(err) {
		t.Fatalf("cross-tenant renewal: %v", err)
	}
	expiredRenewal := mint(service.CreateAgentEnrollmentInput{MachineID: first.MachineID})
	clock.Advance(time.Hour)
	if _, err = svc.EnrollAgent(ctx, expiredRenewal.Token, otherKey); err == nil {
		t.Fatal("expired renewal accepted")
	}
	// Mint again: the original renewal expires in fifteen minutes.
	renew := mint(service.CreateAgentEnrollmentInput{MachineID: first.MachineID})
	second, err := svc.EnrollAgent(ctx, renew.Token, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	if second.MachineID != first.MachineID || string(second.Certificate) == string(first.Certificate) {
		t.Fatal("renewal did not preserve identity and replace certificate")
	}
	if err = svc.AuthorizeAgent(ctx, first.MachineID, leaf); err == nil {
		t.Fatal("old certificate survived renewal")
	}
	leaf2, err := x509.ParseCertificate(second.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.AuthorizeAgent(ctx, first.MachineID, leaf2); err != nil {
		t.Fatal(err)
	}
	pending := mint(service.CreateAgentEnrollmentInput{MachineID: first.MachineID})
	if err = svc.RevokeAgentCertificate(ctx, testutil.Internal, first.MachineID); err != nil {
		t.Fatal(err)
	}
	if err = svc.AuthorizeAgent(ctx, first.MachineID, leaf2); err == nil {
		t.Fatal("revoked certificate accepted")
	}
	if _, err = svc.EnrollAgent(ctx, pending.Token, in); err == nil {
		t.Fatal("pending renewal survived revocation")
	}
	recovery := mint(service.CreateAgentEnrollmentInput{MachineID: first.MachineID})
	if _, err = svc.EnrollAgent(ctx, recovery.Token, in); err != nil {
		t.Fatal("explicit recovery failed:", err)
	}
	expired := mint(service.CreateAgentEnrollmentInput{Name: "late"})
	clock.Advance(service.AgentEnrollmentTTL)
	if _, err = svc.EnrollAgent(ctx, expired.Token, in); err == nil {
		t.Fatal("expired enrollment accepted")
	}
	clock.Advance(31 * 24 * time.Hour)
	if err = svc.AgentMachineAllowed(ctx, first.MachineID); err == nil {
		t.Fatal("expired certificate still offers capacity")
	}
}

func TestAgentEnrollmentConcurrentRedemptionBindsOneKey(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return testutil.T0 }
	ca, err := agentidentity.New(now())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := service.New(testutil.SeededStore(t), testutil.Catalog(t), now).WithAgentEnrollment(ca, "https://lab.example", domain.RegionLocal)
	if err != nil {
		t.Fatal(err)
	}
	e, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{Name: "race"})
	if err != nil {
		t.Fatal(err)
	}
	inputs := []agentidentity.EnrollmentRequest{{CSR: enrollmentCSR(t), OS: "linux", Arch: "amd64"}, {CSR: enrollmentCSR(t), OS: "linux", Arch: "amd64"}}
	var wg sync.WaitGroup
	results := make(chan int, 16)
	for i := range 16 {
		wg.Go(func() {
			index := i % 2
			if _, err := svc.EnrollAgent(ctx, e.Token, inputs[index]); err == nil {
				results <- index
			}
		})
	}
	wg.Wait()
	close(results)
	winner := -1
	for index := range results {
		if winner >= 0 && index != winner {
			t.Fatal("one token bound two public keys")
		}
		winner = index
	}
	if winner < 0 {
		t.Fatal("no redemption succeeded")
	}
}

func TestAgentEnrollmentRequiresSessionAndPassword(t *testing.T) {
	svc, _, clock, owner := accounts(t)
	ca, err := agentidentity.New(clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	svc, err = svc.WithAgentEnrollment(ca, "https://lab.example", domain.RegionLocal)
	if err != nil {
		t.Fatal(err)
	}
	p := domain.Principal{UserID: owner.ID, TenantSlug: "home", Via: domain.AuthToken}
	in := service.CreateAgentEnrollmentInput{Name: "remote", Password: ownerPassword}
	if _, err = svc.CreateAgentEnrollment(context.Background(), p, in, "client"); err == nil {
		t.Fatal("API token delegated machine credentials")
	}
	p.Via = domain.AuthSession
	in.Password = "wrong"
	if _, err = svc.CreateAgentEnrollment(context.Background(), p, in, "client"); err == nil {
		t.Fatal("session minted without current password")
	}
	in.Password = ownerPassword
	if _, err = svc.CreateAgentEnrollment(context.Background(), p, in, "client"); err != nil {
		t.Fatal(err)
	}
}
