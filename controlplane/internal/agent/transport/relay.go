package transport

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
)

// The relay (ADR-0035): an agent dials out a second connection, upgrades it to relayProtocol, and
// from then on serves HTTP/2 on it, roles reversed: the control plane is the client, and each stream
// it opens is one connection to one of the machine's workloads. Nothing listens on the machine, so
// it works behind NAT. The control plane names a workload; the agent connects the stream to that
// workload's own Unix socket, only for one it runs and that's ready, so a stream reaches nothing
// else on the machine.

const (
	relayPath     = "/agent/v1/relay"
	relayProtocol = "einsora-relay/1"
	relayStream   = "/relay/v1/workloads/"
	// relayCheckEvery is how often a tunnel's certificate and machine are checked again: a revoked
	// machine's tunnel ends within it.
	relayCheckEvery = 10 * time.Second
	// relayPing is how long a quiet tunnel waits before checking its other end is there, and
	// relayPingTimeout how long it waits for the answer before closing.
	relayPing        = 30 * time.Second
	relayPingTimeout = 15 * time.Second
	// relayStreams bounds the connections open at once through one machine's tunnel.
	relayStreams = 256
	// relaySetup bounds connecting the tunnel, and opening a workload's socket for a stream.
	relaySetup = 10 * time.Second
	// relayLongest is the longest an agent waits before connecting again.
	relayLongest = time.Minute
	// relayMinInterval is the least time between a machine's relay set-ups: a sooner one is refused
	// (429, with Retry-After), so an agent that keeps dropping its relay can't keep the listener busy,
	// or keep replacing its own relay. An agent never connects sooner itself.
	relayMinInterval = 5 * time.Second
)

// Tunnel is a machine's relay connection, on the control plane: it opens connections to the
// machine's workloads.
type Tunnel struct {
	cc   *http.ClientConn
	done chan struct{}
	once sync.Once
}

var _ protocol.Relay = (*Tunnel)(nil)

// newTunnel speaks HTTP/2, as the client, on conn, which the agent dialed.
func newTunnel(conn net.Conn) (*Tunnel, error) {
	var used atomic.Bool
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true) // already inside the agent's TLS connection
	tr := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used.Swap(true) {
				return nil, errors.New("a relay tunnel is one connection")
			}
			return conn, nil
		},
		Protocols:          &protocols,
		DisableCompression: true,
		HTTP2:              &http.HTTP2Config{SendPingTimeout: relayPing, PingTimeout: relayPingTimeout, StrictMaxConcurrentRequests: true},
	}
	cc, err := tr.NewClientConn(context.Background(), "http", "relay:80")
	if err != nil {
		return nil, fmt.Errorf("relay tunnel: %w", err)
	}
	t := &Tunnel{cc: cc, done: make(chan struct{})}
	cc.SetStateHook(func(cc *http.ClientConn) {
		if cc.Err() != nil {
			t.end()
		}
	})
	return t, nil
}

func (t *Tunnel) end() { t.once.Do(func() { close(t.done) }) }

// Done is closed once the tunnel has ended.
func (t *Tunnel) Done() <-chan struct{} { return t.done }

// Close ends the tunnel and every connection through it.
func (t *Tunnel) Close() error {
	err := t.cc.Close()
	t.end()
	return err
}

// Dial opens a connection to workload's server on the tunnel's machine: one stream, whose request
// body carries what's written and whose response body what's read.
func (t *Tunnel) Dial(ctx context.Context, workload uuid.UUID) (net.Conn, error) {
	streamCtx, cancel := context.WithCancel(context.Background()) // the stream outlives ctx, which only bounds opening it
	stop := context.AfterFunc(ctx, cancel)
	in, out := io.Pipe()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, "http://relay"+relayStream+workload.String(), in)
	if err != nil {
		cancel()
		return nil, err
	}
	resp, err := t.cc.RoundTrip(req)
	if !stop() { // ctx ended while opening
		if err == nil {
			_ = resp.Body.Close()
		}
		cancel()
		_ = out.Close()
		return nil, fmt.Errorf("relay: %w", context.Cause(ctx))
	}
	if err != nil {
		cancel()
		_ = out.Close()
		return nil, fmt.Errorf("relay: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		_ = out.Close()
		return nil, fmt.Errorf("relay: the machine didn't connect to the workload (HTTP %d)", resp.StatusCode)
	}
	return &streamConn{r: resp.Body, w: out, cancel: cancel}, nil
}

// streamConn is one connection through a tunnel. It has no deadlines: it ends when either side
// closes it, or the tunnel ends.
type streamConn struct {
	r      io.ReadCloser
	w      *io.PipeWriter
	cancel context.CancelFunc
	once   sync.Once
}

func (c *streamConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *streamConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *streamConn) Close() error {
	c.once.Do(func() {
		_ = c.w.Close()
		_ = c.r.Close()
		c.cancel()
	})
	return nil
}
func (c *streamConn) LocalAddr() net.Addr              { return relayAddr{} }
func (c *streamConn) RemoteAddr() net.Addr             { return relayAddr{} }
func (c *streamConn) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (c *streamConn) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (c *streamConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

type relayAddr struct{}

func (relayAddr) Network() string { return "relay" }
func (relayAddr) String() string  { return "relay" }

// plainConn hides that a connection is TLS: inside it, the relay speaks HTTP/2 without TLS of its
// own, which HTTP servers and clients otherwise refuse on a TLS connection that negotiated HTTP/1.1.
type plainConn struct{ net.Conn }

// relay takes over a machine's relay connection: from now on it's a Tunnel, checked again every
// relayCheckEvery, until it ends or the machine's certificate or registration is no longer valid.
func (h *handler) relay(w http.ResponseWriter, r *http.Request, id uuid.UUID, leaf *x509.Certificate, requestID string) {
	if h.relayTo == nil {
		fail(w, http.StatusNotFound, "not_found", requestID)
		return
	}
	if r.Method != http.MethodPost || r.ProtoMajor != 1 || r.ContentLength != 0 || r.URL.RawQuery != "" || r.URL.ForceQuery ||
		!headerHas(r.Header, "Connection", "upgrade") || !strings.EqualFold(r.Header.Get("Upgrade"), relayProtocol) {
		fail(w, http.StatusBadRequest, "invalid_request", requestID)
		return
	}
	if wait := h.relaySoon(id, true); wait > 0 { // another got in since the first check
		tooSoon(w, wait, requestID)
		return
	}
	chains := r.TLS.VerifiedChains
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", requestID)
		return
	}
	if buffered.Reader.Buffered() > 0 { // it spoke before the switch
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Now().Add(relaySetup))
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+relayProtocol+
		"\r\nX-Request-ID: "+requestID+"\r\n\r\n"); err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{}) // the server's request deadlines don't apply from now on
	t, err := newTunnel(plainConn{conn})
	if err != nil {
		_ = conn.Close()
		h.log.Warn("machine relay failed", "request_id", requestID, "machine", id, "err", err)
		return
	}
	h.log.Info("machine relay connected", "request_id", requestID, "machine", id)
	h.relayTo(id, t)
	go h.watchRelay(t, id, leaf, chains, requestID)
}

// relaySoon is how long machine id must wait before it may set up its relay again: once per
// relayMin. With take, a set-up that may go ahead counts from now. Only set-ups that passed
// authorization count, so a revoked certificate can't hold its machine's relay off.
func (h *handler) relaySoon(id uuid.UUID, take bool) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if last, ok := h.relayAt[id]; ok {
		if wait := h.relayMin - now.Sub(last); wait > 0 {
			return wait
		}
	}
	if take && h.relayMin > 0 {
		for m, at := range h.relayAt {
			if now.Sub(at) >= h.relayMin {
				delete(h.relayAt, m)
			}
		}
		h.relayAt[id] = now
	}
	return 0
}

// tooSoon refuses a relay set-up that came sooner than relayMin after the machine's last, saying
// when to come back.
func tooSoon(w http.ResponseWriter, wait time.Duration, requestID string) {
	w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
	fail(w, http.StatusTooManyRequests, "relay_too_soon", requestID)
}

func (h *handler) watchRelay(t *Tunnel, id uuid.UUID, leaf *x509.Certificate, chains [][]*x509.Certificate, requestID string) {
	tick := time.NewTicker(h.relayEach)
	defer tick.Stop()
	for {
		select {
		case <-t.Done():
			h.log.Info("machine relay disconnected", "request_id", requestID, "machine", id)
			return
		case <-tick.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), relaySetup)
		err := h.authorize(ctx, id, leaf)
		cancel()
		if err != nil || !validNow(chains, h.now()) {
			h.log.Warn("machine relay closed: its certificate or registration is no longer valid", "request_id", requestID, "machine", id)
			_ = t.Close()
			return
		}
	}
}

// headerHas reports whether header name lists token, case aside.
func headerHas(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for part := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// Relay keeps this machine's relay connection open until ctx ends, connecting again with backoff
// whenever it fails or ends (ADR-0035). socket is the Unix socket of a workload this agent runs and
// that's ready, or false: no stream reaches anything else.
func (c *Conn) Relay(ctx context.Context, socket func(uuid.UUID) (string, bool), log *slog.Logger) error {
	wait := time.Second
	var connected time.Time // when the relay last connected
	for ctx.Err() == nil {
		conn, err := c.dialRelay(ctx)
		var asked time.Duration
		var refused *Error
		if err == nil {
			log.Info("relay connected")
			connected = time.Now()
			serveRelay(ctx, conn, socket, log)
			if time.Since(connected) > relayLongest {
				wait = time.Second // it worked for a while: connect again soon
			}
		} else if errors.As(err, &refused) {
			asked = refused.RetryAfter
		}
		jittered := wait/2 + rand.N(wait/2+1) //nolint:gosec // jitter, not a secret
		delay := relayDelay(jittered, time.Since(connected), c.relayMin, asked)
		switch {
		case ctx.Err() != nil:
		case err == nil:
			log.Info("relay disconnected; connecting again", "in", delay)
		default:
			log.Warn("relay connection failed; trying again", "in", delay, "err", err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		wait = min(2*wait, relayLongest)
	}
	return nil
}

// relayDelay is how long an agent waits before connecting its relay again: its backoff, with jitter;
// at least until minGap has passed since it last connected (since), which the control plane holds it
// to; and at least as long as the control plane asked, up to relayLongest.
func relayDelay(jittered, since, minGap, asked time.Duration) time.Duration {
	return max(jittered, minGap-since, min(asked, relayLongest))
}

func (c *Conn) dialRelay(ctx context.Context) (net.Conn, error) {
	u, err := url.Parse(c.base)
	if err != nil {
		return nil, err
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "443")
	}
	cfg := c.tls.Clone()
	cfg.Certificates = []tls.Certificate{*c.cert.Load()}
	cfg.NextProtos = []string{"http/1.1"} // the switch to the relay is an HTTP/1.1 upgrade
	dialCtx, cancel := context.WithTimeout(ctx, relaySetup)
	defer cancel()
	d := tls.Dialer{NetDialer: &net.Dialer{KeepAlive: 30 * time.Second}, Config: cfg}
	raw, err := d.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("relay: %w", err)
	}
	conn := raw.(*tls.Conn)
	if !validNow(conn.ConnectionState().VerifiedChains, c.now()) {
		_ = conn.Close()
		return nil, errors.New("relay: the control plane's certificate is no longer valid")
	}
	stop := context.AfterFunc(dialCtx, func() { _ = conn.Close() })
	defer stop()
	req, err := http.NewRequestWithContext(dialCtx, http.MethodPost, c.base+relayPath, nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", relayProtocol)
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("relay: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("relay: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Upgrade"), relayProtocol) {
		_ = conn.Close()
		id := ""
		if parsed, err := uuid.Parse(resp.Header.Get("X-Request-ID")); err == nil {
			id = parsed.String()
		}
		refused := &Error{Status: resp.StatusCode, RequestID: id}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && resp.StatusCode == http.StatusTooManyRequests && s > 0 {
			refused.RetryAfter = time.Duration(min(s, int(relayLongest/time.Second))) * time.Second
		}
		return nil, refused
	}
	if !stop() { // dialCtx ended as the switch arrived
		return nil, fmt.Errorf("relay: %w", context.Cause(dialCtx))
	}
	return &bufferedConn{Conn: conn, r: br}, nil
}

// bufferedConn reads what the switch's reader already took before the rest of the connection.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// serveRelay serves the control plane's streams on conn until it ends, or ctx does.
func serveRelay(ctx context.Context, conn net.Conn, socket func(uuid.UUID) (string, bool), log *slog.Logger) {
	l := &oneConn{conn: conn, done: make(chan struct{})}
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Handler:           relayHandler{socket: socket, log: log},
		Protocols:         &protocols,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: relayStreams, SendPingTimeout: relayPing, PingTimeout: relayPingTimeout},
		ReadHeaderTimeout: relaySetup,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		ConnState: func(_ net.Conn, s http.ConnState) {
			if s == http.StateClosed || s == http.StateHijacked {
				_ = l.Close()
			}
		},
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	_ = srv.Serve(l)
	_ = conn.Close()
}

// oneConn is a listener of one connection: the relay's.
type oneConn struct {
	mu   sync.Mutex
	conn net.Conn
	done chan struct{}
	once sync.Once
}

func (l *oneConn) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c != nil {
		return plainConn{c}, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConn) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *oneConn) Addr() net.Addr { return relayAddr{} }

// relayHandler connects each stream to the workload it names, on this machine.
type relayHandler struct {
	socket func(uuid.UUID) (string, bool)
	log    *slog.Logger
}

func (h relayHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	text, ok := strings.CutPrefix(r.URL.Path, relayStream)
	id, err := uuid.Parse(text)
	if r.Method != http.MethodPost || !ok || err != nil || id.String() != text {
		http.NotFound(w, r)
		return
	}
	socket, ok := h.socket(id)
	if !ok {
		h.log.Debug("relay: no ready workload by that ID here", "workload", id)
		http.NotFound(w, r)
		return
	}
	dialCtx, cancel := context.WithTimeout(r.Context(), relaySetup)
	c, err := (&net.Dialer{}).DialContext(dialCtx, "unix", socket)
	cancel()
	if err != nil {
		h.log.Warn("relay: couldn't reach a workload's server", "workload", id, "err", err)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer func() { _ = c.Close() }()
	// Once the control plane closes the stream, the workload's side goes too, whatever the workload is
	// doing: one that never closes its own would otherwise keep the stream, one of the machine's 256.
	stop := context.AfterFunc(r.Context(), func() { _ = c.Close() })
	defer stop()
	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	if rc.Flush() != nil {
		return
	}
	go func() {
		_, _ = io.Copy(c, r.Body)
		if uc, ok := c.(*net.UnixConn); ok {
			_ = uc.CloseWrite() // the control plane is done sending
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil || rc.Flush() != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
