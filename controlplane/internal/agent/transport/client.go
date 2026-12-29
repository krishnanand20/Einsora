package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
)

// Conn is the outbound HTTPS implementation of the same protocol.Conn used in-process. The
// agent owns retry/backoff; this transport preserves cancellation and never retries a mutation.
type Conn struct {
	base    string
	tls     *tls.Config // without its client certificate, which each client is built with
	machine uuid.UUID
	client  atomic.Pointer[http.Client]
	cert    atomic.Pointer[tls.Certificate] // the client certificate now, for the relay (relay.go)
	now     func() time.Time
	// relayMin is the least time between the relay's connections: relayMinInterval, which the
	// control plane holds a machine to.
	relayMin time.Duration
	// progress is whether the control plane, as of its last answer, takes how far a start has come
	// (progressHeader). It refuses a field it doesn't know, so an older one is never sent that.
	progress atomic.Bool
}

var _ protocol.Conn = (*Conn)(nil)

func NewConn(endpoint string, config *tls.Config) (*Conn, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("agent endpoint must be an HTTPS origin without credentials, path, or query")
	}
	if config == nil || config.InsecureSkipVerify || config.RootCAs == nil || len(config.Certificates) != 1 || len(config.Certificates[0].Certificate) == 0 || config.Certificates[0].PrivateKey == nil {
		return nil, errors.New("agent connection needs verified server roots and one client certificate")
	}
	leaf, err := x509.ParseCertificate(config.Certificates[0].Certificate[0])
	if err != nil {
		return nil, errors.New("invalid agent client certificate")
	}
	machine, err := MachineID(leaf)
	if err != nil {
		return nil, err
	}
	cfg := config.Clone()
	cfg.MinVersion = max(cfg.MinVersion, tls.VersionTLS13)
	if cfg.MaxVersion != 0 && cfg.MaxVersion < cfg.MinVersion {
		return nil, errors.New("agent TLS maximum version is below TLS1.3")
	}
	if cfg.ServerName != "" && cfg.ServerName != u.Hostname() {
		return nil, errors.New("agent TLS name must match its HTTPS origin")
	}
	cfg.ServerName = u.Hostname()
	first := cfg.Certificates[0]
	cfg.Certificates = nil
	u.Path = ""
	now := cfg.Time
	if now == nil {
		now = time.Now
	}
	c := &Conn{base: u.String(), tls: cfg, machine: machine, now: now, relayMin: relayMinInterval}
	c.client.Store(c.newClient(first))
	c.cert.Store(&first)
	return c, nil
}

// newClient is an HTTP client whose connections present cert.
func (c *Conn) newClient(cert tls.Certificate) *http.Client {
	cfg := c.tls.Clone()
	cfg.Certificates = []tls.Certificate{cert}
	tr := &http.Transport{TLSClientConfig: cfg, Proxy: nil, DisableCompression: true, ForceAttemptHTTP2: true, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ResponseHeaderTimeout: 35 * time.Second, IdleConnTimeout: time.Minute, MaxResponseHeaderBytes: 16 << 10}
	return &http.Client{Transport: tr, Timeout: 40 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// SetCertificate makes cert this connection's client certificate for every request from now on,
// on new TLS connections (ADR-0028). Requests already under way finish on the old connections,
// whose certificate the control plane no longer accepts, and are retried by the agent. It must be
// the same machine's.
func (c *Conn) SetCertificate(cert tls.Certificate) error {
	if len(cert.Certificate) == 0 || cert.PrivateKey == nil {
		return errors.New("agent connection needs a client certificate and its key")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return errors.New("invalid agent client certificate")
	}
	if id, err := MachineID(leaf); err != nil || id != c.machine {
		return errors.New("a renewed certificate must be the same machine's")
	}
	old := c.client.Swap(c.newClient(cert))
	c.cert.Store(&cert) // the relay connects with it next time; the control plane ends the old one
	old.CloseIdleConnections()
	return nil
}

// Renew asks for this machine's next certificate (ADR-0028).
func (c *Conn) Renew(ctx context.Context, req agentidentity.RenewalRequest) (agentidentity.EnrollmentResponse, error) {
	var out agentidentity.EnrollmentResponse
	err := c.call(ctx, renewPath, req, &out)
	return out, err
}

// Error deliberately omits remote response text, which could contain runtime data or credentials.
type Error struct {
	Status    int
	RequestID string
	// RetryAfter is how long the control plane asked the agent to wait, from Retry-After: set only
	// for a relay set-up refused as too soon or too busy.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("agent HTTPS request failed (HTTP %d)", e.Status)
	if e.RequestID != "" {
		msg = fmt.Sprintf("agent HTTPS request failed (HTTP %d, request %s)", e.Status, e.RequestID)
	}
	// The control plane gives no reasons, so the machine's operator gets what each refusal means
	// and how to recover from it, in the runbook's words.
	switch e.Status {
	case http.StatusUnauthorized:
		msg += ": the control plane doesn't take this machine's certificate as valid now (expired, not valid yet, or not one it issued); renew it by hand with a new token (einsora agent -reenroll)"
	case http.StatusForbidden:
		msg += ": the control plane no longer accepts this machine's certificate (it was revoked or replaced); renew it by hand with a new token (einsora agent -reenroll)"
	}
	return msg
}

func (c *Conn) Sync(ctx context.Context, req protocol.SyncRequest) (protocol.SyncResponse, error) {
	if !c.progress.Load() {
		req.Statuses = slices.Clone(req.Statuses)
		for i := range req.Statuses {
			req.Statuses[i].Progress = 0
		}
	}
	var out protocol.SyncResponse
	err := c.call(ctx, "/agent/v1/sync", req, &out)
	return out, err
}
func (c *Conn) Output(ctx context.Context, req protocol.OutputRequest) (protocol.OutputResponse, error) {
	var out protocol.OutputResponse
	err := c.call(ctx, "/agent/v1/output", req, &out)
	return out, err
}
func (c *Conn) Close() { c.client.Load().CloseIdleConnections() }

func (c *Conn) call(ctx context.Context, path string, in, out any) error {
	callCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		peer, ok := info.Conn.(*tls.Conn)
		if !ok || !validNow(peer.ConnectionState().VerifiedChains, c.now()) {
			cancel(errors.New("agent server certificate is no longer valid"))
			_ = info.Conn.Close()
		}
	}}
	callCtx = httptrace.WithClientTrace(callCtx, trace)
	raw, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("encode agent request: %w", err)
	}
	if len(raw) > maxRequestBytes {
		return errors.New("agent request exceeds transport limit")
	}
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Load().Do(req)
	if err != nil {
		if cause := context.Cause(callCtx); cause != nil {
			return fmt.Errorf("agent HTTPS connection failed: %w", cause)
		}
		return fmt.Errorf("agent HTTPS connection failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if path == "/agent/v1/sync" {
		c.progress.Store(resp.Header.Get(progressHeader) != "")
	}
	if resp.TLS == nil || !validNow(resp.TLS.VerifiedChains, c.now()) {
		return errors.New("agent server certificate expired before its response")
	}
	if resp.StatusCode != http.StatusOK {
		id := ""
		if parsed, err := uuid.Parse(resp.Header.Get("X-Request-ID")); err == nil {
			id = parsed.String()
		}
		return &Error{Status: resp.StatusCode, RequestID: id}
	}
	if media := resp.Header.Get("Content-Type"); media != "application/json" {
		return errors.New("agent server returned a non-JSON response")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read agent response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return errors.New("agent response exceeds transport limit")
	}
	if !validNow(resp.TLS.VerifiedChains, c.now()) {
		return errors.New("agent server certificate expired while reading its response")
	}
	if err := decodeResponse(data, out); err != nil {
		return fmt.Errorf("invalid agent response: %w", err)
	}
	return nil
}
