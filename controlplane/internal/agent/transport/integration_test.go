package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/agents"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func TestHTTPSHubIsolationDesiredStateAndOutput(t *testing.T) {
	ctx := context.Background()
	st := testutil.SeededStore(t)
	cat := testutil.Catalog(t)
	a, err := agents.RegisterLocal(ctx, st, uuid.Nil, "internal", "remote-a", "darwin", "arm64", domain.RegionLocal, testutil.T0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := agents.RegisterLocal(ctx, st, uuid.Nil, "acme", "remote-b", "darwin", "arm64", domain.RegionLocal, testutil.T0)
	if err != nil {
		t.Fatal(err)
	}
	hub := agents.New(st, cat, agents.Options{AllowSim: true, PollTimeout: time.Millisecond}, slog.New(slog.DiscardHandler), nil)
	ca := newAuthority(t)
	certA, certB := ca.issue(t, a.ID, false), ca.issue(t, b.ID, false)
	type binding struct {
		tenant uuid.UUID
		serial string
	}
	bindings := map[uuid.UUID]binding{a.ID: {a.TenantID, certA.Leaf.SerialNumber.String()}, b.ID: {b.TenantID, certB.Leaf.SerialNumber.String()}}
	authorize := func(ctx context.Context, id uuid.UUID, cert *x509.Certificate) error {
		expected, ok := bindings[id]
		if !ok || expected.serial != cert.SerialNumber.String() {
			return errors.New("unregistered certificate")
		}
		return st.InTx(ctx, func(q store.Queries) error {
			m, err := q.GetMachine(ctx, expected.tenant, id)
			if err != nil {
				return err
			}
			if m.Region != domain.RegionLocal {
				return errors.New("wrong region")
			}
			return nil
		})
	}
	server := ca.serve(t, testHandler(t, hub, authorize))
	connect := func(cert tls.Certificate) *Conn {
		t.Helper()
		c, err := NewConn(server.URL, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: ca.roots, Certificates: []tls.Certificate{cert}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}
	connA, connB := connect(certA), connect(certB)
	inventory := func() *protocol.Inventory {
		return &protocol.Inventory{AgentVersion: "transport-test", OS: "darwin", Arch: "arm64", CPUs: 11, MemoryMiB: 36 * 1024, UsableCPUs: 9, UsableMemoryMiB: 27 * 1024, Accelerators: []domain.Accelerator{{Kind: domain.AcceleratorApple, Model: "Apple M3 Pro", Count: 1, MemoryMiB: 36 * 1024}}, Drivers: []protocol.Driver{{Name: domain.DriverSim, Accelerators: []domain.AcceleratorKind{domain.AcceleratorApple, domain.AcceleratorCPU}}}}
	}
	for _, c := range []*Conn{connA, connB} {
		if _, err := c.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Inventory: inventory()}); err != nil {
			t.Fatal(err)
		}
	}
	svc := service.New(st, cat, nil)
	w, err := svc.CreateWorkload(ctx, testutil.Internal, service.CreateWorkloadInput{Name: "remote-notebook", Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-8g", GPUCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	err = st.InTx(ctx, func(q store.Queries) error {
		if err := q.SetPlacement(ctx, w.ID, w.GPUClass, a.ID, domain.DriverSim); err != nil {
			return err
		}
		var err error
		w, err = q.GetWorkload(ctx, a.TenantID, w.ID)
		if err != nil {
			return err
		}
		return service.Transition(ctx, q, &w, domain.StateProvisioning, "admitted on its registered machine", testutil.T0)
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err := connA.Sync(ctx, protocol.SyncRequest{Version: protocol.Version})
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Workloads) != 1 || want.Workloads[0].ID != w.ID || want.Workloads[0].Mode != protocol.ModeRun || want.Workloads[0].Accelerator != domain.AcceleratorCPU {
		t.Fatalf("wrong remote desired state: %+v", want)
	}
	other, err := connB.Sync(ctx, protocol.SyncRequest{Version: protocol.Version})
	if err != nil || len(other.Workloads) != 0 {
		t.Fatalf("another machine received desired state: %+v %v", other, err)
	}
	// A remote machine's workload is reached only through its relay (ADR-0035), never at the socket
	// its agent names: without a relay connected, it isn't reachable at all.
	_, err = connA.Sync(ctx, protocol.SyncRequest{Version: protocol.Version, Generation: want.Generation, Applied: want.Generation, Statuses: []protocol.Status{{ID: w.ID, Attempt: w.Attempt, State: protocol.StateReady, Access: &protocol.Access{Socket: "/tmp/remote-private/server.sock", Token: "fixture-worker-token"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := hub.Target(a.ID, w.ID); ok {
		t.Fatal("a remote machine's workload was reachable without its relay")
	}
	if _, _, ok := hub.Target(b.ID, w.ID); ok {
		t.Fatal("a workload was reachable through a machine it isn't placed on")
	}
	fixtureValue := strings.Repeat("f", 16)
	piece := protocol.OutputRequest{Version: protocol.Version, Chunks: []protocol.OutputChunk{{ID: w.ID, Stream: domain.StreamStdout, Source: "remote-source", Data: []byte("https://example.test/?token=" + fixtureValue + "\n")}}}
	ignored, err := connB.Output(ctx, piece)
	if err != nil || len(ignored.Streams) != 1 || !ignored.Streams[0].Ignored {
		t.Fatalf("another machine wrote workload output: %+v %v", ignored, err)
	}
	accepted, err := connA.Output(ctx, piece)
	if err != nil || len(accepted.Streams) != 1 || accepted.Streams[0].Ignored {
		t.Fatalf("owner machine output refused: %+v %v", accepted, err)
	}
	// Resending an acknowledged chunk over HTTPS is still idempotent in the store.
	if _, err := connA.Output(ctx, piece); err != nil {
		t.Fatal(err)
	}
	output, err := svc.WorkloadOutput(ctx, testutil.Internal, w.ID, 0, 100)
	if err != nil || len(output.Chunks) != 1 || strings.Contains(output.Chunks[0].Text, fixtureValue) || !strings.Contains(output.Chunks[0].Text, "REDACTED") {
		t.Fatalf("remote output redaction/idempotency failed: %+v %v", output, err)
	}
	if _, err := svc.WorkloadOutput(ctx, testutil.Acme, w.ID, 0, 100); !domain.IsNotFound(err) {
		t.Fatal("remote output crossed tenant boundary", err)
	}
	// A certificate signed by the trusted CA still needs a current registered binding.
	unregistered := connect(ca.issue(t, uuid.New(), false))
	_, err = unregistered.Sync(ctx, protocol.SyncRequest{Version: protocol.Version})
	var remote *Error
	if !errors.As(err, &remote) || remote.Status != 403 {
		t.Fatal("CA signature bypassed machine registration", err)
	}
}
