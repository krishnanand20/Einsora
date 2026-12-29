package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agent/protocol"
	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/redact"
)

// Backend is the remote hub interface. In particular, Sync must be Hub.Sync, not the in-process
// Hub.Conn: remote socket paths and worker tokens must never become local proxy targets.
type Backend interface {
	Sync(context.Context, uuid.UUID, protocol.SyncRequest) (protocol.SyncResponse, error)
	Output(context.Context, uuid.UUID, protocol.OutputRequest) (protocol.OutputResponse, error)
}

// Authorize checks registration, certificate revocation, and this server's region from trusted
// state. A signed certificate alone is insufficient. The callback must be safe for concurrent use.
type Authorize func(context.Context, uuid.UUID, *x509.Certificate) error

// Renew issues a machine's next certificate (ADR-0028). It authorizes the request itself, from
// trusted state: the replaced certificate may ask again for an answer that was lost.
type Renew func(context.Context, uuid.UUID, *x509.Certificate, agentidentity.RenewalRequest) (agentidentity.EnrollmentResponse, error)

const (
	maxRequestBytes  = 2 << 20 // includes base64 expansion of a 1 MiB Output request
	maxRenewalBytes  = 16 << 10
	maxResponseBytes = 8 << 20
	renewPath        = "/agent/v1/renew"
)

type handler struct {
	backend   Backend
	authorize Authorize
	renew     Renew
	relayTo   func(uuid.UUID, protocol.Relay)
	relayEach time.Duration // how often a relay is checked again: relayCheckEvery
	relayMin  time.Duration // the least time between a machine's relay set-ups: relayMinInterval
	log       *slog.Logger
	now       func() time.Time
	mu        sync.Mutex
	active    map[uuid.UUID][3]int    // per machine: syncs, other requests, and relay connections being set up
	total     int                     // requests other than syncs in progress, from every machine (maxWorking)
	waiting   int                     // syncs in progress, from every machine (maxWaiting)
	relayAt   map[uuid.UUID]time.Time // when each machine last set up its relay, within relayMin
}

type Options struct {
	Authorize Authorize
	Renew     Renew // nil: machines can't renew over this listener
	// Relay receives each machine's relay connection (ADR-0035), replacing any earlier one; nil:
	// machines can't connect one over this listener.
	Relay func(uuid.UUID, protocol.Relay)
	Log   *slog.Logger
	Now   func() time.Time
}

// NewHandler fails closed without an authorization policy. It refuses requests without a fully
// verified TLS1.3 client certificate, even if accidentally mounted on a plain HTTP listener.
func NewHandler(backend Backend, opts Options) (http.Handler, error) {
	if backend == nil || opts.Authorize == nil {
		return nil, errors.New("agent transport needs a backend and certificate authorization")
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &handler{backend: backend, authorize: opts.Authorize, renew: opts.Renew, relayTo: opts.Relay, relayEach: relayCheckEvery,
		relayMin: relayMinInterval, log: opts.Log, now: opts.Now, active: map[uuid.UUID][3]int{}, relayAt: map[uuid.UUID]time.Time{}}, nil
}

// NewServer supplies bounded headers, body-read time, long-poll writes, and idle connections.
// ServeTLS must be used; certificate material is already in the supplied TLS configuration.
func NewServer(addr string, h http.Handler, config *tls.Config) (*http.Server, error) {
	if h == nil || config == nil || config.MinVersion < tls.VersionTLS13 || config.MaxVersion != 0 && config.MaxVersion < config.MinVersion || config.ClientAuth != tls.RequireAndVerifyClientCert || config.ClientCAs == nil || len(config.Certificates) == 0 {
		return nil, errors.New("agent server requires TLS1.3 and verified client certificates")
	}
	return &http.Server{Addr: addr, Handler: h, TLSConfig: config.Clone(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 45 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}, nil
}

type failure struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
	} `json:"error"`
}

// retryUnavailable is Retry-After, in seconds, on every 503: when to ask again.
const retryUnavailable = "5"

func fail(w http.ResponseWriter, status int, code, id string) {
	body := failure{}
	body.Error.Code, body.Error.Message, body.Error.RequestID = code, "agent request could not be completed", id
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", retryUnavailable)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	requestID := uuid.NewString()
	w.Header().Set("X-Request-ID", requestID)
	w.Header().Set("Cache-Control", "no-store")
	if r.TLS == nil || !r.TLS.HandshakeComplete || r.TLS.Version < tls.VersionTLS13 || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		fail(w, http.StatusUnauthorized, "unauthenticated", requestID)
		return
	}
	leaf := r.TLS.VerifiedChains[0][0]
	if !validNow(r.TLS.VerifiedChains, h.now()) {
		fail(w, http.StatusUnauthorized, "unauthenticated", requestID)
		return
	}
	id, err := MachineID(leaf)
	if err != nil {
		fail(w, http.StatusUnauthorized, "unauthenticated", requestID)
		return
	}
	class := 1
	switch r.URL.Path {
	case "/agent/v1/sync":
		class = 0
	case relayPath:
		class = 2
		if wait := h.relaySoon(id, false); wait > 0 { // before the store is asked anything
			tooSoon(w, wait, requestID)
			return
		}
	}
	if !h.acquire(id, class) {
		w.Header().Set("Retry-After", "1")
		fail(w, http.StatusTooManyRequests, "agent_busy", requestID)
		return
	}
	defer h.release(id, class)
	// Renewal authorizes itself: the certificate it replaced may ask again for a lost answer.
	renew := r.URL.Path == renewPath && h.renew != nil
	if !renew {
		if err := h.authorize(r.Context(), id, leaf); err != nil {
			fail(w, http.StatusForbidden, "agent_not_authorized", requestID)
			return
		}
	}
	if r.URL.Path == relayPath {
		h.relay(w, r, id, leaf, requestID)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed", requestID)
		return
	}
	if r.URL.Path != "/agent/v1/sync" && r.URL.Path != "/agent/v1/output" && !renew {
		fail(w, http.StatusNotFound, "not_found", requestID)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" || r.URL.Fragment != "" {
		fail(w, http.StatusBadRequest, "invalid_request", requestID)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "invalid_request", requestID)
		return
	}
	limit := int64(maxRequestBytes)
	if renew {
		limit = maxRenewalBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	var response any
	switch r.URL.Path {
	case renewPath:
		var req agentidentity.RenewalRequest
		if err = decode(r.Body, &req); err == nil {
			response, err = h.renew(r.Context(), id, leaf, req)
		}
	case "/agent/v1/sync":
		w.Header().Set(progressHeader, "1")
		var req protocol.SyncRequest
		if err = decode(r.Body, &req); err == nil && req.Version != protocol.Version {
			err = &inputError{errors.New("unsupported agent protocol")}
		}
		if err == nil {
			if !h.authorizedNow(w, r, id, leaf, requestID) {
				return
			}
			response, err = h.backend.Sync(r.Context(), id, req)
		}
	case "/agent/v1/output":
		var req protocol.OutputRequest
		if err = decode(r.Body, &req); err == nil && req.Version != protocol.Version {
			err = &inputError{errors.New("unsupported agent protocol")}
		}
		if err == nil {
			err = checkOutputSize(req)
		}
		if err == nil {
			if !h.authorizedNow(w, r, id, leaf, requestID) {
				return
			}
			response, err = h.backend.Output(r.Context(), id, req)
		}
	}
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		var tooLarge *http.MaxBytesError
		var de *domain.Error
		status, code := http.StatusServiceUnavailable, "temporarily_unavailable"
		switch {
		case errors.As(err, &tooLarge):
			status, code = http.StatusRequestEntityTooLarge, "invalid_request"
		case errors.As(err, &de):
			switch {
			case de.Code == domain.CodeInvalid:
				status, code = http.StatusBadRequest, "invalid_request"
			case renew && de.Code == domain.CodeUnauthenticated:
				status, code = http.StatusForbidden, "agent_not_authorized"
			case renew && de.Code == domain.CodeConflict:
				status, code = http.StatusConflict, "not_due"
			case domain.IsNotFound(err):
				status, code = http.StatusNotFound, "not_found"
			}
		case response == nil: // Decode/version errors are identified separately below.
			if isInputError(err) {
				status, code = http.StatusBadRequest, "invalid_request"
			}
		}
		h.log.Warn("agent request failed", "request_id", requestID, "machine", id, "err", redact.Secrets(err.Error()))
		fail(w, status, code, requestID)
		return
	}
	// A certificate revoked during a long poll cannot receive the resulting desired state. A
	// renewal has just replaced the certificate that asked, inside its own authorization.
	if !renew && !h.authorizedNow(w, r, id, leaf, requestID) {
		return
	}
	data, err := json.Marshal(response)
	if err != nil || len(data) > maxResponseBytes {
		fail(w, http.StatusInternalServerError, "response_unavailable", requestID)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(data, '\n'))
}

func (h *handler) authorizedNow(w http.ResponseWriter, r *http.Request, id uuid.UUID, leaf *x509.Certificate, requestID string) bool {
	if !validNow(r.TLS.VerifiedChains, h.now()) {
		fail(w, http.StatusUnauthorized, "unauthenticated", requestID)
		return false
	}
	if err := h.authorize(r.Context(), id, leaf); err != nil {
		fail(w, http.StatusForbidden, "agent_not_authorized", requestID)
		return false
	}
	return true
}

// progressHeader says, on every answer to a sync, that this control plane takes protocol.Status.Progress
// (ADR-0049). Both sides refuse fields they don't know, and ignore headers they don't, so agents and
// control planes from before it keep working with newer ones.
const progressHeader = "X-Einsora-Agent-Progress"

const (
	// maxWorking bounds the requests other than syncs in progress at once, from every machine together.
	maxWorking = 128
	// maxWaiting bounds the syncs in progress at once, from every machine together: far more machines
	// than a Lab has, each waiting in its sync.
	maxWaiting = 4096
)

// Admission happens before authorization store reads or body decoding. A machine has separate
// room for Sync, Output, and setting up its relay, two of each, so long polls cannot monopolize its
// output path or other machines. Every online machine waits in a sync almost all the time, so syncs
// are bounded on their own, as long-running requests are in Kubernetes (maxWaiting), apart from the
// requests that work (maxWorking). A relay connection leaves its room once set up: it's the hub's then.
func (h *handler) acquire(id uuid.UUID, class int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	counts := h.active[id]
	if (class == 0 && h.waiting >= maxWaiting) || (class != 0 && h.total >= maxWorking) || counts[class] >= 2 {
		return false
	}
	counts[class]++
	h.active[id] = counts
	if class == 0 {
		h.waiting++
	} else {
		h.total++
	}
	return true
}
func (h *handler) release(id uuid.UUID, class int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	counts := h.active[id]
	counts[class]--
	if class == 0 {
		h.waiting--
	} else {
		h.total--
	}
	if counts[0]+counts[1]+counts[2] == 0 {
		delete(h.active, id)
	} else {
		h.active[id] = counts
	}
}

// TLS validates dates at handshake time; active keep-alive/HTTP2 connections can outlive them.
func validNow(chains [][]*x509.Certificate, now time.Time) bool {
	for _, chain := range chains {
		valid := len(chain) > 0
		for _, cert := range chain {
			if cert == nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
				valid = false
				break
			}
		}
		if valid {
			return true
		}
	}
	return false
}

func checkOutputSize(req protocol.OutputRequest) error {
	if len(req.Chunks) > protocol.MaxOutputChunks {
		return &inputError{errors.New("too many output chunks")}
	}
	total := 0
	for _, chunk := range req.Chunks {
		if len(chunk.Data) > protocol.MaxOutputChunk {
			return &inputError{errors.New("oversized output chunk")}
		}
		total += len(chunk.Data)
	}
	if total > protocol.MaxOutputRequest {
		return &inputError{errors.New("oversized output request")}
	}
	return nil
}

type inputError struct{ cause error }

func (e *inputError) Error() string { return "invalid agent JSON request" }
func (e *inputError) Unwrap() error { return e.cause }
func isInputError(err error) bool   { var input *inputError; return errors.As(err, &input) }
func decode(r io.Reader, out any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return &inputError{err}
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return &inputError{errors.New("trailing agent JSON")}
	}
	return nil
}

// bytes is used here rather than handing a decoder an unbounded response body in the client.
func decodeResponse(data []byte, out any) error { return decode(bytes.NewReader(data), out) }
