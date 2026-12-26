package access

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// How many SSH connections one VM, one machine's VMs, one team, and the proxy may have at once; closing
// one makes room. One's session can't be used as a notebook's cookie.
func TestSSHConnectionLimits(t *testing.T) {
	s := New(nil, nil, slog.New(slog.DiscardHandler), nil)
	open := func(tenant, machine, vm uuid.UUID) (string, string) {
		return s.startSSH(domain.AccessTicket{TenantID: tenant, UserID: uuid.New()}, domain.Workload{ID: vm, MachineID: machine})
	}
	fill := func(what string, n int, next func(i int) (tenant, machine, vm uuid.UUID), refusal string) (first string) {
		t.Helper()
		for i := range n {
			key, why := open(next(i))
			if key == "" {
				t.Fatalf("%s: connection %d of %d: %s", what, i+1, n, why)
			}
			if first == "" {
				first = key
			}
		}
		if key, why := open(next(n)); key != "" || !strings.Contains(why, refusal) {
			t.Errorf("%s: connection %d: %q; want it refused with %q", what, n+1, why, refusal)
		}
		return first
	}
	team, machine, vm := uuid.New(), uuid.New(), uuid.New()
	first := fill("one VM", maxSSHPerVM, func(int) (uuid.UUID, uuid.UUID, uuid.UUID) { return team, machine, vm }, "this VM has too many")
	fill("one machine", maxSSHPerMachine-maxSSHPerVM, func(int) (uuid.UUID, uuid.UUID, uuid.UUID) { return team, machine, uuid.New() }, "machine have too many")
	fill("one team", maxSSHPerTeam-maxSSHPerMachine, func(int) (uuid.UUID, uuid.UUID, uuid.UUID) { return team, uuid.New(), uuid.New() }, "your team has too many")
	fill("the proxy", maxSSH-maxSSHPerTeam, func(int) (uuid.UUID, uuid.UUID, uuid.UUID) { return uuid.New(), uuid.New(), uuid.New() }, "too many SSH connections are open")
	s.end(first, "it closed")
	if key, why := open(team, machine, vm); key == "" {
		t.Errorf("after one closed: %s", why)
	}

	value, hash, err := credential.NewToken("")
	if err != nil {
		t.Fatal(err)
	}
	s.sessions[hash] = &session{workload: vm, ssh: true}
	r := httptest.NewRequest(http.MethodGet, "http://w-"+vm.String()+".localhost/", nil)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: value})
	if _, _, ok := s.session(r, vm); ok {
		t.Error("an SSH connection's session counted as a browser's")
	}
}

// A user who goes away without a word, while their VM has stopped reading, is noticed: nothing is
// reading their connection then, but the next message to keep it alive fails.
func TestSSHUserGoneWhileTheVMIsStuck(t *testing.T) {
	ended := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		sshd, vm := net.Pipe() // vm never reads, and stays open
		defer func() { _ = vm.Close() }()
		joinSSH(context.Background(), ws, sshd, 20*time.Millisecond)
	}))
	defer server.Close()
	ws, _, err := websocket.Dial(context.Background(), server.URL, nil) //nolint:bodyclose // Dial closes it
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(context.Background(), websocket.MessageBinary, []byte("typed ahead")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	_ = ws.CloseNow()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("the proxy went on waiting for the VM")
	}
}

// An idle connection says something at every interval, without the other end seeing a byte of it, or
// having to answer: a user who pauses their terminal for a while keeps their session.
func TestKeepAlive(t *testing.T) {
	frames := make(chan int, 1000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		for { // each message, empty ones too, which a net.Conn's reader would never show
			_, b, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			frames <- len(b)
		}
	}))
	defer server.Close()
	ws, _, err := websocket.Dial(context.Background(), server.URL, nil) //nolint:bodyclose // Dial closes it
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	c := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); keepAlive(ctx, c, 5*time.Millisecond) }()
	for range 3 {
		select {
		case n := <-frames:
			if n != 0 {
				t.Fatalf("a message of %d bytes nobody wrote", n)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("an idle connection said nothing")
		}
	}
	stop()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("it went on after the connection was done")
	}
}
