package access

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/redact"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// TokenResolver is implemented by the service. Endpoint requests accept an endpoint key for that
// endpoint (ADR-0032) or an API token, never browser sessions, notebook tickets, or credentials in a
// URL. Either is checked again on every request.
type TokenResolver interface {
	PrincipalForToken(context.Context, string) (domain.Principal, error)
	PrincipalForEndpointKey(ctx context.Context, key string, workload uuid.UUID) (domain.Principal, error)
}

func (s *Server) WithAPITokens(tokens TokenResolver) *Server {
	s.tokens = tokens
	return s
}

func endpointError(w http.ResponseWriter, status int, code, message, requestID string) {
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", retryUnavailable) // OpenAI's SDKs wait this long before retrying
	}
	w.Header().Set("X-Request-ID", requestID)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
		"code": code, "message": message, "request_id": requestID,
	}})
}

func (s *Server) endpoint(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	requestID := uuid.NewString()
	if s.tokens == nil || len(r.Header.Values("Authorization")) != 1 || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		endpointError(w, http.StatusUnauthorized, "unauthenticated", "use an endpoint key or an API token", requestID)
		return
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var p domain.Principal
	var err error
	if strings.HasPrefix(bearer, domain.EndpointKeyPrefix) {
		// A key opens only the endpoint it was made for.
		p, err = s.tokens.PrincipalForEndpointKey(r.Context(), bearer, id)
	} else {
		p, err = s.tokens.PrincipalForToken(r.Context(), bearer)
		if err == nil && p.Via != domain.AuthToken {
			err = domain.Errorf(domain.CodeUnauthenticated, "not an API token")
		}
	}
	if err != nil {
		endpointError(w, http.StatusUnauthorized, "unauthenticated", "invalid or expired endpoint key or API token", requestID)
		return
	}
	if s.fromElsewhere(r) {
		endpointError(w, http.StatusForbidden, "forbidden", "this request came from another site", requestID)
		return
	}
	var workload domain.Workload
	err = s.store.InTx(r.Context(), func(q store.Queries) error {
		tenant, err := q.TenantBySlug(r.Context(), p.TenantSlug)
		if err != nil {
			return err
		}
		workload, err = q.GetWorkload(r.Context(), tenant.ID, id)
		return err
	})
	switch {
	// Another member's endpoint is not found too, exactly like another team's (ADR-0029).
	case domain.IsNotFound(err), err == nil && (!p.Sees(workload) || workload.Kind != domain.KindEndpoint || workload.MachineID == uuid.Nil):
		endpointError(w, http.StatusNotFound, "not_found", "endpoint not found", requestID)
		return
	case err != nil:
		s.log.Error("couldn't read an endpoint", "request_id", requestID, "tenant", p.TenantSlug, "subject", p.Subject, "err", redact.Secrets(err.Error()))
		endpointError(w, http.StatusInternalServerError, "internal", "couldn't read endpoint", requestID)
		return
	case workload.State != domain.StateRunning:
		endpointError(w, http.StatusServiceUnavailable, "unavailable", "endpoint isn't running", requestID)
		return
	}
	if (r.Method != http.MethodGet || r.URL.Path != "/v1/models") &&
		(r.Method != http.MethodPost || (r.URL.Path != "/v1/completions" && r.URL.Path != "/v1/chat/completions")) {
		endpointError(w, http.StatusNotFound, "not_found", "endpoint route not found", requestID)
		return
	}
	token, dial, ok := s.targets.Target(workload.MachineID, id)
	if !ok {
		endpointError(w, http.StatusServiceUnavailable, "unavailable", "endpoint isn't ready on its machine", requestID)
		return
	}
	// A key's rate limit (ADR-0034), taken only by requests that would reach the model server.
	var limit rate
	if p.Via == domain.AuthEndpointKey {
		limit = s.limits.take(p.KeyID, p.KeyRequestsPerMinute, s.now())
		if !limit.allowed {
			s.log.Debug("endpoint request over its key's rate limit", "request_id", requestID, "tenant", p.TenantSlug,
				"subject", p.Actor(), "workload", id, "limit", limit.limit)
			s.recordLimited(p, workload)
			limit.refuse(w, requestID)
			return
		}
	}
	r = r.Clone(r.Context())
	r.Header.Del("Cookie")
	r.Header.Set("X-Request-ID", requestID)
	proxy := s.proxy(dial, token)
	rewrite := proxy.Rewrite
	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		rewrite(pr)
		pr.Out.Header.Set("Authorization", "Bearer "+token)
	}
	modify := proxy.ModifyResponse
	proxy.ModifyResponse = func(resp *http.Response) error {
		if err := modify(resp); err != nil {
			return err
		}
		resp.Header.Set("X-Request-ID", requestID)
		resp.Header.Set("X-Einsora-Served-By", "replica")
		resp.Header.Set("X-Einsora-Region", string(workload.Region))
		resp.Header.Set("X-Einsora-Compute-Class", workload.PlacedClass)
		resp.Header.Set("X-Einsora-Fallback", strconv.FormatBool(workload.PlacedClass != workload.GPUClass))
		resp.Header.Del("Set-Cookie")
		for _, h := range rateHeaders {
			resp.Header.Del(h)
		}
		if limit.limit > 0 {
			limit.setHeaders(resp.Header)
		}
		// Counted once the response ends, with the tokens it reported (ADR-0033).
		status := resp.StatusCode
		meter(resp, func(usage *tokenUsage, how ending) { s.recordInference(p, workload, status, usage, how) })
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		s.log.Warn("couldn't reach an endpoint", "request_id", requestID, "tenant", p.TenantSlug, "subject", p.Subject,
			"workload", id, "err", redact.Secrets(err.Error()))
		endpointError(w, http.StatusBadGateway, "unavailable", "endpoint isn't answering", requestID)
		if errors.Is(err, context.Canceled) {
			// The client went away before an answer: not the model server's error, and not unreported
			// work; its request ID is in the operator's log.
			return
		}
		s.recordInference(p, workload, http.StatusBadGateway, nil, endedBroken)
	}
	s.log.Info("endpoint request", "request_id", requestID, "tenant", p.TenantSlug, "subject", p.Actor(), "workload", id)
	proxy.ServeHTTP(w, r)
}
