package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// GPU limits and usage reports (ADR-0030). Every limit counts GPUs of one class held at once.

type teamLimitView struct {
	MaxGPUs int `json:"max_gpus"`
	InUse   int `json:"in_use"` // by everyone in the team: a total, never whose
}

type yourLimitView struct {
	MaxGPUs *int `json:"max_gpus"` // null: no cap beyond the team's
	Own     bool `json:"own"`      // set for this account, instead of the team's cap per person
	InUse   int  `json:"in_use"`
}

type quotaView struct {
	GPUClass         string         `json:"gpu_class"`
	Team             teamLimitView  `json:"team"`
	PerPersonMaxGPUs *int           `json:"per_person_max_gpus"` // null: none
	You              *yourLimitView `json:"you,omitempty"`       // absent for callers without an account
}

type accountLimitView struct {
	UserID   uuid.UUID `json:"user_id"`
	Email    string    `json:"email"`
	GPUClass string    `json:"gpu_class"`
	MaxGPUs  int       `json:"max_gpus"`
	InUse    int       `json:"in_use"`
}

type quotasView struct {
	Items    []quotaView        `json:"items"`
	Accounts []accountLimitView `json:"accounts,omitempty"` // the team's admins only
}

func (s *Server) listQuotas(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	report, err := s.svc.Quotas(r.Context(), p)
	if err != nil {
		return err
	}
	out := quotasView{Items: make([]quotaView, len(report.Rows))}
	for i, row := range report.Rows {
		out.Items[i] = quotaView{GPUClass: row.GPUClass, Team: teamLimitView{MaxGPUs: row.TeamMax, InUse: row.TeamInUse}, PerPersonMaxGPUs: row.PerPerson}
		if p.UserID != uuid.Nil {
			out.Items[i].You = &yourLimitView{MaxGPUs: row.Yours, Own: row.YoursIsOwn, InUse: row.YourInUse}
		}
	}
	for _, a := range report.Accounts {
		out.Accounts = append(out.Accounts, accountLimitView{UserID: a.UserID, Email: a.Email, GPUClass: a.GPUClass, MaxGPUs: a.MaxGPUs, InUse: a.InUse})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// optionalInt tells a field that's absent (unchanged) from one that's null (removed).
type optionalInt struct {
	set   bool
	value *int
}

func (o *optionalInt) UnmarshalJSON(b []byte) error {
	o.set = true
	if bytes.Equal(b, []byte("null")) {
		o.value = nil
		return nil
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	o.value = &n
	return nil
}

func limitText(n *int) string {
	if n == nil {
		return "none"
	}
	return strconv.Itoa(*n)
}

type quotaSetView struct {
	GPUClass         string `json:"gpu_class"`
	MaxGPUs          int    `json:"max_gpus"`
	PerPersonMaxGPUs *int   `json:"per_person_max_gpus"`
}

func (s *Server) changeQuota(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	var in struct {
		MaxGPUs   *int        `json:"max_gpus"`            // the team's quota: the instance's owner only
		PerPerson optionalInt `json:"per_person_max_gpus"` // the cap per person; null removes it
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	if in.MaxGPUs == nil && !in.PerPerson.set {
		return domain.Errorf(domain.CodeInvalid, "give max_gpus, per_person_max_gpus, or both")
	}
	var change []string
	if in.MaxGPUs != nil {
		change = append(change, fmt.Sprintf("team %d", *in.MaxGPUs))
	}
	if in.PerPerson.set {
		change = append(change, "per person "+limitText(in.PerPerson.value))
	}
	noteActivity(r, "", strings.Join(change, ", "))
	q, err := s.svc.SetTeamQuota(r.Context(), p, r.PathValue("class"),
		service.QuotaChange{MaxGPUs: in.MaxGPUs, SetPerPerson: in.PerPerson.set, PerPerson: in.PerPerson.value})
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, quotaSetView{GPUClass: q.GPUClass, MaxGPUs: q.MaxGPUs, PerPersonMaxGPUs: q.MaxPerPerson})
	return nil
}

func (s *Server) setAccountLimit(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "member")
	if err != nil {
		return err
	}
	var in struct {
		MaxGPUs *int `json:"max_gpus"`
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	if in.MaxGPUs == nil {
		return domain.Errorf(domain.CodeInvalid, "give max_gpus; DELETE removes the account's own limit")
	}
	class := r.PathValue("class")
	noteActivity(r, "", fmt.Sprintf("class %s: %d", class, *in.MaxGPUs))
	if err := s.svc.SetAccountLimit(r.Context(), p, id, class, in.MaxGPUs); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_id": id, "gpu_class": class, "max_gpus": *in.MaxGPUs})
	return nil
}

func (s *Server) removeAccountLimit(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "member")
	if err != nil {
		return err
	}
	if err := s.svc.SetAccountLimit(r.Context(), p, id, r.PathValue("class"), nil); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "removed: the team's cap per person applies"})
	return nil
}

type usageRowView struct {
	UserID     *uuid.UUID    `json:"user_id,omitempty"` // absent: workloads made without a local account
	Email      string        `json:"email,omitempty"`
	GPUClass   string        `json:"gpu_class"` // the class that ran
	Region     domain.Region `json:"region"`
	Workloads  int           `json:"workloads"`
	Seconds    int64         `json:"seconds"`
	GPUSeconds int64         `json:"gpu_seconds"`
}

type teamUsageView struct {
	Team       teamView `json:"team"`
	GPUClass   string   `json:"gpu_class"`
	Workloads  int      `json:"workloads"`
	Seconds    int64    `json:"seconds"`
	GPUSeconds int64    `json:"gpu_seconds"`
}

type usageReportView[T any] struct {
	From  time.Time `json:"from"`
	To    time.Time `json:"to"` // not included; hours count once they've ended
	Items []T       `json:"items"`
}

func (s *Server) usagePeriod(r *http.Request) (time.Time, time.Time, error) {
	return s.svc.UsagePeriod(r.URL.Query().Get("from"), r.URL.Query().Get("to"))
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	from, to, err := s.usagePeriod(r)
	if err != nil {
		return err
	}
	rows, err := s.svc.UsageReport(r.Context(), p, from, to)
	if err != nil {
		return err
	}
	out := usageReportView[usageRowView]{From: from, To: to, Items: make([]usageRowView, len(rows))}
	for i, u := range rows {
		out.Items[i] = usageRowView{Email: u.Email, GPUClass: u.GPUClass, Region: u.Region, Workloads: u.Workloads, Seconds: u.Seconds, GPUSeconds: u.GPUSeconds}
		if u.UserID != uuid.Nil {
			id := u.UserID
			out.Items[i].UserID = &id
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) teamsUsage(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	from, to, err := s.usagePeriod(r)
	if err != nil {
		return err
	}
	rows, err := s.svc.TeamsUsage(r.Context(), p, from, to)
	if err != nil {
		return err
	}
	out := usageReportView[teamUsageView]{From: from, To: to, Items: make([]teamUsageView, len(rows))}
	for i, u := range rows {
		out.Items[i] = teamUsageView{Team: toTeamView(u.Team), GPUClass: u.GPUClass, Workloads: u.Workloads, Seconds: u.Seconds, GPUSeconds: u.GPUSeconds}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
