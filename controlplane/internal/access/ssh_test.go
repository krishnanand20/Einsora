package access_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

const banner = "SSH-2.0-test\r\n"

// sshFixture is the proxy over HTTP, and a VM of the fixture's team whose sshd says its banner and then
// echoes. gone gets a value each time one of its connections ends.
type sshFixture struct {
	sessionFixture
	vm   uuid.UUID
	url  string // the proxy's address
	gone chan struct{}
	logs *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func newSSHFixture(t *testing.T) sshFixture {
	t.Helper()
	f := sshFixture{sessionFixture: newSessionFixture(t), gone: make(chan struct{}, 2000), logs: &lockedBuffer{}}
	f.srv = access.New(f.st, f.targets, slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), f.clock.Now)
	f.proxy = f.srv
	f.vm = f.addVM(t)
	server := httptest.NewServer(f.srv)
	t.Cleanup(server.Close)
	f.url = strings.TrimPrefix(server.URL, "http://")
	return f
}

// addVM runs another VM, with an sshd of its own.
func (f sshFixture) addVM(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.change(t, func(q store.Queries) error {
		return q.CreateWorkload(context.Background(), domain.Workload{ID: id, TenantID: f.tenant, Name: "box-" + id.String()[:8], Kind: domain.KindVM,
			State: domain.StateRunning, ImageID: "ubuntu-24.04", GPUClass: "cpu-2c-4g", GPUCount: 1, CreatedBy: "t",
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Region: domain.RegionLocal})
	})
	dir, err := os.MkdirTemp("", "ts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "ssh.sock")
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
				_, _ = io.WriteString(c, banner)
				_, _ = io.Copy(c, c)
				_ = c.Close()
				f.gone <- struct{}{}
			}()
		}
	}()
	f.targets[id] = [2]string{socket, ""}
	return id
}

// ticketFor stores a ticket for workload id, asked for by user (uuid.Nil: no account).
func (f sshFixture) ticketFor(t *testing.T, id, user uuid.UUID) string {
	t.Helper()
	ticket, hash, _ := credential.NewToken("tat_")
	f.change(t, func(q store.Queries) error {
		return q.CreateAccessTicket(context.Background(), domain.AccessTicket{Hash: hash, TenantID: f.tenant, WorkloadID: id,
			Subject: "someone", UserID: user, ExpiresAt: f.clock.Now().Add(time.Minute)})
	})
	return ticket
}

// refusal is the proxy's answer when it doesn't connect.
type refusal struct {
	status int
	header http.Header
	body   []byte
}

// dial opens an SSH connection to id with the given headers, or returns the proxy's refusal.
func (f sshFixture) dial(t *testing.T, id uuid.UUID, header http.Header) (net.Conn, *refusal) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.url)
	}}}
	ws, resp, err := websocket.Dial(ctx, "http://"+f.host(id)+"/_einsora/ssh", &websocket.DialOptions{HTTPClient: hc, HTTPHeader: header}) //nolint:bodyclose // Dial closes it
	if err != nil {
		if resp == nil {
			t.Fatalf("connecting: %v", err)
		}
		b, _ := io.ReadAll(resp.Body) // Dial has closed the connection, and kept the start of the body
		return nil, &refusal{resp.StatusCode, resp.Header, b}
	}
	c := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	t.Cleanup(func() { _ = c.Close() })
	return c, nil
}

// connect opens an SSH connection to id for user, and reads the sshd's banner.
func (f sshFixture) connect(t *testing.T, id, user uuid.UUID) net.Conn {
	t.Helper()
	c, refused := f.dial(t, id, bearer(f.ticketFor(t, id, user)))
	if refused != nil {
		t.Fatalf("connecting: HTTP %d %s", refused.status, refused.body)
	}
	if got := read(t, c, len(banner)); got != banner {
		t.Fatalf("banner = %q", got)
	}
	return c
}

func bearer(ticket string) http.Header { return http.Header{"Authorization": {"Bearer " + ticket}} }

func read(t *testing.T, c net.Conn, n int) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("reading: %v", err)
	}
	_ = c.SetReadDeadline(time.Time{})
	return string(b)
}

func echoes(t *testing.T, c net.Conn) {
	t.Helper()
	if _, err := io.WriteString(c, "still here"); err != nil {
		t.Fatalf("writing: %v", err)
	}
	if got := read(t, c, 10); got != "still here" {
		t.Fatalf("echo = %q", got)
	}
}

// closed waits for the proxy to end c's VM side, and then c. The VM's comes first: a read deadline
// closes c itself, which would end the VM's side too.
func (f sshFixture) closed(t *testing.T, c net.Conn) {
	t.Helper()
	f.sshdDone(t)
	read := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, c); close(read) }()
	select {
	case <-read:
	case <-time.After(10 * time.Second):
		t.Fatal("the user's connection stayed open")
	}
}

func (f sshFixture) sshdDone(t *testing.T) {
	t.Helper()
	select {
	case <-f.gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection to the VM's sshd stayed open")
	}
}

// An SSH connection carries bytes both ways, whatever they are and however many; either end closing it
// ends the other. The log says who connected, and never the ticket.
func TestSSH(t *testing.T) {
	f := newSSHFixture(t)
	ticket := f.ticketFor(t, f.vm, f.ta.ID)
	c, refused := f.dial(t, f.vm, bearer(ticket))
	if refused != nil {
		t.Fatalf("connecting: HTTP %d %s", refused.status, refused.body)
	}
	if got := read(t, c, len(banner)); got != banner {
		t.Fatalf("banner = %q", got)
	}
	sent := make([]byte, 8<<20)
	_, _ = rand.Read(sent)
	go func() { _, _ = c.Write(sent) }()
	if got := read(t, c, len(sent)); got != string(sent) {
		t.Fatal("8 MiB came back changed")
	}
	_ = c.Close()
	f.sshdDone(t)
	if logs := f.logs.String(); !strings.Contains(logs, "ssh connected") || !strings.Contains(logs, "subject=someone") || strings.Contains(logs, ticket) {
		t.Errorf("logs = %s; want who connected, without the ticket", logs)
	}

	// The VM's side ends: the user's does too, once it has what sshd sent.
	host, socket := f.addVM(t), filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Skipf("no room for a socket path here: %v", err)
	}
	defer func() { _ = l.Close() }()
	f.targets[host] = [2]string{socket, ""}
	go func() {
		if c, err := l.Accept(); err == nil {
			_, _ = io.WriteString(c, "Too many authentication failures")
			_ = c.Close()
		}
	}()
	if c, refused = f.dial(t, host, bearer(f.ticketFor(t, host, f.ta.ID))); refused != nil {
		t.Fatalf("connecting: HTTP %d %s", refused.status, refused.body)
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if got, err := io.ReadAll(c); err != nil || string(got) != "Too many authentication failures" {
		t.Errorf("before the VM ended it: %q, %v", got, err)
	}
}

// What doesn't open a connection, and what it's told. A page on any site can make its visitor's browser
// open a WebSocket, so those are refused before their ticket is used.
func TestSSHRefusals(t *testing.T) {
	f := newSSHFixture(t)
	elsewhere := f.addVM(t)
	down := f.addVM(t)
	delete(f.targets, down)
	deaf := f.addVM(t)
	f.targets[deaf] = [2]string{filepath.Join(t.TempDir(), "nobody"), ""}
	with := func(ticket, name, value string) http.Header {
		h := bearer(ticket)
		h.Set(name, value)
		return h
	}
	good := f.ticketFor(t, f.vm, f.ta.ID)
	used := f.ticketFor(t, f.vm, f.ta.ID)
	if c, _ := f.dial(t, f.vm, bearer(used)); c == nil {
		t.Fatal("couldn't connect")
	}
	tests := []struct {
		name   string
		id     uuid.UUID
		header http.Header
		status int
		says   string
	}{
		{"a page on another site", f.vm, with(good, "Origin", "https://evil.example"), 403, "not from a web page"},
		{"a page on the VM's own host", f.vm, with(good, "Origin", "http://"+f.host(f.vm)), 403, "not from a web page"},
		{"a browser without an Origin", f.vm, with(good, "Sec-Fetch-Site", "same-origin"), 403, "not from a web page"},
		{"no ticket", f.vm, nil, 401, "needs a ticket"},
		{"a ticket that isn't one", f.vm, bearer("tat_guess"), 403, "used or has expired"},
		{"a used ticket", f.vm, bearer(used), 403, "used or has expired"},
		{"another VM's ticket", f.vm, bearer(f.ticketFor(t, elsewhere, f.ta.ID)), 403, "isn't for this VM"},
		{"a notebook's ticket, at a VM", f.vm, bearer(f.ticketFor(t, f.workload, f.ta.ID)), 403, "isn't for this VM"},
		{"a notebook", f.workload, bearer(f.ticketFor(t, f.workload, f.ta.ID)), 403, "isn't for this VM"},
		{"a VM its machine doesn't run", down, bearer(f.ticketFor(t, down, f.ta.ID)), 503, "can't be reached"},
		{"a VM that doesn't answer", deaf, bearer(f.ticketFor(t, deaf, f.ta.ID)), 503, "isn't answering"},
	}
	for _, tt := range tests {
		c, refused := f.dial(t, tt.id, tt.header)
		if c != nil {
			t.Errorf("%s: connected", tt.name)
			continue
		}
		var body struct {
			Error struct {
				Code, Message string
				RequestID     string `json:"request_id"`
			}
		}
		err := json.Unmarshal(refused.body, &body)
		if err != nil || refused.status != tt.status || !strings.Contains(body.Error.Message, tt.says) || body.Error.RequestID == "" ||
			refused.header.Get("X-Request-ID") != body.Error.RequestID {
			t.Errorf("%s: HTTP %d %+v, %v; want %d, saying %q", tt.name, refused.status, body.Error, err, tt.status, tt.says)
		}
	}

	expired := f.ticketFor(t, f.vm, f.ta.ID)
	f.clock.Advance(59 * time.Second)
	if c, _ := f.dial(t, f.vm, bearer(good)); c == nil {
		t.Error("the ticket the browser's page tried was used up by it")
	}
	f.clock.Advance(2 * time.Second)
	if c, refused := f.dial(t, f.vm, bearer(expired)); c != nil || refused.status != http.StatusForbidden {
		t.Error("an expired ticket opened a connection")
	}

	// A plain request, as from a proxy that doesn't pass WebSockets on, or a browser's address bar.
	fresh := f.ticketFor(t, f.vm, f.ta.ID)
	rec := f.do("GET", f.host(f.vm), "/_einsora/ssh", nil, map[string]string{"Authorization": "Bearer " + fresh})
	if rec.Code != http.StatusUpgradeRequired || rec.Header().Get("Upgrade") != "websocket" || !strings.Contains(rec.Body.String(), "doesn't pass WebSockets on") {
		t.Errorf("without an upgrade: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if c, _ := f.dial(t, f.vm, bearer(fresh)); c == nil {
		t.Error("a request that couldn't connect used up its ticket")
	}
}

// A VM's ticket doesn't open it as a notebook, and leaves no session behind.
func TestAVMDoesNotOpenInABrowser(t *testing.T) {
	f := newSSHFixture(t)
	rec := f.do("GET", f.host(f.vm), "/_einsora/open?ticket="+url.QueryEscape(f.ticketFor(t, f.vm, f.ta.ID)), nil, nil)
	if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 || !strings.Contains(rec.Body.String(), "einsora ssh") {
		t.Errorf("opening a VM: %d %s, cookies %v; want 403, saying to use einsora ssh", rec.Code, rec.Body, rec.Result().Cookies())
	}
}

// Over plain HTTP from another machine, the ticket would be readable: it's refused, unused (ADR-0036).
func TestSSHNeedsAPrivateConnection(t *testing.T) {
	f := newSSHFixture(t)
	f.srv.Serving("localhost", auth.Transport{})
	ticket := f.ticketFor(t, f.vm, f.ta.ID)
	r := httptest.NewRequest("GET", "http://"+f.host(f.vm)+"/_einsora/ssh", nil)
	r.RemoteAddr = "192.0.2.5:40000"
	r.Header = bearer(ticket)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "HTTPS") {
		t.Errorf("plain HTTP from another machine: %d %s; want 403", rec.Code, rec.Body)
	}
	if c, _ := f.dial(t, f.vm, bearer(ticket)); c == nil {
		t.Error("the refused request used up the ticket")
	}
}

// One VM has at most 32 connections, whoever opens them, and closing one makes room; another VM's
// aren't affected.
func TestSSHConnectionsPerVM(t *testing.T) {
	f := newSSHFixture(t)
	other := f.addVM(t)
	conns := make([]net.Conn, 32)
	for i := range conns {
		conns[i] = f.connect(t, f.vm, f.ta.ID)
	}
	c, refused := f.dial(t, f.vm, bearer(f.ticketFor(t, f.vm, f.ta.ID)))
	if c != nil || refused.status != http.StatusServiceUnavailable || !strings.Contains(string(refused.body), "too many SSH connections") {
		t.Fatalf("a 33rd connection to one VM: %+v; want 503 and why", refused)
	}
	f.connect(t, other, f.ta.ID)
	_ = conns[0].Close()
	f.sshdDone(t)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if c, _ := f.dial(t, f.vm, bearer(f.ticketFor(t, f.vm, f.ta.ID))); c != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closing a connection made no room for another")
		}
	}
	echoes(t, conns[1])
}

// A connection lasts for as long as its user may see the VM, and it stays on its machine: longer than
// a notebook's session, and not a check longer.
func TestSSHLastsAsLongAsItsAccess(t *testing.T) {
	ctx := context.Background()
	elsewhere := domain.Machine{ID: uuid.New(), Name: "elsewhere", Region: domain.RegionLocal, OS: "linux",
		Arch: "arm64", CPUs: 8, MemoryMiB: 16384, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}
	for name, end := range map[string]func(f sshFixture, q store.Queries) error{
		"the account is disabled": func(f sshFixture, q store.Queries) error {
			return q.SetUserDisabled(ctx, f.tenant, f.ta.ID, f.clock.Now())
		},
		"its user becomes a member, and it isn't theirs": func(f sshFixture, q store.Queries) error {
			return q.SetUserRole(ctx, f.tenant, f.ta.ID, domain.RoleMember)
		},
		"the VM moves to another machine": func(f sshFixture, q store.Queries) error {
			m := elsewhere
			m.TenantID = f.tenant
			if err := q.CreateMachine(ctx, m); err != nil {
				return err
			}
			return q.SetPlacement(ctx, f.vm, "cpu-2c-4g", m.ID, domain.DriverSim)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSSHFixture(t)
			c := f.connect(t, f.vm, f.ta.ID)
			f.clock.Advance(100 * time.Hour)
			f.srv.Recheck(ctx)
			echoes(t, c)
			f.change(t, func(q store.Queries) error { return end(f, q) })
			f.srv.Recheck(ctx)
			f.closed(t, c)
		})
	}
	t.Run("without an account to check, 12 hours", func(t *testing.T) {
		f := newSSHFixture(t)
		c := f.connect(t, f.vm, uuid.Nil)
		f.clock.Advance(12*time.Hour - time.Second)
		f.srv.Recheck(ctx)
		echoes(t, c)
		f.clock.Advance(time.Second)
		f.srv.Recheck(ctx)
		f.closed(t, c)
	})
}

// A VM whose sshd has stopped reading keeps nothing open once the session ends, or once it closes its
// own side: a write to it would otherwise wait for as long as it likes.
func TestSSHToAVMThatStopsReading(t *testing.T) {
	stuck := func(t *testing.T, f sshFixture) (vm net.Conn) {
		t.Helper()
		id := f.addVM(t)
		dir, err := os.MkdirTemp("", "ts")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		l, err := net.Listen("unix", filepath.Join(dir, "ssh.sock"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		f.targets[id] = [2]string{l.Addr().String(), ""}
		accepted := make(chan net.Conn, 1)
		go func() {
			if c, err := l.Accept(); err == nil {
				accepted <- c
			}
		}()
		user, refused := f.dial(t, id, bearer(f.ticketFor(t, id, f.ta.ID)))
		if refused != nil {
			t.Fatalf("connecting: HTTP %d %s", refused.status, refused.body)
		}
		vm = <-accepted
		t.Cleanup(func() { _ = vm.Close() })
		go func() { _, _ = io.Copy(io.Discard, user) }()
		go func() { _, _ = user.Write(make([]byte, 16<<20)) }() // more than every buffer on the way holds
		time.Sleep(200 * time.Millisecond)                      // the proxy is stuck writing by now
		return vm
	}
	ended := func(t *testing.T, f sshFixture) {
		t.Helper()
		for deadline := time.Now().Add(4 * time.Second); !strings.Contains(f.logs.String(), "ssh ended"); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the proxy was still waiting for the VM")
			}
		}
	}
	t.Run("its account is disabled", func(t *testing.T) {
		f := newSSHFixture(t)
		stuck(t, f)
		f.change(t, func(q store.Queries) error {
			return q.SetUserDisabled(context.Background(), f.tenant, f.ta.ID, f.clock.Now())
		})
		f.srv.Recheck(context.Background())
		ended(t, f)
	})
	t.Run("it closes its own side", func(t *testing.T) {
		f := newSSHFixture(t)
		_ = stuck(t, f).(*net.UnixConn).CloseWrite()
		ended(t, f)
	})
}

// A ticket is no use once its account is disabled or may no longer see the workload, however soon after
// it was given (a notebook's too).
func TestTicketsOfAccountsThatLostAccess(t *testing.T) {
	f := newSSHFixture(t)
	ctx := context.Background()
	for name, change := range map[string]func(q store.Queries) error{
		"disabled": func(q store.Queries) error { return q.SetUserDisabled(ctx, f.tenant, f.ta.ID, f.clock.Now()) },
		"a member now, and neither is theirs": func(q store.Queries) error {
			if err := q.SetUserDisabled(ctx, f.tenant, f.ta.ID, time.Time{}); err != nil {
				return err
			}
			return q.SetUserRole(ctx, f.tenant, f.ta.ID, domain.RoleMember)
		},
	} {
		vm, notebook := f.ticketFor(t, f.vm, f.ta.ID), f.ticketFor(t, f.workload, f.ta.ID)
		f.change(t, change)
		if c, refused := f.dial(t, f.vm, bearer(vm)); c != nil || refused.status != http.StatusForbidden {
			t.Errorf("%s: SSH opened", name)
		}
		rec := f.do("GET", f.host(f.workload), "/_einsora/open?ticket="+url.QueryEscape(notebook), nil, nil)
		if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: the notebook opened: %d", name, rec.Code)
		}
	}
	if c, refused := f.dial(t, f.vm, bearer(f.ticketFor(t, f.vm, uuid.New()))); c != nil || refused.status != http.StatusForbidden {
		t.Error("the ticket of an account that doesn't exist opened a connection")
	}
}
