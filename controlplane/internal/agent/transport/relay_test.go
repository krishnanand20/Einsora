package transport

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// relayFixture is a control plane's agent listener with the relay on, and a machine's agent keeping
// its relay connected, with three workloads, each on its own socket: an HTTP server, a raw echo, and a
// deaf one, which accepts connections and never reads or closes them.
type relayFixture struct {
	machine, web, echo, deaf uuid.UUID
	relays                   chan protocol.Relay
	revoked                  *atomic.Bool
	handler                  *handler
	conn                     *Conn
}

func newRelayFixture(t *testing.T) relayFixture {
	t.Helper()
	a := newAuthority(t)
	f := relayFixture{machine: uuid.New(), web: uuid.New(), echo: uuid.New(), deaf: uuid.New(), relays: make(chan protocol.Relay, 4), revoked: new(atomic.Bool)}
	dir, err := os.MkdirTemp("", "tr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockets := map[uuid.UUID]string{f.web: filepath.Join(dir, "web.sock"), f.echo: filepath.Join(dir, "echo.sock"), f.deaf: filepath.Join(dir, "deaf.sock")}
	web, err := net.Listen("unix", sockets[f.web])
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello from "+r.URL.Path+" with "+r.Header.Get("Authorization"))
	})}
	go func() { _ = server.Serve(web) }()
	t.Cleanup(func() { _ = server.Close() })
	echo, err := net.Listen("unix", sockets[f.echo])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	deaf, err := net.Listen("unix", sockets[f.deaf])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = deaf.Close() })
	go func() {
		var held []net.Conn // until the test ends
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := deaf.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()

	h, err := NewHandler(&stubBackend{}, Options{
		Authorize: func(context.Context, uuid.UUID, *x509.Certificate) error {
			if f.revoked.Load() {
				return errors.New("revoked")
			}
			return nil
		},
		Relay: func(id uuid.UUID, r protocol.Relay) {
			if id == f.machine {
				f.relays <- r
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.handler = h.(*handler)
	f.handler.relayEach = 50 * time.Millisecond
	f.handler.relayMin = 50 * time.Millisecond // so the agent reconnects promptly
	srv := a.serve(t, h)
	f.conn, err = NewConn(srv.URL, a.client(t, f.machine))
	if err != nil {
		t.Fatal(err)
	}
	f.conn.relayMin = f.handler.relayMin
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.conn.Relay(ctx, func(id uuid.UUID) (string, bool) { s, ok := sockets[id]; return s, ok }, slog.New(slog.DiscardHandler))
	}()
	t.Cleanup(func() { cancel(); <-done })
	return f
}

func (f relayFixture) next(t *testing.T) protocol.Relay {
	t.Helper()
	select {
	case r := <-f.relays:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the agent's relay didn't connect")
		return nil
	}
}

// A machine's relay (ADR-0035) reaches the workloads it names on its machine, both ways at once,
// and nothing else; it ends when the machine's certificate or registration does, and the agent
// connects again once it's valid.
func TestRelayReachesOnlyItsMachinesReadyWorkloads(t *testing.T) {
	f := newRelayFixture(t)
	relay := f.next(t)
	ctx := context.Background()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return relay.Dial(ctx, f.web) }}}
	resp, err := client.Get("http://localhost/api/status")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hello from /api/status with " {
		t.Errorf("through the relay: %d %q", resp.StatusCode, body)
	}

	// Both ways at once, as a WebSocket is.
	c, err := relay.Dial(ctx, f.echo)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"ping", "pong", strings.Repeat("x", 100<<10)} {
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(c, got); err != nil || string(got) != msg {
			t.Fatalf("echo of %d bytes: %v", len(msg), err)
		}
	}
	_ = c.Close()

	if _, err := relay.Dial(ctx, uuid.New()); err == nil {
		t.Error("the relay reached a workload its machine doesn't run")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := relay.Dial(canceled, f.web); err == nil {
		t.Error("a canceled dial succeeded")
	}

	// Revoked: the tunnel ends, and so does a connection through it.
	open, err := relay.Dial(ctx, f.echo)
	if err != nil {
		t.Fatal(err)
	}
	f.revoked.Store(true)
	select {
	case <-relay.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a revoked machine's relay stayed open")
	}
	ended := make(chan struct{})
	go func() { _, _ = io.ReadAll(open); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("a connection through a revoked machine's relay stayed open")
	}
	if _, err := relay.Dial(ctx, f.web); err == nil {
		t.Error("dialed through an ended relay")
	}
	// Valid again: the agent connects again by itself.
	f.revoked.Store(false)
	again := f.next(t)
	if c, err := again.Dial(ctx, f.echo); err != nil {
		t.Errorf("after reconnecting: %v", err)
	} else {
		_ = c.Close()
	}
}

// A workload that never closes its connections, and one that never reads them either, can't use up its
// machine's relay: a stream the control plane has closed is over (a VM's owner decides what its sshd
// does; ADR-0046).
func TestRelayStreamsEndWhateverTheWorkloadDoes(t *testing.T) {
	f := newRelayFixture(t)
	relay := f.next(t)
	for name, sent := range map[string][]byte{"nothing sent": nil, "more sent than it reads": make([]byte, 256<<10)} {
		for i := range relayStreams + 20 {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			c, err := relay.Dial(ctx, f.deaf)
			cancel()
			if err != nil {
				t.Fatalf("%s: connection %d, after closing the others: %v", name, i+1, err)
			}
			if len(sent) > 0 {
				wrote := make(chan struct{})
				go func() { defer close(wrote); _, _ = c.Write(sent) }()
				select {
				case <-wrote:
				case <-time.After(5 * time.Millisecond): // it's waiting for the workload
				}
			}
			_ = c.Close()
		}
	}
}

// The relay route accepts only an upgrade to the relay, and only where the relay is on.
func TestRelayRouteRefusesAnythingElse(t *testing.T) {
	a := newAuthority(t)
	machine := uuid.New()
	off := a.serve(t, testHandler(t, &stubBackend{}, allow))
	conn, err := NewConn(off.URL, a.client(t, machine))
	if err != nil {
		t.Fatal(err)
	}
	var e *Error
	if _, err := conn.dialRelay(context.Background()); !errors.As(err, &e) || e.Status != http.StatusNotFound {
		t.Errorf("a relay where it's off: %v; want 404", err)
	}
	h, err := NewHandler(&stubBackend{}, Options{Authorize: allow, Relay: func(uuid.UUID, protocol.Relay) { t.Error("a relay was set up") }})
	if err != nil {
		t.Fatal(err)
	}
	on := a.serve(t, h)
	tlsConfig := a.client(t, machine)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}
	for _, header := range []http.Header{{}, {"Connection": {"Upgrade"}, "Upgrade": {"websocket"}}} {
		req, _ := http.NewRequest(http.MethodPost, on.URL+relayPath, nil)
		for k, v := range header {
			req.Header[k] = v
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST %s with %v: %d; want 400", relayPath, header, resp.StatusCode)
		}
	}
}

// Setting up a relay has its own room per machine (ADR-0035): two at once, and a third is told to
// wait, without taking the room the machine's syncs and output need.
func TestRelaySetupHasItsOwnRoomPerMachine(t *testing.T) {
	a := newAuthority(t)
	machine := uuid.New()
	var hold atomic.Bool
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	h, err := NewHandler(&stubBackend{}, Options{
		Authorize: func(ctx context.Context, _ uuid.UUID, _ *x509.Certificate) error {
			if hold.Load() {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
		Relay: func(_ uuid.UUID, r protocol.Relay) { _ = r.Close() },
	})
	if err != nil {
		t.Fatal(err)
	}
	h.(*handler).relayMin = 0 // two set-ups at once, both let through: this is about room, not how often
	conn, err := NewConn(a.serve(t, h).URL, a.client(t, machine))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	ctx := context.Background()

	hold.Store(true)
	results := make(chan error, 2)
	for range 2 {
		go func() {
			c, err := conn.dialRelay(ctx)
			if err == nil {
				_ = c.Close()
			}
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("two relay set-ups didn't both start")
		}
	}
	hold.Store(false)
	var e *Error
	if _, err := conn.dialRelay(ctx); !errors.As(err, &e) || e.Status != http.StatusTooManyRequests {
		t.Errorf("a third relay set-up at once: %v; want 429", err)
	}
	if _, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version}); err != nil {
		t.Errorf("relay set-ups took the room for syncs: %v", err)
	}
	if _, err := conn.Output(ctx, protocol.OutputRequest{Version: protocol.Version}); err != nil {
		t.Errorf("relay set-ups took the room for output: %v", err)
	}
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Errorf("a relay set-up, once let through: %v", err)
		}
	}
}

// A machine sets up its relay at most once per relayMinInterval (ADR-0035): a sooner one is told when
// to come back, before its certificate is checked against the store, and other machines aren't held
// up. Only a set-up that passed authorization counts, so a revoked certificate for the machine can't
// hold off its relay.
func TestRelaySetUpAtMostOncePerInterval(t *testing.T) {
	a := newAuthority(t)
	machine, other := uuid.New(), uuid.New()
	clock := testutil.NewClock(time.Now())
	var checks atomic.Int64
	var revoked atomic.Bool
	h, err := NewHandler(&stubBackend{}, Options{
		Authorize: func(_ context.Context, id uuid.UUID, _ *x509.Certificate) error {
			checks.Add(1)
			if id == machine && revoked.Load() {
				return errors.New("revoked")
			}
			return nil
		},
		Relay: func(_ uuid.UUID, r protocol.Relay) { _ = r.Close() },
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	base := a.serve(t, h).URL
	conns := map[uuid.UUID]*Conn{}
	for _, id := range []uuid.UUID{machine, other} {
		c, err := NewConn(base, a.client(t, id))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		conns[id] = c
	}
	ctx := context.Background()
	relay := func(id uuid.UUID) error {
		t.Helper()
		c, err := conns[id].dialRelay(ctx)
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	tooSoon := func(err error, want time.Duration) bool {
		var e *Error
		return errors.As(err, &e) && e.Status == http.StatusTooManyRequests && e.RetryAfter == want
	}

	if err := relay(machine); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	before := checks.Load()
	if err := relay(machine); !tooSoon(err, 4*time.Second) {
		t.Errorf("a second set-up a second later: %v; want 429, back in 4s", err)
	}
	if checks.Load() != before {
		t.Error("a set-up refused as too soon was checked against the store first")
	}
	if err := relay(other); err != nil {
		t.Errorf("another machine was held up: %v", err)
	}
	clock.Advance(4 * time.Second)
	if err := relay(machine); err != nil {
		t.Errorf("once the interval passed: %v", err)
	}

	clock.Advance(relayMinInterval)
	revoked.Store(true)
	var e *Error
	if err := relay(machine); !errors.As(err, &e) || e.Status != http.StatusForbidden {
		t.Fatalf("a revoked certificate: %v; want 403", err)
	}
	revoked.Store(false)
	if err := relay(machine); err != nil {
		t.Errorf("after a refused certificate's attempt: %v; it shouldn't have counted", err)
	}
}

// An agent waits its backoff before connecting its relay again, but never sooner than the control
// plane allows after its last connection, nor sooner than it was told to (up to a minute).
func TestRelayDelay(t *testing.T) {
	forever := time.Duration(1<<63 - 1)
	for name, tc := range map[string]struct {
		jittered, since, asked, want time.Duration
	}{
		"after a relay that lasted":        {700 * time.Millisecond, 2 * time.Minute, 0, 700 * time.Millisecond},
		"never connected":                  {700 * time.Millisecond, forever, 0, 700 * time.Millisecond},
		"dropped a second after it opened": {700 * time.Millisecond, time.Second, 0, 4 * time.Second},
		"told to wait":                     {700 * time.Millisecond, forever, 3 * time.Second, 3 * time.Second},
		"told to wait too long":            {700 * time.Millisecond, forever, time.Hour, relayLongest},
		"backed off further":               {40 * time.Second, time.Second, 3 * time.Second, 40 * time.Second},
	} {
		if got := relayDelay(tc.jittered, tc.since, relayMinInterval, tc.asked); got != tc.want {
			t.Errorf("%s: %s; want %s", name, got, tc.want)
		}
	}
}
