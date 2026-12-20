package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/identityfiles"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/transport"
	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/agents"
	"github.com/krishnanand20/einsora/controlplane/internal/config"
	"github.com/krishnanand20/einsora/controlplane/internal/devseed"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func TestControllerWithNetworkListenerDisabledKeepsRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.Config{Env: "dev", ClusterBackend: "agent", MachineOwner: "internal", Region: domain.RegionLocal, AgentDrivers: []string{domain.DriverSim}, AccessAddr: "127.0.0.1:0", ControllerInterval: 5 * time.Millisecond}
	run, err := newController(cfg, slog.New(slog.DiscardHandler), testutil.SeededStore(t), testutil.Catalog(t))
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- run(ctx) }()
	select {
	case err := <-errc:
		t.Fatalf("disabled network listener stopped the controller: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("controller did not stop")
	}
}

// Machines joining over the network, on SQLite and on Postgres (a larger Lab, ADR-0043).
func TestRemoteAgentEnrollmentPersistenceRenewalAndRevoke(t *testing.T) {
	for _, db := range []string{"sqlite", "postgres"} {
		t.Run(db, func(t *testing.T) { testRemoteAgentEnrollment(t, db) })
	}
}

func testRemoteAgentEnrollment(t *testing.T, db string) {
	ctx := context.Background()
	dir := t.TempDir()
	cat := testutil.Catalog(t)
	url := "sqlite:" + filepath.Join(dir, "einsora.db")
	if db == "postgres" {
		url = testutil.PostgresURL(t)
		t.Setenv("EINSORA_DATA_DIR", dir) // where a Lab on Postgres keeps the agent CA
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Env: "dev", ClusterBackend: "agent", DatabaseURL: url, AgentListenAddr: l.Addr().String(), AgentURL: "https://" + l.Addr().String(), Region: domain.RegionLocal}
	log := slog.New(slog.DiscardHandler)
	st, err := openOwnStore(ctx, cfg, log) // migrates Postgres, as einsora up does
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err = devseed.Seed(ctx, st, cat, time.Now()); err != nil {
		t.Fatal(err)
	}
	svc, ca, err := networkAgentService(cfg, st, cat)
	if err != nil {
		t.Fatal(err)
	}
	caAgain, err := loadAgentCA(cfg, time.Now())
	if err != nil || agentidentity.Fingerprint(caAgain.Certificate()) != agentidentity.Fingerprint(ca.Certificate()) {
		t.Fatalf("authority did not survive reload: %v", err)
	}
	hub := agents.New(st, cat, agents.Options{Region: cfg.Region, AllowSim: true, PollTimeout: time.Millisecond, AuthorizeRemote: svc.AgentMachineAllowed}, log, nil)
	srv, err := networkAgentServer(cfg, log, st, cat, hub)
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
	pending, err := agentidentity.Pending(e.ServerURL, e.CASHA256)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err = identityfiles.Write(path, raw, false); err != nil {
		t.Fatal(err)
	}
	// Model a response received just before a process exits, before it saves the certificate.
	first, err := pending.Enroll(ctx, e.Token, runtime.GOOS, runtime.GOARCH, nil)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := remoteCredentials(ctx, path, e.ServerURL, e.CASHA256, e.Token, false, uuid.Nil)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.MachineID != first.MachineID || string(recovered.Certificate) != string(first.Certificate) {
		t.Fatal("lost response recovery changed identity")
	}
	loaded, err := remoteCredentials(ctx, path, "", "", "", false, uuid.Nil)
	if err != nil || loaded.MachineID != first.MachineID {
		t.Fatalf("restart without token: %v", err)
	}
	if _, err = remoteCredentials(ctx, path, "https://different.example", "", "", false, uuid.Nil); err == nil {
		t.Fatal("silently changed server")
	}
	// A command/token intended for A must not destroy worker B's current identity.
	otherToken, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{Name: "worker-b"})
	if err != nil {
		t.Fatal(err)
	}
	otherPath := filepath.Join(dir, "worker-b", "identity.json")
	other, err := remoteCredentials(ctx, otherPath, otherToken.ServerURL, otherToken.CASHA256, otherToken.Token, false, otherToken.Enrollment.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	wrongToken, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{MachineID: first.MachineID})
	if err != nil {
		t.Fatal(err)
	}
	before, err := identityfiles.Read(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = remoteCredentials(ctx, otherPath, "", "", wrongToken.Token, true, first.MachineID); err == nil {
		t.Fatal("renewal command accepted on the wrong worker")
	}
	after, err := identityfiles.Read(otherPath)
	if err != nil || string(after) != string(before) {
		t.Fatal("wrong-worker command changed the saved identity")
	}
	// Even without a command assertion, a refused token must leave B's active key intact.
	if _, err = remoteCredentials(ctx, otherPath, "", "", wrongToken.Token, true, uuid.Nil); err == nil {
		t.Fatal("token for another worker accepted")
	}
	savedOther, err := identityfiles.Read(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	var pendingOther agentidentity.Credentials
	if err = json.Unmarshal(savedOther, &pendingOther); err != nil {
		t.Fatal(err)
	}
	if string(pendingOther.PrivateKey) != string(other.PrivateKey) || string(pendingOther.Certificate) != string(other.Certificate) || len(pendingOther.PendingKey) == 0 {
		t.Fatal("refused renewal destroyed active credentials")
	}
	for _, c := range []agentidentity.Credentials{first, other} {
		leaf, err := x509.ParseCertificate(c.Certificate)
		if err != nil {
			t.Fatal(err)
		}
		if err = svc.AuthorizeAgent(ctx, c.MachineID, leaf); err != nil {
			t.Fatal("wrong token affected a current credential")
		}
	}
	if _, err = remoteCredentials(ctx, otherPath, "", "", "", false, other.MachineID); err != nil {
		t.Fatal("current identity could not reconnect after refused renewal")
	}
	// Recover a lost renewal response using the saved pending key, preserving B's UUID.
	renewOther, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{MachineID: other.MachineID})
	if err != nil {
		t.Fatal(err)
	}
	candidate := agentidentity.Credentials{Version: pendingOther.Version, ServerURL: pendingOther.ServerURL, CASHA256: pendingOther.CASHA256, MachineID: other.MachineID, PrivateKey: pendingOther.PendingKey}
	issuedOther, err := candidate.Enroll(ctx, renewOther.Token, runtime.GOOS, runtime.GOARCH, nil)
	if err != nil {
		t.Fatal(err)
	}
	recoveredOther, err := remoteCredentials(ctx, otherPath, "", "", renewOther.Token, true, other.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	if recoveredOther.MachineID != other.MachineID || string(recoveredOther.Certificate) != string(issuedOther.Certificate) || len(recoveredOther.PendingKey) != 0 {
		t.Fatal("lost renewal response changed identity or left a pending key")
	}
	tlsConfig, err := recovered.TLS(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := transport.NewConn(e.ServerURL, tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	inv := &protocol.Inventory{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: 4, MemoryMiB: 8192, UsableCPUs: 2, UsableMemoryMiB: 4096, Drivers: []protocol.Driver{{Name: domain.DriverSim, Accelerators: []domain.AcceleratorKind{domain.AcceleratorCPU}}}}
	if _, err = conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: inv}); err != nil {
		t.Fatal(err)
	}
	if capacity, err := hub.Capacity(ctx); err != nil || len(capacity.Machines) != 1 {
		t.Fatalf("enrolled agent capacity: %v, %v", capacity, err)
	}
	if _, err = agents.RegisterLocal(ctx, st, first.MachineID, "internal", "remote", runtime.GOOS, runtime.GOARCH, cfg.Region, time.Now()); err == nil {
		t.Fatal("local agent adopted remote ID")
	}
	if _, err = agents.RegisterLocal(ctx, st, uuid.Nil, "internal", "remote", runtime.GOOS, runtime.GOARCH, cfg.Region, time.Now()); err == nil {
		t.Fatal("local agent adopted remote name")
	}
	renew, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{MachineID: first.MachineID})
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := remoteCredentials(ctx, path, "", "", renew.Token, true, first.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.MachineID != first.MachineID || string(rotated.PrivateKey) == string(first.PrivateKey) {
		t.Fatal("renewal lost machine ID or reused old private key")
	}
	if _, err = conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version}); err == nil {
		t.Fatal("old TLS session survived renewal")
	}
	newTLS, err := rotated.TLS(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	newConn, err := transport.NewConn(e.ServerURL, newTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer newConn.Close()
	if _, err = newConn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: inv}); err != nil {
		t.Fatal(err)
	}
	if err = svc.RevokeAgentCertificate(ctx, testutil.Internal, first.MachineID); err != nil {
		t.Fatal(err)
	}
	if capacity, err := hub.Capacity(ctx); err != nil || len(capacity.Machines) != 0 {
		t.Fatalf("revoked agent still offers capacity: %v %v", capacity, err)
	}
	if info, err := svc.GetMachine(ctx, testutil.Internal, first.MachineID); err != nil || info.Online {
		t.Fatalf("revoked machine still online: %v", err)
	}
	if _, err = newConn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version}); err == nil {
		t.Fatal("revoked TLS session accepted")
	}
	// A new CA cannot silently replace the one that issued existing machine credentials.
	caDir, err := agentCADir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(caDir, "authority.json")
	original, err := identityfiles.Read(caPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(caPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err = networkAgentService(cfg, st, cat); err == nil {
		t.Fatal("lost CA silently regenerated")
	}
	if err = identityfiles.Write(caPath, original, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err = networkAgentService(cfg, st, cat); err != nil {
		t.Fatal(err)
	}
	var state agentidentity.Credentials
	saved, err := identityfiles.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(saved, &state); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), e.Token) || strings.Contains(string(saved), renew.Token) {
		t.Fatal("identity stored a raw enrollment token")
	}
	leaf, err := x509.ParseCertificate(state.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := agentidentity.MachineID(leaf); err != nil || id != first.MachineID {
		t.Fatal("persisted wrong certificate identity")
	}
}

func TestRemoteAgentRefusesWrongPinBeforeConsumingToken(t *testing.T) {
	// A valid server with a different authority must never receive the bootstrap credential.
	ctx := context.Background()
	st := testutil.SeededStore(t)
	cat := testutil.Catalog(t)
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DatabaseURL: "sqlite:" + filepath.Join(dir, "einsora.db"), AgentListenAddr: l.Addr().String(), AgentURL: "https://" + l.Addr().String(), Region: domain.RegionLocal}
	svc, _, err := networkAgentService(cfg, st, cat)
	if err != nil {
		t.Fatal(err)
	}
	hub := agents.New(st, cat, agents.Options{}, slog.New(slog.DiscardHandler), nil)
	srv, err := networkAgentServer(cfg, slog.New(slog.DiscardHandler), st, cat, hub)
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
	e, err := svc.CreateAgentEnrollmentLocal(ctx, "internal", service.CreateAgentEnrollmentInput{Name: "wrong-pin"})
	if err != nil {
		t.Fatal(err)
	}
	bad, err := agentidentity.Pending(e.ServerURL, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bad.Enroll(ctx, e.Token, runtime.GOOS, runtime.GOARCH, nil); err == nil {
		t.Fatal("wrong pin accepted")
	}
	es, err := svc.ListAgentEnrollments(ctx, testutil.Internal)
	if err != nil || len(es) != 1 || !es[0].UsedAt.IsZero() {
		t.Fatal("wrong pin consumed token")
	}
}
