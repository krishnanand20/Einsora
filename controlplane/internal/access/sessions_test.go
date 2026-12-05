package access_test

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// sessionFixture is the fixture's proxy on a manual clock, with an admin of the workload's team.
type sessionFixture struct {
	fixture
	clock *testutil.Clock
	srv   *access.Server
	ta    domain.User
}

func newSessionFixture(t *testing.T) sessionFixture {
	t.Helper()
	f := newFixture(t)
	clock := testutil.NewClock(time.Now().UTC())
	srv := access.New(f.st, f.targets, slog.New(slog.DiscardHandler), clock.Now)
	f.proxy = srv
	ta := domain.User{ID: uuid.New(), TenantID: f.tenant, Email: "ta@example.com", PasswordHash: "unused", Role: domain.RoleAdmin, CreatedAt: testutil.T0}
	if err := f.st.InTx(context.Background(), func(q store.Queries) error { return q.CreateUser(context.Background(), ta) }); err != nil {
		t.Fatal(err)
	}
	return sessionFixture{fixture: f, clock: clock, srv: srv, ta: ta}
}

// open opens the workload with a ticket for user (uuid.Nil: no account) and returns the session.
func (f sessionFixture) open(t *testing.T, user uuid.UUID) *http.Cookie {
	t.Helper()
	ticket, hash, _ := credential.NewToken("tat_")
	ctx := context.Background()
	if err := f.st.InTx(ctx, func(q store.Queries) error {
		return q.CreateAccessTicket(ctx, domain.AccessTicket{Hash: hash, TenantID: f.tenant, WorkloadID: f.workload,
			Subject: "someone", UserID: user, ExpiresAt: f.clock.Now().Add(time.Minute)})
	}); err != nil {
		t.Fatal(err)
	}
	rec := f.do("GET", f.host(f.workload), "/_einsora/open?ticket="+url.QueryEscape(ticket), nil, nil)
	if rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("open: %d %s", rec.Code, rec.Body)
	}
	return rec.Result().Cookies()[0]
}

func (f sessionFixture) get(session *http.Cookie) int {
	return f.do("GET", f.host(f.workload), "/lab", session, nil).Code
}

func (f sessionFixture) change(t *testing.T, fn func(q store.Queries) error) {
	t.Helper()
	if err := f.st.InTx(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

// A session ends, within the recheck interval, once its account is disabled or may no longer see
// the workload; until then it's trusted between checks.
func TestSessionsEndWithTheirAccount(t *testing.T) {
	ctx := context.Background()
	for name, revoke := range map[string]func(sessionFixture) func(store.Queries) error{
		"disabled": func(f sessionFixture) func(store.Queries) error {
			return func(q store.Queries) error { return q.SetUserDisabled(ctx, f.tenant, f.ta.ID, f.clock.Now()) }
		},
		"demoted to a member, and the workload isn't theirs": func(f sessionFixture) func(store.Queries) error {
			return func(q store.Queries) error { return q.SetUserRole(ctx, f.tenant, f.ta.ID, domain.RoleMember) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSessionFixture(t)
			session := f.open(t, f.ta.ID)
			if code := f.get(session); code != http.StatusOK {
				t.Fatalf("an open session: %d", code)
			}
			f.change(t, revoke(f))
			if code := f.get(session); code != http.StatusOK {
				t.Errorf("within the recheck interval: %d; want still open", code)
			}
			f.clock.Advance(11 * time.Second)
			rec := f.do("GET", f.host(f.workload), "/lab", session, nil)
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "access to this workload has ended") {
				t.Errorf("after the recheck: %d %s; want ended", rec.Code, rec.Body)
			}
			// It stays ended, even if the account is restored: it opens again from the dashboard.
			f.change(t, func(q store.Queries) error {
				if err := q.SetUserDisabled(ctx, f.tenant, f.ta.ID, time.Time{}); err != nil {
					return err
				}
				return q.SetUserRole(ctx, f.tenant, f.ta.ID, domain.RoleAdmin)
			})
			if code := f.get(session); code != http.StatusUnauthorized {
				t.Errorf("after restoring the account: %d; want the ended session to stay ended", code)
			}
		})
	}
}

// One Recheck ends every session of an account that was disabled, however many it has.
func TestRecheckEndsEverySessionOfTheAccount(t *testing.T) {
	f := newSessionFixture(t)
	first, second := f.open(t, f.ta.ID), f.open(t, f.ta.ID)
	f.change(t, func(q store.Queries) error {
		return q.SetUserDisabled(context.Background(), f.tenant, f.ta.ID, f.clock.Now())
	})
	f.srv.Recheck(context.Background())
	for i, s := range []*http.Cookie{first, second} {
		if code := f.get(s); code != http.StatusUnauthorized {
			t.Errorf("session %d after Recheck: %d; want ended", i+1, code)
		}
	}
}

// A session is for the machine its workload ran on when it opened (ADR-0035): once the store places
// the workload on another machine, the session ends at its next check, even if the server there
// takes the same token. A session opened after the move is for the new machine, and stays open.
func TestSessionsEndWhenTheWorkloadMovesMachine(t *testing.T) {
	ctx := context.Background()
	f := newSessionFixture(t)
	before := f.open(t, f.ta.ID)
	if code := f.get(before); code != http.StatusOK {
		t.Fatalf("an open session: %d", code)
	}
	other := domain.Machine{ID: uuid.New(), TenantID: f.tenant, Name: "elsewhere", Region: domain.RegionLocal, OS: "darwin",
		Arch: "arm64", CPUs: 8, MemoryMiB: 16384, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}
	f.change(t, func(q store.Queries) error {
		if err := q.CreateMachine(ctx, other); err != nil {
			return err
		}
		return q.SetPlacement(ctx, f.workload, "cpu-2c-8g", other.ID, domain.DriverSim)
	})
	f.clock.Advance(11 * time.Second)
	rec := f.do("GET", f.host(f.workload), "/lab", before, nil)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "access to this workload has ended") {
		t.Errorf("a session from before the move, after its check: %d %s; want ended", rec.Code, rec.Body)
	}
	after := f.open(t, f.ta.ID)
	f.srv.Recheck(ctx)
	if code := f.get(after); code != http.StatusOK {
		t.Errorf("a session opened on the new machine, after Recheck: %d; want still open", code)
	}
}

// Recheck closes a kernel's WebSocket when its session's account is disabled.
func TestRecheckClosesOpenConnections(t *testing.T) {
	f := newSessionFixture(t)
	session := f.open(t, f.ta.ID)
	server := httptest.NewServer(f.srv)
	defer server.Close()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(server.URL, "http://"), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://"+f.host(f.workload)+"/api/kernels/k/channels", nil)
	req.AddCookie(session)
	req.Header.Set("Origin", "http://"+req.Host)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: HTTP %d", resp.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != "ping" {
		t.Fatalf("echo = %q, %v", got, err)
	}

	f.srv.Recheck(context.Background()) // still allowed: nothing ends
	if _, err := io.WriteString(conn, "pong"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != "pong" {
		t.Fatalf("after a recheck that passed: %q, %v", got, err)
	}

	f.change(t, func(q store.Queries) error {
		return q.SetUserDisabled(context.Background(), f.tenant, f.ta.ID, f.clock.Now())
	})
	f.srv.Recheck(context.Background())
	if _, err := reader.ReadByte(); err == nil {
		t.Error("the kernel connection is still open after its account was disabled")
	}
	if code := f.get(session); code != http.StatusUnauthorized {
		t.Errorf("the session after Recheck: %d; want ended", code)
	}
}

// A session opened without an account (dev, OIDC) has nothing to recheck; it ends when it expires.
func TestSessionsWithoutAnAccountExpire(t *testing.T) {
	f := newSessionFixture(t)
	session := f.open(t, uuid.Nil)
	f.clock.Advance(time.Hour)
	f.srv.Recheck(context.Background())
	if code := f.get(session); code != http.StatusOK {
		t.Errorf("an hour later: %d; want open", code)
	}
	f.clock.Advance(12 * time.Hour)
	f.srv.Recheck(context.Background())
	f.clock.Advance(-12 * time.Hour) // back within its life: Recheck ended it, not the clock
	if code := f.get(session); code != http.StatusUnauthorized {
		t.Errorf("after it expired and Recheck ran: %d; want ended", code)
	}
}
