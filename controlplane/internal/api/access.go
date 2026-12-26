package api

import (
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

type accessView struct {
	// URL is a notebook's one-time browser link, an endpoint's API-token-protected base URL, or where
	// a VM's SSH connections go.
	URL string `json:"url"`
	// Ticket opens one SSH connection to a VM at URL, sent as "Authorization: Bearer": not in the URL,
	// which logs keep (ADR-0046).
	Ticket    string     `json:"ticket,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// openWorkload gives the caller a running notebook's one-time link, an endpoint's base URL, or a
// VM's SSH address and ticket, through the access proxy at the workload's own host, separate from the
// dashboard: under EINSORA_ACCESS_URL's host name (ADR-0036), or localhost.
func (s *Server) openWorkload(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "workload")
	if err != nil {
		return err
	}
	if s.accessURL == nil {
		return domain.Errorf(domain.CodeInvalid, "opening workloads needs the access proxy, which runs with the agent backend")
	}
	open, err := s.svc.OpenWorkload(r.Context(), p, id)
	if err != nil {
		return err
	}
	host := "w-" + id.String() + "." + s.accessURL.Hostname()
	if port := s.accessURL.Port(); port != "" {
		host = net.JoinHostPort(host, port)
	}
	u := url.URL{Scheme: s.accessURL.Scheme, Host: host}
	grant := accessView{}
	if open.Ticket != "" {
		grant.ExpiresAt = &open.Expires
	}
	switch open.Kind {
	case domain.KindEndpoint:
		u.Path = "/v1"
	case domain.KindVM:
		u.Path, grant.Ticket = "/_einsora/ssh", open.Ticket
	default:
		u.Path, u.RawQuery = "/_einsora/open", url.Values{"ticket": {open.Ticket}}.Encode()
	}
	grant.URL = u.String()
	writeJSON(w, http.StatusCreated, grant)
	return nil
}
