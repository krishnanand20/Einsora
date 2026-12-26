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
	"os"
	"path/filepath"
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

// targets is the agent backend's view: workload → its server's socket and token, which a VM's sshd
// doesn't have.
type targets map[uuid.UUID][2]string

func (t targets) Target(_, id uuid.UUID) (string, func(context.Context) (net.Conn, error), bool) {
	v := t[id]
	return v[1], dialUnix(v[0]), v[1] != ""
}

func (t targets) SSH(_, id uuid.UUID) (func(context.Context) (net.Conn, error), bool) {
	v, ok := t[id]
	return dialUnix(v[0]), ok && v[1] == ""
}

func dialUnix(socket string) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "unix", socket) }
}

type fixture struct {
	proxy    http.Handler
	st       store.Store
	workload uuid.UUID
	tenant   uuid.UUID
	targets  targets
	seen     chan *http.Request // what the workload's server received
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	st := testutil.SeededStore(t)
	ctx := context.Background()
	f := fixture{st: st, workload: uuid.New(), seen: make(chan *http.Request, 10)}
	// The workload's server listens on a Unix socket, at a short path: macOS allows 104 bytes.
	dir, err := os.MkdirTemp("", "ta")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "jupyter.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen <- r.Clone(context.Background())
		if strings.HasSuffix(r.URL.Path, "/channels") {
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				http.Error(w, "upgrade failed", http.StatusInternalServerError)
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = rw.Flush()
			_, _ = io.Copy(conn, rw)
			return
		}
		if r.URL.Path == "/v1/chat/completions" { // a model server's answers, for counting (ADR-0033)
			switch r.Header.Get("X-Test-Reply") {
			case "stream", "stream-without-usage":
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")
				if r.Header.Get("X-Test-Reply") == "stream" {
					_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\n")
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			case "busy":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"message":"busy"}}`)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Hi"}}],"usage":{"prompt_tokens":12,"completion_tokens":5}}`)
			}
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "einsora_access", Value: "planted"})
		w.Header().Add("Set-Cookie", "einsora_access =planted-with-a-space; Path=/")  // a browser trims the name
		w.Header().Add("Set-Cookie", "everywhere=1; Domain=localhost; Path=/")        // for every workload's host
		w.Header().Add("Set-Cookie", "__Host-einsora_access=planted; Path=/; Secure") // the proxy's, over HTTPS (ADR-0036)
		w.Header().Add("Set-Cookie", "__host-EINSORA_access=planted; Path=/; Secure") // in another case
		http.SetCookie(w, &http.Cookie{Name: "_xsrf", Value: "jupyter-own"})
		w.Header().Set("X-Ratelimit-Limit-Requests", "999") // a server's own: the gateway's replace it (ADR-0034)
		_, _ = io.WriteString(w, "jupyter")
	}))
	upstream.Listener = l
	upstream.Start()
	t.Cleanup(upstream.Close)
	err = st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "internal")
		if err != nil {
			return err
		}
		f.tenant = tn.ID
		return q.CreateWorkload(ctx, domain.Workload{ID: f.workload, TenantID: tn.ID, Name: "nb", Kind: domain.KindNotebook,
			State: domain.StateRunning, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-8g", GPUCount: 1, CreatedBy: "t",
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Region: domain.RegionLocal})
	})
	if err != nil {
		t.Fatal(err)
	}
	f.targets = targets{f.workload: {socket, "jupyter-token"}}
	f.proxy = access.New(st, f.targets, slog.New(slog.DiscardHandler), nil)
	return f
}

// ticket stores a ticket for the fixture's workload and returns it.
func (f fixture) ticket(t *testing.T) string {
	t.Helper()
	ticket, hash, _ := credential.NewToken("tat_")
	ctx := context.Background()
	if err := f.st.InTx(ctx, func(q store.Queries) error {
		return q.CreateAccessTicket(ctx, domain.AccessTicket{Hash: hash, TenantID: f.tenant, WorkloadID: f.workload,
			Subject: "owner", ExpiresAt: time.Now().Add(time.Minute)})
	}); err != nil {
		t.Fatal(err)
	}
	return ticket
}

func (f fixture) host(id uuid.UUID) string { return "w-" + id.String() + ".localhost:8090" }

// fromThisMachine is a browser's address on the proxy's machine: without EINSORA_ACCESS_URL, the
// proxy listens on loopback only, so every request comes from there.
const fromThisMachine = "127.0.0.1:40000"

func (f fixture) do(method, host, path string, cookie *http.Cookie, header map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+host+path, nil)
	r.RemoteAddr = fromThisMachine
	if cookie != nil {
		r.AddCookie(cookie)
	}
	for k, v := range header {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.proxy.ServeHTTP(rec, r)
	return rec
}

func TestOpeningAWorkload(t *testing.T) {
	f := newFixture(t)
	host := f.host(f.workload)
	if rec := f.do("GET", host, "/lab", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("without a session: %d", rec.Code)
	}
	ticket := f.ticket(t)
	rec := f.do("GET", host, "/_einsora/open?ticket="+url.QueryEscape(ticket), nil, nil)
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != "einsora_access" || !cookies[0].HttpOnly ||
		cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Domain != "" {
		t.Fatalf("opening: %d %+v; want a host-only, HttpOnly, SameSite=Strict cookie", rec.Code, cookies)
	}
	if !strings.Contains(rec.Body.String(), `url=/`) || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("opening page = %q; want it to move on from this host, without leaking the ticket", rec.Body)
	}
	session := cookies[0]

	other := &http.Cookie{Name: "_xsrf", Value: "abc"}
	r := httptest.NewRequest("GET", "http://"+host+"/api/contents", nil)
	r.RemoteAddr = fromThisMachine
	r.AddCookie(session)
	r.AddCookie(other)
	r.Header.Set("Origin", "http://"+host)
	r.Header.Set("Authorization", "token guessed")
	rec = httptest.NewRecorder()
	f.proxy.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || rec.Body.String() != "jupyter" {
		t.Fatalf("proxied: %d %q", rec.Code, rec.Body)
	}
	got := <-f.seen
	if got.Header.Get("Authorization") != "token jupyter-token" {
		t.Errorf("the workload got Authorization %q; want its own token, never the browser's", got.Header.Get("Authorization"))
	}
	if strings.Contains(got.Header.Get("Cookie"), "einsora_access") || !strings.Contains(got.Header.Get("Cookie"), "_xsrf=abc") {
		t.Errorf("the workload got cookies %q; want its own, never the proxy's session", got.Header.Get("Cookie"))
	}
	if got.Host != "localhost" || got.Header.Get("Origin") != "http://localhost" {
		t.Errorf("Host %q, Origin %q; want localhost, as the server expects", got.Host, got.Header.Get("Origin"))
	}
	kept := map[string]*http.Cookie{}
	for _, c := range rec.Result().Cookies() {
		kept[c.Name] = c
		if strings.EqualFold(c.Name, "einsora_access") || strings.EqualFold(c.Name, "__Host-einsora_access") {
			t.Errorf("the workload replaced the proxy's cookie: %v", c)
		}
	}
	if kept["_xsrf"] == nil || kept["everywhere"] == nil || kept["everywhere"].Domain != "" {
		t.Errorf("the workload's cookies: %v; want its own kept, for its host only", rec.Result().Header.Values("Set-Cookie"))
	}

	// A ticket opens once.
	if rec := f.do("GET", host, "/_einsora/open?ticket="+url.QueryEscape(ticket), nil, nil); rec.Code != http.StatusForbidden {
		t.Errorf("a used ticket: %d; want 403", rec.Code)
	}
}

// Sessions and tickets are for one workload: another workload's host refuses them.
func TestSessionsAreForOneWorkload(t *testing.T) {
	f := newFixture(t)
	ticket := f.ticket(t)
	elsewhere := f.host(uuid.New())
	if rec := f.do("GET", elsewhere, "/_einsora/open?ticket="+url.QueryEscape(ticket), nil, nil); rec.Code != http.StatusForbidden {
		t.Errorf("a ticket at another workload's host: %d; want 403", rec.Code)
	}
	rec := f.do("GET", f.host(f.workload), "/_einsora/open?ticket="+url.QueryEscape(f.ticket(t)), nil, nil)
	session := rec.Result().Cookies()[0]
	if rec := f.do("GET", elsewhere, "/", session, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("a session at another workload's host: %d; want 401", rec.Code)
	}
}

// Jupyter's kernel channels need an upgraded, bidirectional connection through the Unix-socket
// transport, with the same credential and origin protections as normal HTTP requests.
func TestKernelChannelUpgrade(t *testing.T) {
	f := newFixture(t)
	opened := f.do("GET", f.host(f.workload), "/_einsora/open?ticket="+url.QueryEscape(f.ticket(t)), nil, nil)
	session := opened.Result().Cookies()[0]
	server := httptest.NewServer(f.proxy)
	defer server.Close()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(server.URL, "http://"), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://"+f.host(f.workload)+"/api/kernels/test/channels", nil)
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
		t.Fatalf("kernel channel upgrade: HTTP %d", resp.StatusCode)
	}
	const message = "kernel-message"
	if _, err := io.WriteString(conn, message); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(message))
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != message {
		t.Fatalf("kernel channel echo = %q, %v", got, err)
	}
	seen := <-f.seen
	if seen.Header.Get("Authorization") != "token jupyter-token" || strings.Contains(seen.Header.Get("Cookie"), "einsora_access") ||
		seen.Host != "localhost" || seen.Header.Get("Origin") != "http://localhost" {
		t.Error("upgraded request didn't preserve the proxy's credential and origin protections")
	}
}

func TestOnlyWorkloadHosts(t *testing.T) {
	f := newFixture(t)
	for _, h := range []string{"127.0.0.1:8090", "localhost:8090", "evil.example:8090", "w-not-a-uuid.localhost:8090",
		"w-" + f.workload.String() + ".localhost.evil.example"} {
		if rec := f.do("GET", h, "/", nil, nil); rec.Code != http.StatusNotFound {
			t.Errorf("host %q: %d; want 404", h, rec.Code)
		}
	}
}

func TestStoppedWorkloads(t *testing.T) {
	f := newFixture(t)
	gone := uuid.New()
	ctx := context.Background()
	ticket, hash, _ := credential.NewToken("tat_")
	_ = f.st.InTx(ctx, func(q store.Queries) error {
		if err := q.CreateWorkload(ctx, domain.Workload{ID: gone, TenantID: f.tenant, Name: "old", Kind: domain.KindNotebook,
			State: domain.StateStopped, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-8g", GPUCount: 1, CreatedBy: "t",
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Region: domain.RegionLocal}); err != nil {
			return err
		}
		return q.CreateAccessTicket(ctx, domain.AccessTicket{Hash: hash, TenantID: f.tenant, WorkloadID: gone, Subject: "o",
			ExpiresAt: time.Now().Add(time.Minute)})
	})
	rec := f.do("GET", f.host(gone), "/_einsora/open?ticket="+url.QueryEscape(ticket), nil, nil)
	if rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 || rec.Header().Get("Retry-After") != "5" {
		t.Errorf("opening a workload with no running server: %d, cookies %v, Retry-After %q; want 503, none, and when to retry",
			rec.Code, rec.Result().Cookies(), rec.Header().Get("Retry-After"))
	}

	// A session ends when its workload stops: the next run's server has a new token.
	rec = f.do("GET", f.host(f.workload), "/_einsora/open?ticket="+url.QueryEscape(f.ticket(t)), nil, nil)
	session := rec.Result().Cookies()[0]
	running := f.targets[f.workload]
	delete(f.targets, f.workload)
	if rec := f.do("GET", f.host(f.workload), "/", session, nil); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("while stopped: %d, Retry-After %q; want 503 and when to retry", rec.Code, rec.Header().Get("Retry-After"))
	}
	f.targets[f.workload] = [2]string{running[0], "next-attempt-token"}
	if rec := f.do("GET", f.host(f.workload), "/", session, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("after a restart: %d; want 401", rec.Code)
	}
	f.targets[f.workload] = running
	if rec := f.do("GET", f.host(f.workload), "/", session, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("a session that ended came back: %d; want 401", rec.Code)
	}
}

// Cookies ignore ports, so a page on another port of a workload's host is same-site and its requests
// carry the session, as do another workload's under the same domain (ADR-0036): the proxy refuses
// requests a browser says came from another origin, except a top-level navigation (a link the user
// followed). A frame on another page is refused, whatever site the page is on.
func TestRequestsFromElsewhere(t *testing.T) {
	f := newFixture(t)
	host := f.host(f.workload)
	rec := f.do("GET", host, "/_einsora/open?ticket="+url.QueryEscape(f.ticket(t)), nil, nil)
	session := rec.Result().Cookies()[0]
	navigate := func(site, dest string) map[string]string {
		h := map[string]string{"Sec-Fetch-Site": site, "Sec-Fetch-Mode": "navigate"}
		if dest != "" {
			h["Sec-Fetch-Dest"] = dest
		}
		return h
	}
	for _, tt := range []struct {
		name   string
		method string
		header map[string]string
		want   int
	}{
		{"another port of its host", "POST", map[string]string{"Origin": "http://w-" + f.workload.String() + ".localhost:7777"}, http.StatusForbidden},
		{"another site", "POST", map[string]string{"Origin": "http://evil.example"}, http.StatusForbidden},
		{"a page that says null", "POST", map[string]string{"Origin": "null"}, http.StatusForbidden},
		{"a same-site fetch", "POST", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors"}, http.StatusForbidden},
		{"a cross-site image", "GET", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"}, http.StatusForbidden},
		{"a link from elsewhere", "GET", navigate("cross-site", "document"), http.StatusOK},
		{"a link from another workload", "GET", navigate("same-site", "document"), http.StatusOK},
		{"a frame on another site's page", "GET", navigate("cross-site", "iframe"), http.StatusForbidden},
		{"a frame on another workload's page", "GET", navigate("same-site", "iframe"), http.StatusForbidden},
		{"a navigation that doesn't say where to", "GET", navigate("same-site", ""), http.StatusForbidden},
		// A browser sends Origin with a form's POST, which alone refuses it; without one, it's still a form.
		{"a form another workload's page submits", "POST", navigate("same-site", "document"), http.StatusForbidden},
		{"a form from another site", "POST", navigate("cross-site", "document"), http.StatusForbidden},
		{"a frame on its own page", "GET", navigate("same-origin", "iframe"), http.StatusOK},
		{"its own page", "POST", map[string]string{"Origin": "http://" + host, "Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors"}, http.StatusOK},
		{"no browser headers", "POST", nil, http.StatusOK},
	} {
		rec := f.do(tt.method, host, "/api/contents", session, tt.header)
		if rec.Code != tt.want {
			t.Errorf("%s: %d; want %d", tt.name, rec.Code, tt.want)
		}
		if rec.Code == http.StatusOK {
			<-f.seen
		}
	}
}
