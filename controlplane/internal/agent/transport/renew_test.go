package transport

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Renewal (ADR-0028) authorizes itself, so a replaced certificate can ask again for a lost answer;
// everything else still needs Authorize. Without a Renew policy the route doesn't exist, and a
// renewal request is small.
func TestRenewRoute(t *testing.T) {
	a := newAuthority(t)
	ctx := context.Background()
	id := uuid.New()
	renew := func(_ context.Context, got uuid.UUID, leaf *x509.Certificate, req agentidentity.RenewalRequest) (agentidentity.EnrollmentResponse, error) {
		if got != id || leaf == nil {
			return agentidentity.EnrollmentResponse{}, domain.Errorf(domain.CodeUnauthenticated, "refused")
		}
		if string(req.CSR) == "early" {
			return agentidentity.EnrollmentResponse{}, domain.Errorf(domain.CodeConflict, "not due")
		}
		return agentidentity.EnrollmentResponse{MachineID: id, Certificate: []byte("next"), CA: []byte("ca")}, nil
	}
	superseded := func(context.Context, uuid.UUID, *x509.Certificate) error { return errors.New("superseded") }
	h, err := NewHandler(&stubBackend{}, Options{Authorize: superseded, Renew: renew})
	if err != nil {
		t.Fatal(err)
	}
	srv := a.serve(t, h)
	conn, err := NewConn(srv.URL, a.client(t, id))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	got, err := conn.Renew(ctx, agentidentity.RenewalRequest{CSR: []byte("csr")})
	if err != nil || got.MachineID != id || !bytes.Equal(got.Certificate, []byte("next")) {
		t.Fatalf("renewal with a certificate Authorize refuses = %+v, %v; want Renew to decide", got, err)
	}
	status := func(err error) int {
		var e *Error
		if errors.As(err, &e) {
			return e.Status
		}
		return 0
	}
	if _, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version}); status(err) != http.StatusForbidden {
		t.Errorf("sync with that certificate = %v; want 403", err)
	}
	if _, err := conn.Renew(ctx, agentidentity.RenewalRequest{CSR: []byte("early")}); status(err) != http.StatusConflict {
		t.Errorf("a renewal that isn't due = %v; want 409", err)
	}
	other, err := NewConn(srv.URL, a.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Renew(ctx, agentidentity.RenewalRequest{CSR: []byte("csr")}); status(err) != http.StatusForbidden {
		t.Errorf("a refused renewal = %v; want 403", err)
	}
	if _, err := conn.Renew(ctx, agentidentity.RenewalRequest{CSR: bytes.Repeat([]byte("x"), maxRenewalBytes)}); status(err) != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized renewal = %v; want 413", err)
	}

	plain := a.serve(t, testHandler(t, &stubBackend{}, allow))
	noRenew, err := NewConn(plain.URL, a.client(t, id))
	if err != nil {
		t.Fatal(err)
	}
	defer noRenew.Close()
	if _, err := noRenew.Renew(ctx, agentidentity.RenewalRequest{CSR: []byte("csr")}); status(err) != http.StatusNotFound {
		t.Errorf("renewal on a listener without it = %v; want 404", err)
	}
}

// After SetCertificate, requests use the new certificate; one for another machine is refused.
func TestSetCertificate(t *testing.T) {
	a := newAuthority(t)
	id := uuid.New()
	var seen []string
	h, err := NewHandler(&stubBackend{}, Options{Authorize: func(_ context.Context, _ uuid.UUID, leaf *x509.Certificate) error {
		seen = append(seen, string(leaf.Raw))
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := a.serve(t, h)
	conn, err := NewConn(srv.URL, a.client(t, id))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()
	if _, err := conn.Output(ctx, protocol.OutputRequest{Version: protocol.Version}); err != nil {
		t.Fatal(err)
	}
	next := a.issue(t, id, false)
	if err := conn.SetCertificate(a.issue(t, uuid.New(), false)); err == nil {
		t.Error("took another machine's certificate")
	}
	if err := conn.SetCertificate(next); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Output(ctx, protocol.OutputRequest{Version: protocol.Version}); err != nil {
		t.Fatal(err)
	}
	if len(seen) < 2 || seen[len(seen)-1] != string(next.Certificate[0]) {
		t.Error("requests after SetCertificate didn't present the new certificate")
	}
}
