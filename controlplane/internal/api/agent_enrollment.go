package api

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

type agentEnrollmentView struct {
	ID        uuid.UUID     `json:"id"`
	MachineID uuid.UUID     `json:"machine_id"`
	Name      string        `json:"name"`
	Region    domain.Region `json:"region"`
	CreatedAt time.Time     `json:"created_at"`
	ExpiresAt time.Time     `json:"expires_at"`
	UsedAt    *time.Time    `json:"used_at,omitempty"`
	RevokedAt *time.Time    `json:"revoked_at,omitempty"`
}

func enrollmentView(e domain.AgentEnrollment) agentEnrollmentView {
	v := agentEnrollmentView{ID: e.ID, MachineID: e.MachineID, Name: e.Name, Region: e.Region, CreatedAt: e.CreatedAt, ExpiresAt: e.ExpiresAt}
	if !e.UsedAt.IsZero() {
		v.UsedAt = &e.UsedAt
	}
	if !e.RevokedAt.IsZero() {
		v.RevokedAt = &e.RevokedAt
	}
	return v
}

func (s *Server) createAgentEnrollment(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	var in service.CreateAgentEnrollmentInput
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	if in.MachineID != uuid.Nil {
		noteActivity(r, in.MachineID.String(), "renewal, region "+string(in.Region))
	} else {
		noteActivity(r, in.Name, "new machine, region "+string(in.Region))
	}
	client := ""
	if s.local != nil {
		var err error
		client, err = s.local.CheckPassword(r)
		if err != nil {
			return err
		}
	}
	e, err := s.svc.CreateAgentEnrollment(r.Context(), p, in, client)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, struct {
		agentEnrollmentView
		Token     string `json:"token"`
		ServerURL string `json:"server_url"`
		CASHA256  string `json:"ca_sha256"`
	}{enrollmentView(e.Enrollment), e.Token, e.ServerURL, e.CASHA256})
	return nil
}

func (s *Server) listAgentEnrollments(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	es, err := s.svc.ListAgentEnrollments(r.Context(), p)
	if err != nil {
		return err
	}
	enabled, region := s.svc.AgentEnrollmentSettings()
	out := struct {
		Items   []agentEnrollmentView `json:"items"`
		Enabled bool                  `json:"enabled"`
		Region  domain.Region         `json:"region,omitempty"`
	}{Items: make([]agentEnrollmentView, 0, len(es)), Enabled: enabled, Region: region}
	for _, e := range es {
		out.Items = append(out.Items, enrollmentView(e))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) revokeAgentEnrollment(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "enrollment")
	if err != nil {
		return err
	}
	if err := s.svc.RevokeAgentEnrollment(r.Context(), p, id); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
	return nil
}

func (s *Server) revokeAgentCertificate(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "machine")
	if err != nil {
		return err
	}
	if err := s.svc.RevokeAgentCertificate(r.Context(), p, id); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
	return nil
}
