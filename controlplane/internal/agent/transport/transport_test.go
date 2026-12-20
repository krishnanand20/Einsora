package transport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

type authority struct {
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	roots *x509.CertPool
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test agent CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	return &authority{cert: ca, key: key, roots: roots}
}
func (a *authority) issue(t *testing.T, id uuid.UUID, server bool) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "common names are not machine IDs"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if server {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		template.DNSNames = []string{"localhost"}
	} else if id != uuid.Nil {
		template.URIs = []*url.URL{IdentityURI(id)}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}
func (a *authority) client(t *testing.T, id uuid.UUID) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{a.issue(t, id, false)}, RootCAs: a.roots}
}

type testServer struct{ URL string }

func (a *authority) serve(t *testing.T, h http.Handler) *testServer {
	t.Helper()
	cfg, err := ServerTLS(a.issue(t, uuid.Nil, true), a.roots)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer("", h, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server.ErrorLog = slog.NewLogLogger(slog.New(slog.DiscardHandler).Handler(), slog.LevelError)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	return &testServer{URL: "https://" + listener.Addr().String()}
}

type stubBackend struct {
	syncFn   func(context.Context, uuid.UUID, protocol.SyncRequest) (protocol.SyncResponse, error)
	outputFn func(context.Context, uuid.UUID, protocol.OutputRequest) (protocol.OutputResponse, error)
	calls    atomic.Int64
}

func (b *stubBackend) Sync(ctx context.Context, id uuid.UUID, req protocol.SyncRequest) (protocol.SyncResponse, error) {
	b.calls.Add(1)
	if b.syncFn != nil {
		return b.syncFn(ctx, id, req)
	}
	return protocol.SyncResponse{Generation: 1}, nil
}
func (b *stubBackend) Output(ctx context.Context, id uuid.UUID, req protocol.OutputRequest) (protocol.OutputResponse, error) {
	b.calls.Add(1)
	if b.outputFn != nil {
		return b.outputFn(ctx, id, req)
	}
	return protocol.OutputResponse{}, nil
}
func allow(context.Context, uuid.UUID, *x509.Certificate) error { return nil }
func testHandler(t *testing.T, b Backend, authorize Authorize) http.Handler {
	t.Helper()
	h, err := NewHandler(b, Options{Authorize: authorize})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestIdentityComesOnlyFromOneCanonicalURI(t *testing.T) {
	id := uuid.New()
	cert := &x509.Certificate{URIs: []*url.URL{IdentityURI(id)}}
	if got, err := MachineID(cert); err != nil || got != id {
		t.Fatal(got, err)
	}
	for _, raw := range []string{"spiffe://einsora.dev/machine/" + uuid.Nil.String(), "spiffe://other.test/machine/" + id.String(), "spiffe://einsora.dev/machine/" + id.String() + "?other=1", "spiffe://user@einsora.dev/machine/" + id.String(), "spiffe://einsora.dev:443/machine/" + id.String(), "spiffe://einsora.dev/machine/not-an-id"} {
		uri, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := MachineID(&x509.Certificate{URIs: []*url.URL{uri}}); err == nil {
			t.Errorf("accepted identity %q", raw)
		}
	}
	for _, bad := range []*x509.Certificate{nil, {Subject: pkix.Name{CommonName: id.String()}}, {URIs: []*url.URL{IdentityURI(id), IdentityURI(uuid.New())}}} {
		if _, err := MachineID(bad); err == nil {
			t.Fatal("accepted missing or ambiguous URI identity")
		}
	}
}

func TestHandlerRejectsUnverifiedTLSAndMissingAuthorization(t *testing.T) {
	if _, err := NewHandler(&stubBackend{}, Options{}); err == nil {
		t.Fatal("accepted no registration/revocation policy")
	}
	backend := &stubBackend{}
	h := testHandler(t, backend, allow)
	for _, state := range []*tls.ConnectionState{nil, {HandshakeComplete: true, Version: tls.VersionTLS12}, {HandshakeComplete: true, Version: tls.VersionTLS13}} {
		req := httptest.NewRequest(http.MethodPost, "http://localhost/agent/v1/sync", strings.NewReader(`{"version":1}`))
		req.TLS = state
		req.Header.Set("X-Machine-ID", uuid.NewString())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("X-Request-ID") == "" {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	if backend.calls.Load() != 0 {
		t.Fatal("unverified request reached the backend")
	}
}

func TestMutualTLSBindsIdentityAndChecksRevocationOnEveryRequest(t *testing.T) {
	ca := newAuthority(t)
	id := uuid.New()
	var revoked atomic.Bool
	backend := &stubBackend{syncFn: func(_ context.Context, got uuid.UUID, _ protocol.SyncRequest) (protocol.SyncResponse, error) {
		if got != id {
			t.Errorf("wrong certificate identity: %v", got)
		}
		return protocol.SyncResponse{Generation: 5}, nil
	}}
	auth := func(_ context.Context, got uuid.UUID, _ *x509.Certificate) error {
		if got != id || revoked.Load() {
			return errors.New("not registered or revoked")
		}
		return nil
	}
	server := ca.serve(t, testHandler(t, backend, auth))
	conn, err := NewConn(server.URL, ca.client(t, id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if out, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version}); err != nil || out.Generation != 5 {
		t.Fatal(out, err)
	}
	revoked.Store(true)
	_, err = conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version})
	var remote *Error
	if !errors.As(err, &remote) || remote.Status != http.StatusForbidden || remote.RequestID == "" || backend.calls.Load() != 1 {
		t.Fatal("reused connection bypassed revocation", err)
	}
	// The worker's log says what happened and how to recover, never the server's own text.
	if msg := err.Error(); !strings.Contains(msg, "revoked or replaced") || !strings.Contains(msg, "einsora agent -reenroll") ||
		strings.Contains(msg, "not registered") {
		t.Errorf("revoked machine's error = %q", msg)
	}
}

func TestRefusalsSayHowToRecover(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, "expired, not valid yet, or not one it issued"},
		{http.StatusForbidden, "revoked or replaced"},
		{http.StatusTooManyRequests, ""},
		{http.StatusServiceUnavailable, ""},
	} {
		msg := (&Error{Status: tc.status, RequestID: "r-1"}).Error()
		if !strings.HasPrefix(msg, fmt.Sprintf("agent HTTPS request failed (HTTP %d, request r-1)", tc.status)) {
			t.Errorf("%d: %q", tc.status, msg)
		}
		if tc.want == "" && strings.Contains(msg, "reenroll") || tc.want != "" && !strings.Contains(msg, tc.want) {
			t.Errorf("%d: %q, want %q", tc.status, msg, tc.want)
		}
	}
}

func TestRevocationDuringLongPollCannotDiscloseDesiredState(t *testing.T) {
	ca := newAuthority(t)
	started, release := make(chan struct{}), make(chan struct{})
	var revoked atomic.Bool
	b := &stubBackend{syncFn: func(context.Context, uuid.UUID, protocol.SyncRequest) (protocol.SyncResponse, error) {
		close(started)
		<-release
		return protocol.SyncResponse{Workloads: []protocol.Desired{{ID: uuid.New()}}}, nil
	}}
	auth := func(context.Context, uuid.UUID, *x509.Certificate) error {
		if revoked.Load() {
			return errors.New("revoked")
		}
		return nil
	}
	server := ca.serve(t, testHandler(t, b, auth))
	conn, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	result := make(chan error, 1)
	go func() {
		_, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("long poll did not start")
	}
	revoked.Store(true)
	close(release)
	var remote *Error
	if err := <-result; !errors.As(err, &remote) || remote.Status != http.StatusForbidden {
		t.Fatal("revoked long poll disclosed its response", err)
	}
}

func TestRequestsAreStrictBoundedAndHaveServerGeneratedIDs(t *testing.T) {
	ca := newAuthority(t)
	backend := &stubBackend{}
	server := ca.serve(t, testHandler(t, backend, allow))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: ca.client(t, uuid.New())}, Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	for _, body := range []string{`{"version":1,"machine_id":"spoofed"}`, `{"version":1} {"version":1}`, `{"version":99}`, strings.Repeat(" ", maxRequestBytes+1) + `{"version":1}`} {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/agent/v1/sync", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		supplied := uuid.NewString()
		req.Header.Set("X-Request-ID", supplied)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("invalid JSON returned %d", resp.StatusCode)
		}
		var bodyError failure
		if err := json.Unmarshal(data, &bodyError); err != nil {
			t.Fatal(err)
		}
		if bodyError.Error.RequestID != resp.Header.Get("X-Request-ID") || bodyError.Error.RequestID == supplied {
			t.Fatal("request identity was not generated by the server")
		}
	}
	if backend.calls.Load() != 0 {
		t.Fatal("invalid request reached the backend")
	}
}

func TestClientRefusesUnsafeTLSAndOrigins(t *testing.T) {
	ca := newAuthority(t)
	cfg := ca.client(t, uuid.New())
	for _, endpoint := range []string{"http://host", "https://user:fixture@host", "https://host/path", "https://host/?token=fixture", "https://host/#fragment"} {
		if _, err := NewConn(endpoint, cfg); err == nil {
			t.Errorf("accepted unsafe endpoint %q", endpoint)
		}
	}
	bad := cfg.Clone()
	bad.InsecureSkipVerify = true //nolint:gosec // verifies the constructor rejects disabled verification
	if _, err := NewConn("https://host", bad); err == nil {
		t.Fatal("accepted disabled server verification")
	}
	bad = cfg.Clone()
	bad.RootCAs = nil
	if _, err := NewConn("https://host", bad); err == nil {
		t.Fatal("accepted ambient system roots")
	}
	bad = cfg.Clone()
	bad.Certificates = []tls.Certificate{ca.issue(t, uuid.Nil, false)}
	if _, err := NewConn("https://host", bad); err == nil {
		t.Fatal("accepted a common-name-only client")
	}
}

func TestClientDoesNotFollowRedirectsOrDiscloseServerErrorText(t *testing.T) {
	ca := newAuthority(t)
	var reached atomic.Int64
	target := ca.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1); w.WriteHeader(http.StatusOK) }))
	source := ca.serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/agent/v1/sync", http.StatusTemporaryRedirect)
	}))
	conn, err := NewConn(source.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if _, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version}); err == nil || reached.Load() != 0 {
		t.Fatal("followed an agent redirect", err)
	}
	broken := &stubBackend{syncFn: func(context.Context, uuid.UUID, protocol.SyncRequest) (protocol.SyncResponse, error) {
		return protocol.SyncResponse{}, errors.New("s3://name:fixture-value@host/private?token=fixture-value")
	}}
	server := ca.serve(t, testHandler(t, broken, allow))
	other, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	_, err = other.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version})
	if err == nil || strings.Contains(err.Error(), "fixture-value") || strings.Contains(err.Error(), "private") {
		t.Fatal("server error text escaped the transport", err)
	}
}

func TestClientBoundsResponsesAndPreservesCancellation(t *testing.T) {
	ca := newAuthority(t)
	server := ca.serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.Copy(w, strings.NewReader(strings.Repeat("x", maxResponseBytes+1)))
	}))
	conn, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if _, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version}); err == nil {
		t.Fatal("accepted oversized agent response")
	}
	started, canceled := make(chan struct{}), make(chan struct{})
	blocked := &stubBackend{syncFn: func(ctx context.Context, _ uuid.UUID, _ protocol.SyncRequest) (protocol.SyncResponse, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return protocol.SyncResponse{}, ctx.Err()
	}}
	server = ca.serve(t, testHandler(t, blocked, allow))
	other, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := other.Sync(ctx, protocol.SyncRequest{Version: protocol.Version}); result <- err }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("authenticated long poll did not start")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal("agent cancellation was lost", err)
	}
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not reach the hub")
	}

}

func TestExpiredCertificateCannotReuseAnEstablishedConnection(t *testing.T) {
	ca := newAuthority(t)
	backend := &stubBackend{}
	var elapsed atomic.Int64
	now := time.Now()
	h, err := NewHandler(backend, Options{Authorize: allow, Now: func() time.Time { return now.Add(time.Duration(elapsed.Load()) * time.Second) }})
	if err != nil {
		t.Fatal(err)
	}
	server := ca.serve(t, h)
	conn, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if _, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version}); err != nil {
		t.Fatal(err)
	}
	elapsed.Store(2 * 60 * 60)
	_, err = conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version})
	var remote *Error
	if !errors.As(err, &remote) || remote.Status != http.StatusUnauthorized || backend.calls.Load() != 1 {
		t.Fatal("expired certificate reused an existing connection", err)
	}
}

func TestUntrustedOrMissingClientCertificateCannotReachTheHub(t *testing.T) {
	ca := newAuthority(t)
	backend := &stubBackend{}
	server := ca.serve(t, testHandler(t, backend, allow))
	otherCA := newAuthority(t)
	for _, cfg := range []*tls.Config{{MinVersion: tls.VersionTLS13, RootCAs: ca.roots}, {MinVersion: tls.VersionTLS13, RootCAs: ca.roots, Certificates: []tls.Certificate{otherCA.issue(t, uuid.New(), false)}}} {
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 5 * time.Second}
		req, err := http.NewRequest(http.MethodPost, server.URL+"/agent/v1/sync", strings.NewReader(`{"version":1}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		client.CloseIdleConnections()
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatal("untrusted client completed TLS authentication")
		}
	}
	if backend.calls.Load() != 0 {
		t.Fatal("untrusted client reached backend")
	}
}

func TestOutputProtocolLimitsAreCheckedBeforeDispatch(t *testing.T) {
	ca := newAuthority(t)
	backend := &stubBackend{}
	server := ca.serve(t, testHandler(t, backend, allow))
	conn, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	requests := []protocol.OutputRequest{{Version: protocol.Version, Chunks: make([]protocol.OutputChunk, protocol.MaxOutputChunks+1)}, {Version: protocol.Version, Chunks: []protocol.OutputChunk{{Data: make([]byte, protocol.MaxOutputChunk+1)}}}}
	many := protocol.OutputRequest{Version: protocol.Version}
	for range 5 {
		many.Chunks = append(many.Chunks, protocol.OutputChunk{Data: make([]byte, protocol.MaxOutputChunk)})
	}
	requests = append(requests, many)
	for _, req := range requests {
		_, err := conn.Output(context.Background(), req)
		var remote *Error
		if !errors.As(err, &remote) || remote.Status != http.StatusBadRequest {
			t.Fatal("oversized output was dispatched", err)
		}
	}
	if backend.calls.Load() != 0 {
		t.Fatal("protocol size limit bypassed backend dispatch")
	}
}

func TestSlowBodyRechecksAuthorizationBeforeBackendMutation(t *testing.T) {
	for _, expire := range []bool{false, true} {
		for _, route := range []string{"sync", "output"} {
			t.Run(route+map[bool]string{false: "/revoke", true: "/expire"}[expire], func(t *testing.T) {
				ca := newAuthority(t)
				b := &stubBackend{}
				var revoked atomic.Bool
				var elapsed atomic.Int64
				var checks atomic.Int64
				initial := make(chan struct{})
				now := time.Now()
				auth := func(context.Context, uuid.UUID, *x509.Certificate) error {
					if checks.Add(1) == 1 {
						close(initial)
					}
					if revoked.Load() {
						return errors.New("revoked")
					}
					return nil
				}
				h, err := NewHandler(b, Options{Authorize: auth, Now: func() time.Time { return now.Add(time.Duration(elapsed.Load()) * time.Second) }})
				if err != nil {
					t.Fatal(err)
				}
				server := ca.serve(t, h)
				client := &http.Client{Transport: &http.Transport{TLSClientConfig: ca.client(t, uuid.New()), ForceAttemptHTTP2: true}, Timeout: 5 * time.Second}
				t.Cleanup(client.CloseIdleConnections)
				reader, writer := io.Pipe()
				defer func() { _ = writer.Close(); _ = reader.Close() }()
				req, err := http.NewRequest(http.MethodPost, server.URL+"/agent/v1/"+route, reader)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				type result struct {
					status int
					err    error
				}
				done := make(chan result, 1)
				go func() {
					resp, err := client.Do(req)
					if err != nil {
						done <- result{err: err}
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					done <- result{status: resp.StatusCode}
				}()
				if _, err := writer.Write([]byte(`{"version":1`)); err != nil {
					t.Fatal(err)
				}
				select {
				case <-initial:
				case <-time.After(5 * time.Second):
					t.Fatal("initial authorization never ran")
				}
				if expire {
					elapsed.Store(2 * 60 * 60)
				} else {
					revoked.Store(true)
				}
				if _, err := writer.Write([]byte(`}`)); err != nil {
					t.Fatal(err)
				}
				_ = writer.Close()
				got := <-done
				want := http.StatusForbidden
				if expire {
					want = http.StatusUnauthorized
				}
				if got.err != nil || got.status != want || b.calls.Load() != 0 {
					t.Fatalf("slow body crossed authorization boundary: %+v calls=%d", got, b.calls.Load())
				}
			})
		}
	}
}

func TestConcurrentMachineLongPollsCannotStarveOutputOrOtherMachines(t *testing.T) {
	ca := newAuthority(t)
	id := uuid.New()
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)
	backend := &stubBackend{syncFn: func(ctx context.Context, machine uuid.UUID, _ protocol.SyncRequest) (protocol.SyncResponse, error) {
		if machine == id {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return protocol.SyncResponse{}, ctx.Err()
			}
		}
		return protocol.SyncResponse{Generation: 7}, nil
	}}
	server := ca.serve(t, testHandler(t, backend, allow))
	conn, err := NewConn(server.URL, ca.client(t, id))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	results := make(chan error, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for range 2 {
		go func() { _, err := conn.Sync(ctx, protocol.SyncRequest{Version: protocol.Version}); results <- err }()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("long polls did not acquire both machine slots")
		}
	}
	_, err = conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version})
	var remote *Error
	if !errors.As(err, &remote) || remote.Status != http.StatusTooManyRequests {
		t.Fatal("machine concurrency was unbounded", err)
	}
	if _, err := conn.Output(context.Background(), protocol.OutputRequest{Version: protocol.Version}); err != nil {
		t.Fatal("long polls starved output", err)
	}
	other, err := NewConn(server.URL, ca.client(t, uuid.New()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	if response, err := other.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version}); err != nil || response.Generation != 7 {
		t.Fatal("one machine starved another", err)
	}
	cancel()
	for range 2 {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatal("blocked poll failed to cancel", err)
		}
	}
}

func TestClientRejectsExpiredServerOnReusedConnectionAndLongPoll(t *testing.T) {
	for _, duringPoll := range []bool{false, true} {
		t.Run(map[bool]string{false: "before reused request", true: "during long poll"}[duringPoll], func(t *testing.T) {
			ca := newAuthority(t)
			var elapsed atomic.Int64
			now := time.Now()
			started, release := make(chan struct{}), make(chan struct{})
			backend := &stubBackend{syncFn: func(context.Context, uuid.UUID, protocol.SyncRequest) (protocol.SyncResponse, error) {
				if duringPoll {
					close(started)
					<-release
				}
				return protocol.SyncResponse{Generation: 42}, nil
			}}
			server := ca.serve(t, testHandler(t, backend, allow))
			cfg := ca.client(t, uuid.New())
			cfg.Time = func() time.Time { return now.Add(time.Duration(elapsed.Load()) * time.Second) }
			conn, err := NewConn(server.URL, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(conn.Close)
			if duringPoll {
				type result struct {
					out protocol.SyncResponse
					err error
				}
				done := make(chan result, 1)
				go func() {
					out, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version})
					done <- result{out, err}
				}()
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					close(release)
					t.Fatal("long poll never started")
				}
				elapsed.Store(2 * 60 * 60)
				close(release)
				got := <-done
				if got.err == nil || got.out.Generation != 0 {
					t.Fatalf("expired server delivered desired state: %+v", got)
				}
			} else {
				if _, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version}); err != nil {
					t.Fatal(err)
				}
				elapsed.Store(2 * 60 * 60)
				if _, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version}); err == nil || backend.calls.Load() != 1 {
					t.Fatal("output reached an expired server on a reused connection", err)
				}
			}
		})
	}
}

// Every online machine waits in a sync almost all the time, so syncs are bounded per machine, not
// in all, as long-running requests are in Kubernetes: a Lab with more machines than the listener's
// 128 other requests at once still has every machine waiting in its sync, and output still gets
// through.
func TestEveryMachineOfALargeLabWaitsInItsSync(t *testing.T) {
	ca := newAuthority(t)
	const machines = 200
	entered := make(chan struct{}, machines)
	release := make(chan struct{})
	backend := &stubBackend{syncFn: func(ctx context.Context, _ uuid.UUID, _ protocol.SyncRequest) (protocol.SyncResponse, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return protocol.SyncResponse{}, ctx.Err()
		}
		return protocol.SyncResponse{Generation: 7}, nil
	}}
	server := ca.serve(t, testHandler(t, backend, allow))
	results := make(chan error, machines)
	conns := make([]*Conn, machines)
	for i := range conns {
		conn, err := NewConn(server.URL, ca.client(t, uuid.New()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Close)
		conns[i] = conn
		go func() {
			_, err := conn.Sync(context.Background(), protocol.SyncRequest{Version: protocol.Version})
			results <- err
		}()
	}
	for waiting := range machines {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatalf("%d of %d machines are waiting in their sync; the rest were turned away", waiting, machines)
		}
	}
	if _, err := conns[0].Output(context.Background(), protocol.OutputRequest{Version: protocol.Version}); err != nil {
		t.Errorf("output with every machine waiting in its sync: %v", err)
	}
	close(release)
	for range machines {
		if err := <-results; err != nil {
			t.Errorf("a sync: %v", err)
		}
	}
}

// Syncs waiting at once are bounded in all, far above a Lab, apart from the requests that work.
func TestWaitingSyncsHaveACeiling(t *testing.T) {
	h := &handler{active: map[uuid.UUID][3]int{}}
	for range maxWaiting {
		if !h.acquire(uuid.New(), 0) {
			t.Fatal("a sync refused below the ceiling")
		}
	}
	if h.acquire(uuid.New(), 0) {
		t.Error("a sync let in past the ceiling")
	}
	if !h.acquire(uuid.New(), 1) || !h.acquire(uuid.New(), 2) {
		t.Error("the syncs took the room for output and relays")
	}
}

// A 503 says when to ask again; other failures don't.
func TestUnavailableSaysWhenToRetry(t *testing.T) {
	for status, want := range map[int]string{http.StatusServiceUnavailable: retryUnavailable, http.StatusBadRequest: ""} {
		rec := httptest.NewRecorder()
		fail(rec, status, "x", "id")
		if got := rec.Header().Get("Retry-After"); got != want {
			t.Errorf("%d: Retry-After = %q, want %q", status, got, want)
		}
	}
}
