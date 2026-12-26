package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/config"
	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// oneTarget is the agent backend's answer for one workload: its server's socket and token.
type oneTarget struct {
	id            uuid.UUID
	socket, token string
}

func (o oneTarget) Target(_, id uuid.UUID) (string, func(context.Context) (net.Conn, error), bool) {
	return o.token, func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", o.socket)
	}, id == o.id
}

func (oneTarget) SSH(_, _ uuid.UUID) (func(context.Context) (net.Conn, error), bool) {
	return nil, false
}

// notebookServer is a workload's server on a Unix socket: "jupyter" for a page, and an echo for a
// kernel's channel.
func notebookServer(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ta") // short: macOS allows 104 bytes for a socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "jupyter.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/channels") {
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = rw.Flush()
			_, _ = io.Copy(conn, rw)
			return
		}
		_, _ = io.WriteString(w, "jupyter")
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

// dialing is an HTTPS client that trusts roots and reaches addr whatever the host name, as wildcard
// DNS would; it offers HTTP/2, as browsers do.
func dialing(roots *x509.CertPool, addr string) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
}

// Workloads open from other computers at w-<id>.<EINSORA_ACCESS_URL's host>, over HTTPS with the
// proxy's own certificate (ADR-0036): a ticket opens a Secure __Host- session, pages and a kernel's
// channel go through over HTTP/1.1, and nothing else under the domain is served.
func TestAccessProxyOverHTTPS(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	certFile, keyFile, roots := testutil.WriteServerCert(t, dir, "ws", time.Now().Add(90*24*time.Hour), "*.ws.example.test")
	st, cat := testutil.SeededStore(t), testutil.Catalog(t)
	id := uuid.New()
	var tenant uuid.UUID
	if err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "internal")
		if err != nil {
			return err
		}
		tenant = tn.ID
		return q.CreateWorkload(ctx, domain.Workload{ID: id, TenantID: tn.ID, Name: "nb", Kind: domain.KindNotebook,
			State: domain.StateRunning, ImageID: "pytorch-notebook", GPUClass: "cpu-2c-8g", GPUCount: 1, CreatedBy: "t",
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Region: domain.RegionLocal})
	}); err != nil {
		t.Fatal(err)
	}
	ticket, hash, err := credential.NewToken("tat_")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InTx(ctx, func(q store.Queries) error {
		return q.CreateAccessTicket(ctx, domain.AccessTicket{Hash: hash, TenantID: tenant, WorkloadID: id, Subject: "owner",
			ExpiresAt: time.Now().Add(time.Minute)})
	}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{ClusterBackend: "agent", AccessAddr: "127.0.0.1:0", AccessURL: "https://ws.example.test",
		AccessTLSCertFile: certFile, AccessTLSKeyFile: keyFile}
	srv, _, err := accessProxyServer(cfg, slog.New(slog.DiscardHandler), st, oneTarget{id, notebookServer(t), "jupyter-token"}, cat)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(l, "", "") }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	_, port, _ := net.SplitHostPort(l.Addr().String())
	host := "w-" + id.String() + ".ws.example.test:" + port
	client := dialing(roots, l.Addr().String())

	resp, err := client.Get("https://" + host + "/_einsora/open?ticket=" + url.QueryEscape(ticket))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Proto != "HTTP/1.1" || len(resp.Cookies()) != 1 {
		t.Fatalf("open: %d %s %v", resp.StatusCode, resp.Proto, resp.Cookies())
	}
	if c := resp.Cookies()[0]; c.Name != "__Host-einsora_access" || !c.Secure || !c.HttpOnly {
		t.Errorf("session cookie = %+v; want a Secure, HttpOnly __Host- cookie", c)
	}
	resp, err = client.Get("https://" + host + "/lab")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "jupyter" {
		t.Errorf("a page with the session: %d %q", resp.StatusCode, body)
	}
	resp, err = client.Get("https://w-not-a-workload.ws.example.test:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("another name under the domain: %d; want 404", resp.StatusCode)
	}

	// A kernel's channel: an upgraded HTTP/1.1 connection, over TLS, even when the browser offers HTTP/2.
	conn, err := tls.Dial("tcp", l.Addr().String(), &tls.Config{RootCAs: roots, ServerName: "w-" + id.String() + ".ws.example.test",
		NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if p := conn.ConnectionState().NegotiatedProtocol; p != "http/1.1" {
		t.Errorf("negotiated %q; want http/1.1", p)
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "https://"+host+"/api/kernels/k/channels", nil)
	for _, c := range client.Jar.Cookies(&url.URL{Scheme: "https", Host: host}) {
		req.AddCookie(c)
	}
	req.Header.Set("Origin", "https://"+host)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	up, err := http.ReadResponse(reader, req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = up.Body.Close() }()
	if up.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade over TLS: %d", up.StatusCode)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != "ping" {
		t.Errorf("echo = %q, %v", got, err)
	}
}

// A certificate that doesn't cover the workloads' hosts stops the access proxy at startup, rather
// than every browser refusing it later.
func TestAccessProxyRefusesACertificateForOtherNames(t *testing.T) {
	certFile, keyFile, _ := testutil.WriteServerCert(t, t.TempDir(), "ws", time.Now().Add(90*24*time.Hour), "ws.example.test", "*.other.test")
	cfg := config.Config{ClusterBackend: "agent", AccessAddr: "127.0.0.1:0", AccessURL: "https://ws.example.test",
		AccessTLSCertFile: certFile, AccessTLSKeyFile: keyFile}
	_, _, err := accessProxyServer(cfg, slog.New(slog.DiscardHandler), testutil.SeededStore(t), oneTarget{}, testutil.Catalog(t))
	if err == nil || !strings.Contains(err.Error(), "must be a certificate for *.ws.example.test") {
		t.Errorf("err = %v; want it to say what the certificate must cover", err)
	}
}

// With EINSORA_TLS_CERT_FILE, the API and dashboard serve HTTPS themselves, with HTTP/2.
func TestAPIOverHTTPS(t *testing.T) {
	certFile, keyFile, roots := testutil.WriteServerCert(t, t.TempDir(), "api", time.Now().Add(90*24*time.Hour), "einsora.example.test")
	cfg := config.Config{Env: "dev", AuthMode: "dev", ClusterBackend: "fake", Region: domain.RegionLocal, TLSCertFile: certFile, TLSKeyFile: keyFile}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		errc <- serveAPI(ctx, cfg, slog.New(slog.DiscardHandler), testutil.SeededStore(t), testutil.Catalog(t), l)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	_, port, _ := net.SplitHostPort(l.Addr().String())
	resp, err := dialing(roots, l.Addr().String()).Get("https://einsora.example.test:" + port + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Errorf("health over HTTPS: %d %s; want 200 over HTTP/2", resp.StatusCode, resp.Proto)
	}
}
