package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/agentidentity"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

type Enroll func(context.Context, string, agentidentity.EnrollmentRequest) (agentidentity.EnrollmentResponse, error)

// NewEnrollmentServer adds one token-authenticated bootstrap route. TLS verifies a client
// certificate whenever supplied; Sync/Output still require verified mTLS in their handler.
func NewEnrollmentServer(addr string, remote http.Handler, enroll Enroll, server tls.Certificate, roots *x509.CertPool, log *slog.Logger) (*http.Server, error) {
	if remote == nil || enroll == nil {
		return nil, errors.New("agent enrollment needs authenticated transport and enrollment service")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	config, err := ServerTLS(server, roots)
	if err != nil {
		return nil, err
	}
	config.ClientAuth = tls.VerifyClientCertIfGiven
	slots := make(chan struct{}, 16)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/enroll" {
			remote.ServeHTTP(w, r)
			return
		}
		id := uuid.NewString()
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("Cache-Control", "no-store")
		if r.TLS == nil || !r.TLS.HandshakeComplete || r.TLS.Version < tls.VersionTLS13 {
			fail(w, 401, "unauthenticated", id)
			return
		}
		if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" {
			fail(w, 400, "invalid_request", id)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "1")
			fail(w, 429, "agent_busy", id)
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || len(token) != 47 || !strings.HasPrefix(token, "eet_") {
			fail(w, 401, "unauthenticated", id)
			return
		}
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			fail(w, 400, "invalid_request", id)
			return
		}
		body := http.MaxBytesReader(w, r.Body, 16<<10)
		defer func() { _ = body.Close() }()
		decoder := json.NewDecoder(body)
		decoder.DisallowUnknownFields()
		var in agentidentity.EnrollmentRequest
		if err := decoder.Decode(&in); err != nil {
			fail(w, 400, "invalid_request", id)
			return
		}
		if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
			fail(w, 400, "invalid_request", id)
			return
		}
		out, err := enroll(r.Context(), token, in)
		if err != nil {
			status := http.StatusInternalServerError
			switch code, _ := domain.CodeOf(err); code {
			case domain.CodeUnauthenticated, domain.CodeNotFound:
				status = 401
			case domain.CodeInvalid:
				status = 400
			case domain.CodeConflict:
				status = 409
			}
			fail(w, status, "enrollment_refused", id)
			// Neither the bearer credential nor CSR/error text enters operator logs.
			log.WarnContext(r.Context(), "agent enrollment refused", "request_id", id, "status", status)
			return
		}
		log.InfoContext(r.Context(), "machine agent enrolled", "request_id", id, "machine_id", out.MachineID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(out)
	})
	return &http.Server{Addr: addr, Handler: h, TLSConfig: config, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 45 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}, nil
}
