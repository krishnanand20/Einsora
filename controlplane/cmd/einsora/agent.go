package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/hostlock"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/identityfiles"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/drivers/inventory"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/transport"
	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/agents"
	"github.com/krishnanand20/einsora/controlplane/internal/config"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

type savedAuthority struct {
	Version     int    `json:"version"`
	Region      string `json:"region"`
	Certificate []byte `json:"certificate"`
	PrivateKey  []byte `json:"private_key"`
}

func agentCADir(cfg config.Config) (string, error) {
	if cfg.AgentCADir != "" {
		return cfg.AgentCADir, nil
	}
	dir, err := filesDir(cfg)
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "", errors.New("the agent CA needs a database that keeps its data: SQLite or Postgres")
	}
	return filepath.Join(dir, "agent-ca", string(cfg.Region)), nil
}

func loadAgentCA(cfg config.Config, now time.Time) (*agentidentity.Authority, error) {
	dir, err := agentCADir(cfg)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "authority.json")
	read := func() (*agentidentity.Authority, error) {
		raw, err := identityfiles.Read(path)
		if err != nil {
			return nil, err
		}
		var saved savedAuthority
		if err := json.Unmarshal(raw, &saved); err != nil || saved.Version != 1 || saved.Region != string(cfg.Region) {
			return nil, errors.New("invalid saved agent authority; refusing to replace it")
		}
		return agentidentity.Parse(saved.Certificate, saved.PrivateKey, now)
	}
	ca, err := read()
	if err == nil {
		return ca, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ca, err = agentidentity.New(now)
	if err != nil {
		return nil, err
	}
	cert, key, err := ca.Marshal()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(savedAuthority{Version: 1, Region: string(cfg.Region), Certificate: cert, PrivateKey: key}) //nolint:gosec // private envelope written only through identityfiles, never logged or sent
	if err != nil {
		return nil, err
	}
	if err = identityfiles.Write(path, raw, false); errors.Is(err, os.ErrExist) {
		return read()
	}
	if err != nil {
		return nil, err
	}
	return ca, nil
}

func networkAgentService(cfg config.Config, st store.Store, cat *catalog.Catalog) (*service.Service, *agentidentity.Authority, error) {
	svc := service.New(st, cat, nil)
	if cfg.AgentListenAddr == "" {
		return svc, nil, nil
	}
	// An absent authority must not silently orphan registered machines. Keep the public
	// leaves for a signature check too, so a replaced CA is detected at startup.
	var issued [][]byte
	if err := st.InTx(context.Background(), func(q store.Queries) error {
		ms, err := q.MachinesInRegion(context.Background(), cfg.Region)
		if err != nil {
			return err
		}
		for _, m := range ms {
			c, err := q.AgentCertificate(context.Background(), m.TenantID, m.ID)
			if domain.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			issued = append(issued, c.Certificate)
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if len(issued) > 0 {
		dir, err := agentCADir(cfg)
		if err != nil {
			return nil, nil, err
		}
		if _, err = identityfiles.Read(filepath.Join(dir, "authority.json")); err != nil {
			return nil, nil, errors.New("registered machines require the original agent CA; restore it from backup")
		}
	}
	ca, err := loadAgentCA(cfg, time.Now())
	if err != nil {
		return nil, nil, err
	}
	root, err := x509.ParseCertificate(ca.Certificate())
	if err != nil {
		return nil, nil, err
	}
	for _, der := range issued {
		leaf, err := x509.ParseCertificate(der)
		if err != nil || leaf.CheckSignatureFrom(root) != nil {
			return nil, nil, errors.New("agent CA differs from registered machine certificates; restore the original authority")
		}
	}
	svc, err = svc.WithAgentEnrollment(ca, cfg.AgentURL, cfg.Region)
	return svc, ca, err
}

func networkAgentServer(cfg config.Config, log *slog.Logger, st store.Store, cat *catalog.Catalog, hub *agents.Hub) (*http.Server, error) {
	if cfg.AgentListenAddr == "" {
		return nil, nil
	}
	svc, ca, err := networkAgentService(cfg, st, cat)
	if err != nil {
		return nil, err
	}
	u, err := agentidentity.Origin(cfg.AgentURL)
	if err != nil {
		return nil, err
	}
	cert, err := ca.ServerCertificate(u.Hostname(), time.Now())
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	root, err := x509.ParseCertificate(ca.Certificate())
	if err != nil {
		return nil, err
	}
	pool.AddCert(root)
	// Each machine's relay goes to the hub, which the access proxy reaches its workloads through (ADR-0035).
	h, err := transport.NewHandler(hub, transport.Options{Authorize: svc.AuthorizeAgent, Renew: svc.RenewAgentCertificate,
		Relay: hub.Relay, Log: log})
	if err != nil {
		return nil, err
	}
	srv, err := transport.NewEnrollmentServer(cfg.AgentListenAddr, h, svc.EnrollAgent, cert, pool, log.With("component", "agent-transport"))
	if err != nil {
		return nil, err
	}
	// Renew the server leaf before it expires, without replacing the persistent CA.
	var mu sync.Mutex
	expires, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	srv.TLSConfig.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		if time.Until(expires.NotAfter) < 24*time.Hour {
			next, err := ca.ServerCertificate(u.Hostname(), time.Now())
			if err != nil {
				return nil, err
			}
			parsed, err := x509.ParseCertificate(next.Certificate[0])
			if err != nil {
				return nil, err
			}
			cert, expires = next, parsed
		}
		current := cert // the TLS handshake must not observe a later replacement of the cached struct
		return &current, nil
	}
	// IP-address clients send no SNI; an empty static list ensures they also use renewal.
	srv.TLSConfig.Certificates = nil
	return srv, nil
}

func runNetworkAgentServer(srv *http.Server, log *slog.Logger, leading <-chan struct{}) func(context.Context) error {
	return func(ctx context.Context) error {
		if srv == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-leading:
		}
		l, err := net.Listen("tcp", srv.Addr)
		if err != nil {
			return fmt.Errorf("agent listener: %w", err)
		}
		errc := make(chan error, 1)
		go func() { errc <- srv.ServeTLS(l, "", "") }()
		log.Info("agent HTTPS listener ready", "addr", srv.Addr)
		select {
		case err := <-errc:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return srv.Shutdown(shutdown)
		}
	}
}

func runRemoteAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "regional HTTPS origin (first enrollment)")
	pin := fs.String("ca-sha256", "", "CA fingerprint from enrollment token creation")
	expectedID := fs.String("machine-id", "", "expected machine ID from token creation")
	reenroll := fs.Bool("reenroll", false, "replace this machine certificate using a fresh same-machine token")
	dir := fs.String("state-dir", os.Getenv("EINSORA_AGENT_STATE_DIR"), "private persistent agent state directory")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return errors.New("usage: einsora agent [-server https://host:port -ca-sha256 hash] [-state-dir path] [-machine-id id] [-reenroll]")
	}
	expected := uuid.Nil
	if *expectedID != "" {
		id, err := uuid.Parse(*expectedID)
		if err != nil || id == uuid.Nil {
			return errors.New("machine-id must be a machine UUID")
		}
		expected = id
	}
	if *dir == "" {
		base, err := dataDir(runtime.GOOS, os.Getenv, os.UserHomeDir)
		if err != nil {
			return err
		}
		*dir = filepath.Join(base, "agent")
	}
	state, err := identityfiles.Directory(*dir)
	if err != nil {
		return err
	}
	release, err := hostlock.Acquire(filepath.Join(state, "agent.lock"))
	if err != nil {
		return err
	}
	defer release()
	// A Solo agent uses machine-id in this directory; do not repurpose its workloads.
	if _, err := identityfiles.Read(filepath.Join(state, "machine-id")); err == nil {
		return errors.New("this directory belongs to a Solo agent; choose a separate state directory")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	path := filepath.Join(state, "identity.json")
	creds, err := remoteCredentials(ctx, path, *server, strings.ToLower(*pin), os.Getenv("EINSORA_ENROLLMENT_TOKEN"), *reenroll, expected)
	if err != nil {
		return err
	}
	tlsConfig, err := creds.TLS(time.Now())
	if err != nil {
		return err
	}
	conn, err := transport.NewConn(creds.ServerURL, tlsConfig)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Reuse driver configuration without requiring a database or owner registration on the host.
	cfg, err := config.AgentFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	cfg.AgentStateDir = state
	log, closeLog, err := newLogger(cfg)
	if err != nil {
		return err
	}
	defer closeLog()
	drivers := localDrivers(cfg, path, log)
	defer func() {
		for _, d := range drivers {
			if closer, ok := d.(interface{ Close() }); ok {
				closer.Close()
			}
		}
	}()
	if len(drivers) == 0 {
		return errors.New("no configured workload driver is available on this machine")
	}
	// Which certificate it runs with, so an operator sees an enrollment or renewal took effect.
	if leaf, err := creds.Leaf(); err == nil {
		if *reenroll {
			log.Info("renewed this machine's certificate by hand", "machine_id", creds.MachineID, "valid_until", leaf.NotAfter.UTC())
		}
		log.Info("connecting machine agent", "machine_id", creds.MachineID, "valid_from", leaf.NotBefore.UTC(), "valid_until", leaf.NotAfter.UTC())
	} else {
		log.Info("connecting machine agent", "machine_id", creds.MachineID)
	}
	ag := agent.New(conn, drivers, inventory.Detect, "dev", log)
	return runAll(ctx,
		ag.Run,
		func(ctx context.Context) error { return renewCertificate(ctx, path, creds, conn, log, time.Now) },
		// The relay (ADR-0035): the control plane reaches this machine's ready workloads through it.
		func(ctx context.Context) error { return conn.Relay(ctx, ag.Socket, log.With("component", "relay")) })
}

func remoteCredentials(ctx context.Context, path, server, pin, token string, reenroll bool, expected uuid.UUID) (agentidentity.Credentials, error) {
	raw, err := identityfiles.Read(path)
	var creds agentidentity.Credentials
	if errors.Is(err, os.ErrNotExist) {
		if reenroll {
			return creds, errors.New("reenrollment needs an existing machine identity")
		}
		creds, err = agentidentity.Pending(server, pin)
		if err != nil {
			return creds, err
		}
		creds.MachineID = expected
		if err = saveRemoteCredentials(path, creds, false); err != nil {
			return creds, err
		}
	} else if err != nil {
		return creds, err
	} else if err = json.Unmarshal(raw, &creds); err != nil {
		return creds, errors.New("invalid saved agent identity; refusing to replace it")
	}
	if server != "" {
		u, err := agentidentity.Origin(server)
		if err != nil {
			return creds, err
		}
		if u.String() != creds.ServerURL {
			return creds, errors.New("server differs from the saved agent identity")
		}
	}
	if pin != "" && pin != creds.CASHA256 {
		return creds, errors.New("CA fingerprint differs from the saved agent identity")
	}
	if expected != uuid.Nil && creds.MachineID != uuid.Nil && expected != creds.MachineID {
		return creds, errors.New("machine-id differs from the saved agent identity; use the token on its intended worker")
	}
	if len(creds.Certificate) != 0 && !reenroll {
		_, err = creds.TLS(time.Now())
		return creds, err
	}
	candidate := creds
	if len(creds.Certificate) != 0 {
		if len(token) != 47 || creds.MachineID == uuid.Nil {
			return creds, errors.New("reenrollment needs a fresh same-machine enrollment token")
		}
		if len(creds.PendingKey) == 0 {
			pending, err := agentidentity.Pending(creds.ServerURL, creds.CASHA256)
			if err != nil {
				return creds, err
			}
			creds.PendingKey = pending.PrivateKey
			// Keep the current key/certificate usable if the token is refused or the network fails.
			if err = saveRemoteCredentials(path, creds, true); err != nil {
				return creds, err
			}
		}
		candidate = agentidentity.Credentials{Version: creds.Version, ServerURL: creds.ServerURL, CASHA256: creds.CASHA256, MachineID: creds.MachineID, PrivateKey: creds.PendingKey}
	} else if candidate.MachineID == uuid.Nil && expected != uuid.Nil {
		candidate.MachineID = expected
		if err = saveRemoteCredentials(path, candidate, true); err != nil {
			return creds, err
		}
	}
	enrolled, err := candidate.Enroll(ctx, token, runtime.GOOS, runtime.GOARCH, nil)
	if err != nil {
		return creds, err
	}
	if err = saveRemoteCredentials(path, enrolled, true); err != nil {
		return creds, err
	}
	return enrolled, nil
}

func saveRemoteCredentials(path string, creds agentidentity.Credentials, replace bool) error {
	raw, err := json.Marshal(creds) //nolint:gosec // private envelope written only through identityfiles, never logged or sent
	if err != nil {
		return err
	}
	return identityfiles.Write(path, raw, replace)
}
