package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/agents"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// A model endpoint on another machine answers through the access proxy (ADR-0035): the proxy reaches
// it through the hub and that machine's relay, with the token its agent reported, and only on the
// machine the store placed it on, whatever another machine's agent claims. A VM's sshd there is reached
// the same way (ADR-0046).
func TestAccessProxyReachesAnotherMachineThroughItsRelay(t *testing.T) {
	ctx := context.Background()
	st := testutil.SeededStore(t)
	cat := testutil.Catalog(t)
	a, err := agents.RegisterLocal(ctx, st, uuid.Nil, "internal", "gpu-box", "darwin", "arm64", domain.RegionLocal, testutil.T0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := agents.RegisterLocal(ctx, st, uuid.Nil, "acme", "someone-elses", "darwin", "arm64", domain.RegionLocal, testutil.T0)
	if err != nil {
		t.Fatal(err)
	}
	hub := agents.New(st, cat, agents.Options{AllowSim: true, PollTimeout: time.Millisecond}, slog.New(slog.DiscardHandler), nil)
	ca := newAuthority(t)
	certA, certB := ca.issue(t, a.ID, false), ca.issue(t, b.ID, false)
	serials := map[uuid.UUID]string{a.ID: certA.Leaf.SerialNumber.String(), b.ID: certB.Leaf.SerialNumber.String()}
	h, err := NewHandler(hub, Options{
		Authorize: func(_ context.Context, id uuid.UUID, cert *x509.Certificate) error {
			if serials[id] != cert.SerialNumber.String() {
				return errors.New("unregistered certificate")
			}
			return nil
		},
		Relay: hub.Relay,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := ca.serve(t, h)

	// The endpoint, placed on machine a, and its model server there.
	w := domain.Workload{ID: uuid.New(), TenantID: a.TenantID, Name: "model", Kind: domain.KindEndpoint, State: domain.StateRunning,
		ImageID: "openai-endpoint", GPUClass: "apple-silicon-32gb", PlacedClass: "apple-silicon-32gb", GPUCount: 1, MachineID: a.ID,
		Driver: domain.DriverSim, Region: domain.RegionLocal, CreatedAt: testutil.T0, UpdatedAt: testutil.T0,
		Params: map[string]string{domain.ParamModelURI: "hf://org/model"}}
	apiToken, hash, err := credential.NewToken(service.TokenPrefix)
	if err != nil {
		t.Fatal(err)
	}
	vm := w
	vm.ID, vm.Name, vm.Kind, vm.ImageID, vm.GPUClass, vm.PlacedClass, vm.Params = uuid.New(), "box", domain.KindVM, "ubuntu-24.04", "cpu-2c-4g", "cpu-2c-4g", nil
	ticket, ticketHash, err := credential.NewToken("tat_")
	if err != nil {
		t.Fatal(err)
	}
	err = st.InTx(ctx, func(q store.Queries) error {
		if err := q.CreateWorkload(ctx, w); err != nil {
			return err
		}
		if err := q.CreateWorkload(ctx, vm); err != nil {
			return err
		}
		if err := q.CreateAccessTicket(ctx, domain.AccessTicket{Hash: ticketHash, TenantID: a.TenantID, WorkloadID: vm.ID, Subject: "o",
			ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
			return err
		}
		user := domain.User{ID: uuid.New(), TenantID: a.TenantID, Email: "admin@example.test", PasswordHash: "unused",
			Role: domain.RoleAdmin, CreatedAt: testutil.T0}
		if err := q.CreateUser(ctx, user); err != nil {
			return err
		}
		return q.CreateAPIToken(ctx, domain.APIToken{ID: uuid.New(), UserID: user.ID, Name: "laptop", Prefix: apiToken[:8],
			TokenHash: hash, CreatedAt: testutil.T0})
	})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "re")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	serve := func(name, says string) string {
		t.Helper()
		socket := filepath.Join(dir, name)
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+says+"-worker-token" {
				http.Error(w, "wrong token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"`+says+`"}]}`)
		})}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
		return socket
	}
	sockets := map[uuid.UUID]string{a.ID: serve("a.sock", "gpu-box"), b.ID: serve("b.sock", "hostile")}
	sshd := func(name, says string) string {
		t.Helper()
		socket := filepath.Join(dir, name)
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					_, _ = io.WriteString(c, says)
					_, _ = io.Copy(c, c)
					_ = c.Close()
				}()
			}
		}()
		return socket
	}
	sshds := map[uuid.UUID]string{a.ID: sshd("va.sock", "gpu-box"), b.ID: sshd("vb.sock", "hostile")}

	// Both machines' agents: a runs the endpoint and the VM; b claims it does too, with its own servers.
	runCtx, stop := context.WithCancel(ctx)
	var running []chan struct{}
	t.Cleanup(func() {
		stop()
		for _, done := range running {
			<-done
		}
	})
	for machine, cert := range map[uuid.UUID]tls.Certificate{a.ID: certA, b.ID: certB} {
		conn, err := NewConn(server.URL, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: ca.roots, Certificates: []tls.Certificate{cert}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		says := map[uuid.UUID]string{a.ID: "gpu-box", b.ID: "hostile"}[machine]
		ready := protocol.Status{ID: w.ID, State: protocol.StateReady,
			Access: &protocol.Access{Socket: sockets[machine], Token: says + "-worker-token"}}
		if _, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: &protocol.Inventory{AgentVersion: "relay-test",
			OS: "darwin", Arch: "arm64", CPUs: 11, MemoryMiB: 36 * 1024, UsableCPUs: 9, UsableMemoryMiB: 27 * 1024,
			Accelerators: []domain.Accelerator{{Kind: domain.AcceleratorApple, Model: "Apple M3 Pro", Count: 1, MemoryMiB: 36 * 1024}},
			Drivers:      []protocol.Driver{{Name: domain.DriverSim, Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple}}}},
			Statuses: []protocol.Status{ready, {ID: vm.ID, State: protocol.StateReady, Access: &protocol.Access{Socket: sshds[machine]}}}}); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		running = append(running, done)
		served := map[uuid.UUID]string{w.ID: sockets[machine], vm.ID: sshds[machine]}
		go func() {
			defer close(done)
			_ = conn.Relay(runCtx, func(id uuid.UUID) (string, bool) { s, ok := served[id]; return s, ok }, slog.New(slog.DiscardHandler))
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, _, ok := hub.Target(a.ID, w.ID); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("machine a's relay never connected")
		}
		time.Sleep(20 * time.Millisecond)
	}

	proxy := access.New(st, hub, slog.New(slog.DiscardHandler), nil).WithAPITokens(service.New(st, cat, nil))
	for range 3 { // a connection per request, each its own stream
		req := httptest.NewRequest(http.MethodGet, "http://w-"+w.ID.String()+".localhost/v1/models", nil)
		req.RemoteAddr = "127.0.0.1:40000" // a browser on the control plane's machine: the proxy listens on loopback
		req.Header.Set("Authorization", "Bearer "+apiToken)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != `{"data":[{"id":"gpu-box"}]}` {
			t.Fatalf("through the relay: %d %s; want machine a's model server, with its token", rec.Code, rec.Body)
		}
	}
	proxy.WaitForCounts()

	front := httptest.NewServer(proxy)
	defer front.Close()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, front.Listener.Addr().String())
	}}}
	ws, _, err := websocket.Dial(ctx, "http://w-"+vm.ID.String()+".localhost/_einsora/ssh", //nolint:bodyclose // Dial closes it
		&websocket.DialOptions{HTTPClient: hc, HTTPHeader: http.Header{"Authorization": {"Bearer " + ticket}}})
	if err != nil {
		t.Fatalf("SSH to machine a's VM: %v", err)
	}
	c := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	sent := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // more than the relay's window
	go func() { _, _ = c.Write(sent) }()
	got := make([]byte, len("gpu-box")+len(sent))
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, append([]byte("gpu-box"), sent...)) {
		t.Errorf("through the relay to the VM: %v, starting %q; want machine a's sshd, and 1 MiB back unchanged", err, got[:min(20, len(got))])
	}
}
