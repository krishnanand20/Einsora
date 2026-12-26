package loadtest

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/access"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// workerToken is what the model server expects from the gateway.
const workerToken = "worker-token"

// chatReply is a model's whole answer, with the tokens it used.
const chatReply = `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`

// modelServer answers like an OpenAI-compatible model server, on a Unix socket, at once: what's
// measured is the gateway, not a model.
func modelServer(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ld") // a short path: macOS allows 104 bytes for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "model.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("Authorization") != "Bearer "+workerToken {
			http.Error(w, "wrong token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, chatReply)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

// unixTargets reaches every workload at one model server.
type unixTargets struct{ socket string }

func (u unixTargets) Target(_, _ uuid.UUID) (string, func(context.Context) (net.Conn, error), bool) {
	return workerToken, func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, "unix", u.socket) }, true
}

func (unixTargets) SSH(_, _ uuid.UUID) (func(context.Context) (net.Conn, error), bool) {
	return nil, false
}

// stack is the control plane over one SQLite file: the service, and the gateway in front of a running
// endpoint, with an admin of its team and their API token.
type stack struct {
	st       store.Store
	svc      *service.Service
	proxy    *access.Server
	gateway  *httptest.Server
	tenant   domain.Tenant
	machine  domain.Machine
	endpoint domain.Workload
	admin    domain.Principal
	apiToken string
}

func newStack(t *testing.T) *stack {
	t.Helper()
	ctx := context.Background()
	s := &stack{st: openStore(t)}
	s.svc = service.New(s.st, testutil.Catalog(t), nil)
	token, hash, err := credential.NewToken(service.TokenPrefix)
	if err != nil {
		t.Fatal(err)
	}
	s.apiToken = token
	err = s.st.InTx(ctx, func(q store.Queries) error {
		s.tenant, err = q.TenantBySlug(ctx, "internal")
		if err != nil {
			return err
		}
		s.machine = domain.Machine{ID: uuid.New(), TenantID: s.tenant.ID, Name: "gpu-box", Region: domain.RegionLocal, OS: "darwin",
			Arch: "arm64", CPUs: 12, MemoryMiB: 36 * 1024, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0}
		if err := q.CreateMachine(ctx, s.machine); err != nil {
			return err
		}
		user := domain.User{ID: uuid.New(), TenantID: s.tenant.ID, Email: "admin@example.test", PasswordHash: "unused",
			Role: domain.RoleAdmin, CreatedAt: testutil.T0}
		if err := q.CreateUser(ctx, user); err != nil {
			return err
		}
		if err := q.CreateAPIToken(ctx, domain.APIToken{ID: uuid.New(), UserID: user.ID, Name: "load", Prefix: token[:8],
			TokenHash: hash, CreatedAt: testutil.T0}); err != nil {
			return err
		}
		s.endpoint = domain.Workload{ID: uuid.New(), TenantID: s.tenant.ID, Name: "model", Kind: domain.KindEndpoint,
			State: domain.StateRunning, ImageID: "openai-endpoint", GPUClass: "apple-silicon-32gb", PlacedClass: "apple-silicon-32gb",
			GPUCount: 1, MachineID: s.machine.ID, Driver: domain.DriverSim, Region: domain.RegionLocal, CreatedBy: user.Email,
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Params: map[string]string{domain.ParamModelURI: "hf://org/model"}}
		return q.CreateWorkload(ctx, s.endpoint)
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.admin, err = s.svc.PrincipalForToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	s.proxy = access.New(s.st, unixTargets{modelServer(t)}, slog.New(slog.DiscardHandler), nil).WithAPITokens(s.svc)
	s.gateway = httptest.NewServer(s.proxy)
	t.Cleanup(s.gateway.Close)
	return s
}

// key makes an endpoint key for the stack's endpoint.
func (s *stack) key(t *testing.T, name string, requestsPerMinute int) service.CreatedEndpointKey {
	t.Helper()
	k, err := s.svc.CreateEndpointKey(context.Background(), s.admin, s.endpoint.ID, name, 0, requestsPerMinute)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// client is an HTTP client that keeps a connection per concurrent client to server.
func client(server *httptest.Server, clients int) *http.Client {
	addr := server.Listener.Addr().String()
	return &http.Client{Timeout: time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: clients, MaxIdleConns: clients,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		}}}
}

// chat sends one chat completion to the endpoint, with bearer.
func (s *stack) chat(c *http.Client, bearer string) (int, error) {
	req, err := http.NewRequest(http.MethodPost, "http://w-"+s.endpoint.ID.String()+".localhost/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	_, err = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, err
}

// counted sums the request counts recorded for credential (an endpoint key's ID, or an account's).
func (s *stack) counted(t *testing.T, credential uuid.UUID) domain.InferenceUsage {
	t.Helper()
	ctx := context.Background()
	var sum domain.InferenceUsage
	err := s.st.InTx(ctx, func(q store.Queries) error {
		rows, err := q.InferenceUsage(ctx, s.tenant.ID, time.Now().Add(-2*time.Hour), time.Now().Add(2*time.Hour))
		for _, u := range rows {
			if u.CredentialID == credential {
				sum.Requests += u.Requests
				sum.Errors += u.Errors
				sum.PromptTokens += u.PromptTokens
				sum.CompletionTokens += u.CompletionTokens
				sum.Unreported += u.Unreported
				sum.Limited += u.Limited
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// The gateway under many clients at once, on SQLite (ADR-0032, ADR-0033, ADR-0034): every request is
// answered, and every one is counted, with its tokens; over a key's rate limit, exactly the limit is
// let through, and every refusal is counted.
func TestLoadGateway(t *testing.T) {
	loadOnly(t)
	d := phase()
	s := newStack(t)
	before := runtime.NumGoroutine()

	const clients = 64
	c := client(s.gateway, clients)
	app := s.key(t, "app", 0)
	r := hammer("gateway: endpoint key", clients, d, func(int) (int, error) { return s.chat(c, app.Token) })
	r.log(t)
	r.only(t, http.StatusOK)
	s.proxy.WaitForCounts()
	if got := s.counted(t, app.Key.ID); got.Requests != int64(r.count(http.StatusOK)) || got.Errors != 0 ||
		got.PromptTokens != 10*got.Requests || got.CompletionTokens != 20*got.Requests {
		t.Errorf("counted %+v for %d answered requests", got, r.count(http.StatusOK))
	}

	r = hammer("gateway: API token", clients, d, func(int) (int, error) { return s.chat(c, s.apiToken) })
	r.log(t)
	r.only(t, http.StatusOK)
	s.proxy.WaitForCounts()
	if got := s.counted(t, s.admin.UserID); got.Requests != int64(r.count(http.StatusOK)) || got.Errors != 0 {
		t.Errorf("counted %+v for %d answered requests", got, r.count(http.StatusOK))
	}

	// A burst of the limit, then the limit a minute: 600, and 10 a second after.
	busy := s.key(t, "busy app", 600)
	r = hammer("gateway: over a key's limit (600/min)", clients, d, func(int) (int, error) { return s.chat(c, busy.Token) })
	r.log(t)
	r.only(t, http.StatusOK, http.StatusTooManyRequests)
	s.proxy.WaitForCounts()
	most := 600 + int(r.elapsed.Seconds()*10) + 1
	if ok := r.count(http.StatusOK); ok < 600 || ok > most {
		t.Errorf("let %d requests through in %v; want 600 to %d", ok, r.elapsed, most)
	}
	if got := s.counted(t, busy.Key.ID); got.Requests != int64(r.count(http.StatusOK)) || got.Limited != int64(r.count(http.StatusTooManyRequests)) {
		t.Errorf("counted %d requests and %d limited; clients got %d and %d", got.Requests, got.Limited,
			r.count(http.StatusOK), r.count(http.StatusTooManyRequests))
	}

	c.CloseIdleConnections()
	settles(t, before)
}
