package api

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Endpoint keys (ADR-0032): a key calls one model endpoint's API, through the access proxy, and
// nothing else. These routes exist only with local accounts.

type endpointKeyView struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	// RequestsPerMinute is the key's rate limit (ADR-0034); 0 for none.
	RequestsPerMinute int `json:"requests_per_minute"`
}

func toEndpointKeyView(k domain.EndpointKey, createdBy string) endpointKeyView { // never the key's hash
	return endpointKeyView{ID: k.ID, Name: k.Name, Prefix: k.Prefix, CreatedBy: createdBy, CreatedAt: k.CreatedAt,
		ExpiresAt: optional(k.ExpiresAt), LastUsedAt: optional(k.LastUsedAt), RevokedAt: optional(k.RevokedAt),
		RequestsPerMinute: k.RequestsPerMinute}
}

// createdEndpointKeyView is the only response that ever contains a key.
type createdEndpointKeyView struct {
	endpointKeyView
	Key string `json:"key"`
}

func (s *Server) listEndpointKeys(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "workload")
	if err != nil {
		return err
	}
	keys, err := s.svc.ListEndpointKeys(r.Context(), p, id)
	if err != nil {
		return err
	}
	items := make([]endpointKeyView, len(keys))
	for i, k := range keys {
		items[i] = toEndpointKeyView(k.Key, k.CreatedByEmail)
	}
	writeJSON(w, http.StatusOK, listView[endpointKeyView]{Items: items})
	return nil
}

func (s *Server) createEndpointKey(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "workload")
	if err != nil {
		return err
	}
	var in struct {
		Name              string `json:"name"`
		ExpiresInDays     int    `json:"expires_in_days"`     // 0: never
		RequestsPerMinute int    `json:"requests_per_minute"` // 0: no limit (ADR-0034)
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	if in.ExpiresInDays < 0 || in.ExpiresInDays > 366 {
		return domain.Errorf(domain.CodeInvalid, "expires_in_days must be between 0 (never) and 366")
	}
	expires := "never expires"
	if in.ExpiresInDays > 0 {
		expires = fmt.Sprintf("expires in %d day(s)", in.ExpiresInDays)
	}
	shown := "(not a valid name)" // the service refuses it; the log keeps only names that could be stored
	if domain.ValidTokenName(in.Name) {
		shown = strconv.Quote(in.Name)
	}
	limit := keyLimitText(in.RequestsPerMinute)
	noteActivity(r, "", shown+", "+expires+", "+limit)
	made, err := s.svc.CreateEndpointKey(r.Context(), p, id, in.Name, time.Duration(in.ExpiresInDays)*24*time.Hour,
		in.RequestsPerMinute)
	if err != nil {
		return err
	}
	noteActivity(r, "", fmt.Sprintf("%q (%s…), %s, %s", made.Key.Name, made.Key.Prefix, expires, limit))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, createdEndpointKeyView{endpointKeyView: toEndpointKeyView(made.Key, p.Email), Key: made.Token})
	return nil
}

// changeEndpointKey sets a key's rate limit (ADR-0034): {"requests_per_minute": N}, 0 for none.
func (s *Server) changeEndpointKey(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "workload")
	if err != nil {
		return err
	}
	keyID, err := uuid.Parse(r.PathValue("key"))
	if err != nil {
		return domain.Errorf(domain.CodeNotFound, "endpoint key not found")
	}
	var in struct {
		RequestsPerMinute *int `json:"requests_per_minute"`
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	if in.RequestsPerMinute == nil {
		return domain.Errorf(domain.CodeInvalid, "requests_per_minute is required: 0 (none) to %d", domain.MaxKeyRequestsPerMinute)
	}
	rpm := *in.RequestsPerMinute
	noteActivity(r, "", "key "+keyID.String()+": "+keyLimitText(rpm))
	if err := s.svc.SetEndpointKeyLimit(r.Context(), p, id, keyID, rpm); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "changed", "requests_per_minute": rpm})
	return nil
}

// keyLimitText describes a key's rate limit for the activity log: the number only when it's one the
// service accepts (it refuses the request otherwise).
func keyLimitText(requestsPerMinute int) string {
	switch {
	case requestsPerMinute == 0:
		return "no rate limit"
	case requestsPerMinute > 0 && requestsPerMinute <= domain.MaxKeyRequestsPerMinute:
		return fmt.Sprintf("%d requests a minute", requestsPerMinute)
	}
	return "(not a valid rate limit)"
}

func (s *Server) revokeEndpointKey(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "workload")
	if err != nil {
		return err
	}
	keyID, err := uuid.Parse(r.PathValue("key"))
	if err != nil {
		return domain.Errorf(domain.CodeNotFound, "endpoint key not found")
	}
	noteActivity(r, "", "key "+keyID.String())
	if err := s.svc.RevokeEndpointKey(r.Context(), p, id, keyID); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
	return nil
}
