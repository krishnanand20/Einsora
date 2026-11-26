package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

func testAgentIdentity(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	e := domain.AgentEnrollment{ID: uuid.New(), TenantID: a.ID, MachineID: uuid.New(), Name: "remote", Region: domain.RegionLocal, TokenHash: "enrollment-hash", CreatedAt: t0, ExpiresAt: t0.Add(15 * time.Minute)}
	tx(t, st, func(q store.Queries) error { return q.CreateAgentEnrollment(ctx, e) })
	checkNotFound := func(fn func(store.Queries) error) {
		t.Helper()
		if err := st.InTx(ctx, fn); !domain.IsNotFound(err) {
			t.Fatalf("want not found, got %v", err)
		}
	}
	checkNotFound(func(q store.Queries) error { return q.UseAgentEnrollment(ctx, b.ID, e.ID, "key", t0) })
	checkNotFound(func(q store.Queries) error { return q.RevokeAgentEnrollment(ctx, b.ID, e.ID, t0) })
	checkNotFound(func(q store.Queries) error { _, err := q.AgentEnrollmentByHash(ctx, "unknown"); return err })
	tx(t, st, func(q store.Queries) error {
		got, err := q.AgentEnrollmentByHash(ctx, e.TokenHash)
		if err != nil {
			return err
		}
		if got.TenantID != a.ID || got.MachineID != e.MachineID || !got.ExpiresAt.Equal(e.ExpiresAt) {
			t.Fatal("enrollment round trip differs")
		}
		list, err := q.ListAgentEnrollments(ctx, b.ID)
		if err != nil {
			return err
		}
		if len(list) != 0 {
			t.Fatal("enrollment leaked across tenants")
		}
		list, err = q.ListAgentEnrollments(ctx, a.ID)
		if err != nil {
			return err
		}
		if len(list) != 1 {
			t.Fatal("owner cannot list enrollment")
		}
		return nil
	})
	rollback := errors.New("rollback")
	if err := st.InTx(ctx, func(q store.Queries) error {
		if err := q.UseAgentEnrollment(ctx, a.ID, e.ID, "key", t0); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	tx(t, st, func(q store.Queries) error { return q.UseAgentEnrollment(ctx, a.ID, e.ID, "key", t0) })
	checkNotFound(func(q store.Queries) error { return q.UseAgentEnrollment(ctx, a.ID, e.ID, "other-key", t0) })
	m := domain.Machine{ID: e.MachineID, TenantID: a.ID, Name: e.Name, Region: e.Region, OS: "linux", Arch: "amd64", Sharing: domain.SharingPrivate, CreatedAt: t0}
	tx(t, st, func(q store.Queries) error { return q.CreateMachine(ctx, m) })
	c := domain.AgentCertificate{MachineID: m.ID, TenantID: a.ID, Fingerprint: "certificate-hash", Certificate: []byte("public certificate"), NotBefore: t0.Add(-time.Minute), NotAfter: t0.Add(30 * 24 * time.Hour)}
	checkNotFound(func(q store.Queries) error { bad := c; bad.TenantID = b.ID; return q.CreateAgentCertificate(ctx, bad) })
	tx(t, st, func(q store.Queries) error { return q.CreateAgentCertificate(ctx, c) })
	checkNotFound(func(q store.Queries) error { _, err := q.AgentCertificate(ctx, b.ID, c.MachineID); return err })
	checkNotFound(func(q store.Queries) error { return q.RevokeAgentCertificate(ctx, b.ID, c.MachineID, t0) })
	tx(t, st, func(q store.Queries) error {
		got, err := q.AgentCertificateByFingerprint(ctx, c.Fingerprint)
		if err != nil {
			return err
		}
		if got.TenantID != a.ID || string(got.Certificate) != string(c.Certificate) || !got.ValidAt(t0) {
			t.Fatal("certificate round trip differs")
		}
		got.Certificate[0] = '!'
		got, err = q.AgentCertificate(ctx, a.ID, m.ID)
		if err != nil {
			return err
		}
		if string(got.Certificate) != string(c.Certificate) {
			t.Fatal("read modified persisted certificate")
		}
		return nil
	})
	renew := e
	renew.ID = uuid.New()
	renew.TokenHash = "renewal-hash"
	renew.UsedAt = time.Time{}
	renew.PublicKeyHash = ""
	renew.ExpectedFingerprint = c.Fingerprint
	tx(t, st, func(q store.Queries) error { return q.CreateAgentEnrollment(ctx, renew) })
	newCert := c
	newCert.Fingerprint = "renewed-certificate"
	newCert.Certificate = []byte("renewed public certificate")
	checkNotFound(func(q store.Queries) error {
		bad := newCert
		bad.TenantID = b.ID
		return q.ReplaceAgentCertificate(ctx, bad, c.Fingerprint)
	})
	checkNotFound(func(q store.Queries) error { return q.ReplaceAgentCertificate(ctx, newCert, "stale") })
	tx(t, st, func(q store.Queries) error { return q.ReplaceAgentCertificate(ctx, newCert, c.Fingerprint) })
	checkNotFound(func(q store.Queries) error { _, err := q.AgentCertificateByFingerprint(ctx, c.Fingerprint); return err })
	// A token renewal remembers nothing of the certificate it replaced: only a machine's own
	// renewal may be fetched again with the replaced one.
	tx(t, st, func(q store.Queries) error {
		got, err := q.AgentCertificateByFingerprint(ctx, newCert.Fingerprint)
		if err != nil {
			return err
		}
		if got.PreviousFingerprint != "" || got.Fingerprint != newCert.Fingerprint {
			t.Fatalf("token-renewed certificate = %+v; want no previous fingerprint", got)
		}
		return nil
	})
	// A machine's own renewal (ADR-0028) replaces only its current certificate.
	selfRenewed := newCert
	selfRenewed.Fingerprint, selfRenewed.Certificate = "self-renewed", []byte("self-renewed public certificate")
	checkNotFound(func(q store.Queries) error { return q.RenewAgentCertificate(ctx, selfRenewed, c.Fingerprint) })
	tx(t, st, func(q store.Queries) error { return q.RenewAgentCertificate(ctx, selfRenewed, newCert.Fingerprint) })
	tx(t, st, func(q store.Queries) error {
		got, err := q.AgentCertificateByFingerprint(ctx, selfRenewed.Fingerprint)
		if err != nil {
			return err
		}
		if got.PreviousFingerprint != newCert.Fingerprint {
			t.Fatalf("self-renewed certificate remembers %q, want %q", got.PreviousFingerprint, newCert.Fingerprint)
		}
		return nil
	})
	newCert = selfRenewed // what the rest of this test revokes
	tx(t, st, func(q store.Queries) error { return q.RevokeAgentCertificate(ctx, a.ID, m.ID, t0.Add(time.Minute)) })
	tx(t, st, func(q store.Queries) error {
		got, err := q.AgentCertificate(ctx, a.ID, m.ID)
		if err != nil {
			return err
		}
		if got.RevokedAt.IsZero() || got.ValidAt(t0.Add(2*time.Minute)) {
			t.Fatal("revoked certificate remains valid")
		}
		pending, err := q.AgentEnrollmentByHash(ctx, renew.TokenHash)
		if err != nil {
			return err
		}
		if pending.RevokedAt.IsZero() || pending.ExpectedFingerprint != c.Fingerprint {
			t.Fatal("revocation failed to cancel pending renewal")
		}
		return nil
	})
	// A machine's own renewal never undoes a revocation.
	checkNotFound(func(q store.Queries) error {
		after := newCert
		after.Fingerprint, after.Certificate = "after-revocation", []byte("after revocation")
		return q.RenewAgentCertificate(ctx, after, newCert.Fingerprint)
	})
	tx(t, st, func(q store.Queries) error { return q.RevokeAgentEnrollment(ctx, a.ID, e.ID, t0) })
	late := e
	late.ID = uuid.New()
	late.MachineID = uuid.New()
	late.TokenHash = "expired"
	late.UsedAt = time.Time{}
	tx(t, st, func(q store.Queries) error { return q.CreateAgentEnrollment(ctx, late) })
	checkNotFound(func(q store.Queries) error { return q.UseAgentEnrollment(ctx, a.ID, late.ID, "key", late.ExpiresAt) })
}
