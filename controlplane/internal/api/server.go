// Package api is the public REST API (/v1). Handlers are thin: decode, call the service,
// encode. They never touch the store or the cluster directly.
package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

const maxBodyBytes = 1 << 20

type Server struct {
	svc       *service.Service
	auth      auth.Authenticator
	local     *auth.Local // set in local auth mode
	log       *slog.Logger
	ready     func(context.Context) error
	accessURL *url.URL // the access proxy as browsers reach it (ADR-0017, ADR-0036); nil when there's none
	refusals  refusalBudget
}

func New(svc *service.Service, a auth.Authenticator, log *slog.Logger, ready func(context.Context) error) *Server {
	s := &Server{svc: svc, auth: a, log: log, ready: ready}
	s.local, _ = a.(*auth.Local)
	return s
}

// WithAccessURL enables opening workloads through the access proxy, which browsers reach at base:
// a scheme, a host name, and a port. A workload opens at w-<id>.<base's host name>, on base's port.
func (s *Server) WithAccessURL(base url.URL) *Server {
	s.accessURL = &url.URL{Scheme: base.Scheme, Host: base.Host}
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.readyz)

	mux.Handle("GET /v1/catalog", s.authed(s.getCatalog))
	mux.Handle("GET /v1/machines", s.authed(s.listMachines))
	mux.Handle("GET /v1/machines/{id}", s.authed(s.getMachine))
	mux.Handle("POST /v1/machines/{id}/revoke-agent", s.authed(s.revokeAgentCertificate))
	mux.Handle("POST /v1/agent-enrollments", s.authed(s.createAgentEnrollment))
	mux.Handle("GET /v1/agent-enrollments", s.authed(s.listAgentEnrollments))
	mux.Handle("DELETE /v1/agent-enrollments/{id}", s.authed(s.revokeAgentEnrollment))
	mux.Handle("GET /v1/workloads", s.authed(s.listWorkloads))
	mux.Handle("POST /v1/workloads", s.authed(s.createWorkload))
	mux.Handle("GET /v1/workloads/{id}", s.authed(s.getWorkload))
	mux.Handle("POST /v1/workloads/{id}/stop", s.authed(s.workloadAction(s.svc.StopWorkload)))
	mux.Handle("POST /v1/workloads/{id}/start", s.authed(s.workloadAction(s.svc.StartWorkload)))
	mux.Handle("DELETE /v1/workloads/{id}", s.authed(s.workloadAction(s.svc.DeleteWorkload)))
	mux.Handle("POST /v1/workloads/{id}/scale", s.authed(s.scaleWorkload))
	mux.Handle("POST /v1/workloads/{id}/move-back", s.authed(s.workloadAction(s.svc.MoveBack)))
	mux.Handle("GET /v1/workloads/{id}/events", s.authed(s.workloadEvents))
	mux.Handle("GET /v1/workloads/{id}/export", s.authed(s.exportWorkload))
	mux.Handle("GET /v1/workloads/{id}/logs", s.authed(s.workloadOutput))
	mux.Handle("POST /v1/workloads/{id}/access", s.authed(s.openWorkload))
	mux.Handle("GET /v1/auth/me", s.authed(s.me))
	mux.Handle("GET /v1/quotas", s.authed(s.listQuotas))
	mux.Handle("PATCH /v1/quotas/{class}", s.authed(s.changeQuota))
	mux.Handle("GET /v1/usage", s.authed(s.usage))
	mux.Handle("GET /v1/usage/requests", s.authed(s.inferenceUsage))
	mux.Handle("GET /v1/activity", s.authed(s.listActivity))
	mux.Handle("GET /v1/activity/export", s.authed(s.exportActivity))
	if s.local != nil {
		mux.HandleFunc("POST /v1/auth/login", s.login)
		mux.Handle("POST /v1/auth/logout", s.authed(s.logout))
		mux.Handle("POST /v1/auth/password", s.authed(s.changePassword))
		mux.Handle("GET /v1/tokens", s.authed(s.listTokens))
		mux.Handle("POST /v1/tokens", s.authed(s.createToken))
		mux.Handle("DELETE /v1/tokens/{id}", s.authed(s.revokeToken))
		mux.Handle("GET /v1/teams", s.authed(s.listTeams))
		mux.Handle("POST /v1/teams", s.authed(s.createTeam))
		mux.Handle("GET /v1/members", s.authed(s.listMembers))
		mux.Handle("PATCH /v1/members/{id}", s.authed(s.changeMember))
		mux.Handle("GET /v1/invites", s.authed(s.listInvites))
		mux.Handle("POST /v1/invites", s.authed(s.createInvite))
		mux.Handle("DELETE /v1/invites/{id}", s.authed(s.revokeInvite))
		mux.HandleFunc("POST /v1/invites/preview", s.previewInvite)
		mux.HandleFunc("POST /v1/invites/accept", s.acceptInvite)
		mux.Handle("PUT /v1/members/{id}/quotas/{class}", s.authed(s.setAccountLimit))
		mux.Handle("DELETE /v1/members/{id}/quotas/{class}", s.authed(s.removeAccountLimit))
		mux.Handle("GET /v1/usage/teams", s.authed(s.teamsUsage))
		mux.Handle("GET /v1/workloads/{id}/keys", s.authed(s.listEndpointKeys))
		mux.Handle("POST /v1/workloads/{id}/keys", s.authed(s.createEndpointKey))
		mux.Handle("PATCH /v1/workloads/{id}/keys/{key}", s.authed(s.changeEndpointKey))
		mux.Handle("DELETE /v1/workloads/{id}/keys/{key}", s.authed(s.revokeEndpointKey))
	}

	return http.MaxBytesHandler(withRequestID(s.logRequests(s.refuseIdempotencyKeys(mux))), maxBodyBytes)
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, p domain.Principal) error

func (s *Server) authed(h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.auth.Authenticate(r)
		if err != nil {
			s.writeError(w, r, err) // nobody to record it for: the operator's log has it
			return
		}
		record := recorded(r)
		var rec *statusRecorder
		if record {
			rec = &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			w = rec
		}
		// The team it acts in (ADR-0029): another one only for the owner, and only one that exists.
		acting, err := s.svc.InTeam(r.Context(), p, r.Header.Get(TeamHeader))
		if err == nil {
			info := requestInfoFrom(r.Context())
			info.tenant, info.subject = acting.TenantSlug, acting.Subject
			s.log.DebugContext(r.Context(), "request authenticated", info.logAttrs()...)
			run := h
			if idempotentRoutes[r.Pattern] {
				run = s.idempotent(h)
			}
			err = run(w, r, acting)
		} else {
			// Refused: recorded in the caller's own team, saying which team it named.
			acting = p
			noteActivity(r, "", "named the team "+strconv.Quote(r.Header.Get(TeamHeader)))
		}
		if err != nil {
			s.writeError(w, r, err)
		}
		if record {
			s.recordActivity(r, acting, rec.status, err)
		}
	})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.ready(ctx); err != nil {
		s.log.WarnContext(ctx, "not ready", "err", err)
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) getCatalog(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	cat, err := s.svc.VisibleCatalog(r.Context(), p)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toCatalogView(cat))
	return nil
}

func (s *Server) listWorkloads(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	withDeleted, err := includeDeleted(r)
	if err != nil {
		return err
	}
	ws, err := s.svc.ListWorkloads(r.Context(), p, withDeleted)
	if err != nil {
		return err
	}
	items := make([]workloadView, len(ws))
	for i, wl := range ws {
		items[i] = toWorkloadView(wl)
	}
	writeJSON(w, http.StatusOK, listView[workloadView]{Items: items})
	return nil
}

func (s *Server) createWorkload(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	var in service.CreateWorkloadInput
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	what := fmt.Sprintf("%s %q: %d × %s", checked(string(in.Kind)), in.Name, in.GPUCount, checked(in.GPUClass))
	noteActivity(r, "", what)
	wl, err := s.svc.CreateWorkload(r.Context(), p, in)
	if err != nil {
		return err
	}
	if len(wl.Fallback) > 0 { // checked against the catalog
		what += fmt.Sprintf(", or %s after %s", strings.Join(wl.Fallback, " or "), wl.FallbackAfter)
	}
	if wl.Replicas > 1 {
		what += fmt.Sprintf(", %d replicas", wl.Replicas)
	}
	noteActivity(r, wl.ID.String(), what+" in "+string(wl.Region))
	writeJSON(w, http.StatusCreated, toWorkloadView(wl))
	return nil
}

func (s *Server) getWorkload(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "workload")
	if err != nil {
		return err
	}
	withDeleted, err := includeDeleted(r)
	if err != nil {
		return err
	}
	get := s.svc.GetWorkload
	if withDeleted {
		get = s.svc.GetWorkloadHistory
	}
	wl, err := get(r.Context(), p, id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toWorkloadView(wl))
	return nil
}

// includeDeleted reads ?include_deleted=true, which adds deleted workloads so their history stays
// reachable (ADR-0015).
func includeDeleted(r *http.Request) (bool, error) {
	v := r.URL.Query().Get("include_deleted")
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, domain.Errorf(domain.CodeInvalid, "include_deleted must be true or false")
	}
	return b, nil
}

// workloadAction adapts stop, start, delete, and move back. They return 202: the controller does the work.
func (s *Server) workloadAction(fn func(context.Context, domain.Principal, uuid.UUID) (domain.Workload, error)) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
		id, err := pathID(r, "workload")
		if err != nil {
			return err
		}
		wl, err := fn(r.Context(), p, id)
		if err != nil {
			return err
		}
		noteActivity(r, "", strconv.Quote(wl.Name))
		writeJSON(w, http.StatusAccepted, toWorkloadView(wl))
		return nil
	}
}

// scaleWorkload sets how many replicas an endpoint runs, itself included (ADR-0038), as
// Kubernetes' scale subresource does. 202: the controller places or removes them.
func (s *Server) scaleWorkload(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "workload")
	if err != nil {
		return err
	}
	var in struct {
		Replicas int `json:"replicas"`
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	wl, err := s.svc.ScaleEndpoint(r.Context(), p, id, in.Replicas)
	if err != nil {
		return err
	}
	noteActivity(r, "", fmt.Sprintf("%s to %d replica(s)", strconv.Quote(wl.Name), in.Replicas))
	writeJSON(w, http.StatusAccepted, toWorkloadView(wl))
	return nil
}

// pathID is the {id} in the path. One that isn't an ID is simply not found, like a missing one.
func pathID(r *http.Request, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return uuid.Nil, domain.Errorf(domain.CodeNotFound, "%s not found", what)
	}
	return id, nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the writer's Flush and Hijack.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		level := slog.LevelInfo
		if r.Pattern == "GET /healthz" || r.Pattern == "GET /readyz" {
			level = slog.LevelDebug
		}
		attrs := append(requestInfoFrom(r.Context()).logAttrs(),
			"method", r.Method, "route", r.Pattern, "status", rec.status, "duration_ms", time.Since(start).Milliseconds())
		s.log.Log(r.Context(), level, "http request", attrs...)
	})
}
