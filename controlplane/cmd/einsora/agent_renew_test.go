package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/identityfiles"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/transport"
	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/agents"
	"github.com/krishnanand20/einsora/controlplane/internal/devseed"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store/sqlitestore"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func savedCredentials(t *testing.T, path string) agentidentity.Credentials {
	t.Helper()
	raw, err := identityfiles.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	var c agentidentity.Credentials
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// A networked agent renews its own certificate over its connection (ADR-0028), recovers an answer
// it lost with the key it saved first, and keeps syncing on the same connection afterwards.
func TestRemoteAgentRenewsItsCertificate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cat := testutil.Catalog(t)
	st, err := sqlitestore.Open(ctx, filepath.Join(dir, "einsora.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err = devseed.Seed(ctx, st, cat, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The machine enrolls 20 days ago, so its 30-day certificate is due now, and what's renewed now
	// is valid by the real clock TLS checks.
	clock := testutil.NewClock(time.Now().Add(-20 * 24 * time.Hour))
	ca, err := agentidentity.New(clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := service.New(st, cat, clock.Now).WithAgentEnrollment(ca, "https://"+l.Addr().String(), domain.RegionLocal)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	hub := agents.New(st, cat, agents.Options{Region: domain.RegionLocal, AllowSim: true, PollTimeout: time.Millisecond, AuthorizeRemote: svc.AgentMachineAllowed}, log, nil)
	h, err := transport.NewHandler(hub, transport.Options{Authorize: svc.AuthorizeAgent, Renew: svc.RenewAgentCertificate, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := ca.ServerCertificate("127.0.0.1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	root, err := x509.ParseCertificate(ca.Certificate())
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(root)
	srv, err := transport.NewEnrollmentServer(l.Addr().String(), h, svc.EnrollAgent, serverCert, roots, log)
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(l, "", "") }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})

	e, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{Name: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "remote", "identity.json")
	creds, err := remoteCredentials(ctx, path, e.ServerURL, e.CASHA256, e.Token, false, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := creds.TLS(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := transport.NewConn(creds.ServerURL, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sync := func() error {
		_, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version})
		return err
	}
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	clock.Advance(20 * 24 * time.Hour) // the control plane's clock reaches now

	// The first answer is lost, as if the agent stopped right after asking: only its new key was saved.
	pending, err := creds.WithRenewalKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveRemoteCredentials(path, pending, true); err != nil {
		t.Fatal(err)
	}
	req, err := pending.RenewalRequest()
	if err != nil {
		t.Fatal(err)
	}
	lost, err := conn.Renew(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var refused *transport.Error
	if err := sync(); !errors.As(err, &refused) || refused.Status != http.StatusForbidden {
		t.Fatalf("the replaced certificate still syncs: %v", err)
	}

	// After a restart, the saved key gets the same certificate again, and syncing resumes.
	renewed, err := renewOnce(ctx, path, savedCredentials(t, path), conn, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(renewed.Certificate, lost.Certificate) || renewed.MachineID != creds.MachineID || len(renewed.PendingKey) != 0 {
		t.Fatal("recovering a lost answer didn't return the certificate already issued")
	}
	if saved := savedCredentials(t, path); !bytes.Equal(saved.Certificate, lost.Certificate) || len(saved.PendingKey) != 0 ||
		bytes.Equal(saved.PrivateKey, creds.PrivateKey) {
		t.Fatal("the renewed identity wasn't saved with its new key")
	}
	if err := sync(); err != nil {
		t.Fatalf("syncing after renewal: %v", err)
	}

	// The loop renews by itself once the certificate is two thirds through its life.
	later := func() time.Time { return time.Now().Add(21 * 24 * time.Hour) }
	clock.Advance(21 * 24 * time.Hour)
	loopCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- renewCertificate(loopCtx, path, renewed, conn, log, later) }()
	// The loop replaces the file while it's polled here: a read that catches the old file just as it's
	// replaced (unlinked, so no longer single-link) is only "not yet".
	current := func() []byte {
		raw, err := identityfiles.Read(path)
		var c agentidentity.Credentials
		if err != nil || json.Unmarshal(raw, &c) != nil {
			return nil
		}
		return c.Certificate
	}
	deadline := time.Now().Add(10 * time.Second)
	for c := current(); (c == nil || bytes.Equal(c, renewed.Certificate)) && time.Now().Before(deadline); c = current() {
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(savedCredentials(t, path).Certificate, renewed.Certificate) {
		t.Fatal("the loop didn't renew a certificate that was due")
	}
}
