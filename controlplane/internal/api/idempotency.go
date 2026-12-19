package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// IdempotencyKeyHeader makes a request safe to send again (ADR-0037, the IETF's Idempotency-Key
// draft): the same key and request get the first answer, with ReplayedHeader, and run only once.
const (
	IdempotencyKeyHeader = "Idempotency-Key"
	ReplayedHeader       = "Idempotent-Replayed"
)

// idempotentRoutes take an Idempotency-Key. Their answers hold no secrets, so they can be kept:
// routes that answer with a token, a key, or a link never take one. Any other route refuses the
// header, rather than ignore it and leave a client thinking it's safe to send again.
var idempotentRoutes = map[string]bool{
	"POST /v1/workloads":                true,
	"POST /v1/workloads/{id}/stop":      true,
	"POST /v1/workloads/{id}/start":     true,
	"POST /v1/workloads/{id}/scale":     true,
	"POST /v1/workloads/{id}/move-back": true,
}

// refuseIdempotencyKeys answers 400 to a request with an Idempotency-Key for a route that doesn't
// take one. Unknown routes go on to their 404.
func (s *Server) refuseIdempotencyKeys(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, sent := r.Header[IdempotencyKeyHeader]; sent {
			if _, pattern := mux.Handler(r); pattern != "" && !idempotentRoutes[pattern] {
				s.writeError(w, r, domain.Errorf(domain.CodeInvalid,
					"%s isn't accepted here: only when launching, stopping, starting, scaling, or moving back a workload", IdempotencyKeyHeader))
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// idempotencyKey reads the header: one value, 1 to 255 visible ASCII characters, optionally
// quoted, as the draft's structured-field string.
func idempotencyKey(r *http.Request) (key string, sent bool, err error) {
	values := r.Header.Values(IdempotencyKeyHeader)
	if len(values) == 0 {
		return "", false, nil
	}
	key = values[0]
	if len(key) >= 2 && strings.HasPrefix(key, `"`) && strings.HasSuffix(key, `"`) {
		key = key[1 : len(key)-1]
	}
	valid := len(values) == 1 && len(key) >= 1 && len(key) <= 255 && strings.IndexFunc(key, func(c rune) bool {
		return c < 0x21 || c > 0x7e || c == '"' || c == '\\'
	}) < 0
	if !valid {
		return "", true, domain.Errorf(domain.CodeInvalid,
			"%s must be one value of 1 to 255 visible ASCII characters, such as a UUID", IdempotencyKeyHeader)
	}
	return key, true, nil
}

// idempotent runs h at most once per Idempotency-Key and request, and sends its answer again to a
// request that repeats it. Only answers below 400 are kept; a failed request can be sent again.
func (s *Server) idempotent(h handlerFunc) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
		key, sent, err := idempotencyKey(r)
		if err != nil || !sent {
			if err != nil {
				return err
			}
			return h(w, r, p)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return domain.Errorf(domain.CodeInvalid, "request body is too large or couldn't be read")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		hash := sha256.New()
		_, _ = fmt.Fprintf(hash, "%s %s?%s\n", r.Method, r.URL.Path, r.URL.RawQuery)
		_, _ = hash.Write(body)

		answer, claimed, err := s.svc.ClaimIdempotencyKey(r.Context(), p, key, hex.EncodeToString(hash.Sum(nil)))
		if err != nil {
			return err
		}
		if answer != nil {
			target := ""
			var v struct {
				ID uuid.UUID `json:"id"`
			}
			if json.Unmarshal(answer.Body, &v) == nil && v.ID != uuid.Nil {
				// Only to someone who can still see it: after a change of role or account, a kept
				// answer is refused as for any workload they can't see (rule 8).
				if _, err := s.svc.GetWorkloadHistory(r.Context(), p, v.ID); err != nil {
					return err
				}
				target = v.ID.String()
			}
			noteActivity(r, target, "sent again with the same "+IdempotencyKeyHeader+": answered as the first time, and nothing ran again")
			w.Header().Set(ReplayedHeader, "true")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(answer.Status)
			_, _ = w.Write(answer.Body) //nolint:gosec // the API's own JSON answer, kept from the first request, sent as application/json as it was then
			return nil
		}

		rec := &answerRecorder{ResponseWriter: w}
		herr := h(rec, r, p)
		status := rec.status
		if herr != nil || rec.tooLarge {
			status = 0 // an error (written after this returns), or too large: nothing to keep
		}
		// The answer has gone out; keep it even if the client has gone.
		ctx := context.WithoutCancel(r.Context())
		if err := s.svc.FinishIdempotencyKey(ctx, p, key, claimed, status, rec.body.Bytes()); err != nil {
			s.log.WarnContext(ctx, "couldn't keep the answer to an idempotent request; the key frees itself when it goes stale",
				append(requestInfoFrom(r.Context()).logAttrs(), "err", service.RedactSecrets(err.Error()))...)
		}
		return herr
	}
}

// answerRecorder passes an answer through and keeps a copy, up to service.MaxIdempotentAnswer.
type answerRecorder struct {
	http.ResponseWriter
	status   int
	body     bytes.Buffer
	tooLarge bool
}

func (a *answerRecorder) WriteHeader(code int) {
	if a.status == 0 {
		a.status = code
	}
	a.ResponseWriter.WriteHeader(code)
}

func (a *answerRecorder) Write(b []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	if !a.tooLarge {
		if a.body.Len()+len(b) > service.MaxIdempotentAnswer {
			a.tooLarge = true
			a.body.Reset()
		} else {
			a.body.Write(b)
		}
	}
	return a.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the writer's Flush and Hijack.
func (a *answerRecorder) Unwrap() http.ResponseWriter { return a.ResponseWriter }
