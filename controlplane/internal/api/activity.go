package api

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// The activity log (ADR-0031). authed records every request that changes something, and the reads
// that hand out a team's data in bulk, after the handler has run, whether it succeeded or was
// refused. Sign-in and accepting an invite record themselves. Request bodies are never recorded:
// handlers note what matters, from checked values (noteActivity).

// activityActions names each action. A changing route missing here is still recorded, as
// "api <route>": nothing is dropped.
var activityActions = map[string]string{
	"POST /v1/workloads":                     "workload.create",
	"POST /v1/workloads/{id}/stop":           "workload.stop",
	"POST /v1/workloads/{id}/start":          "workload.start",
	"POST /v1/workloads/{id}/scale":          "workload.scale",
	"POST /v1/workloads/{id}/move-back":      "workload.move_back",
	"DELETE /v1/workloads/{id}":              "workload.delete",
	"POST /v1/workloads/{id}/access":         "workload.open",
	"GET /v1/workloads/{id}/export":          "workload.export",
	"POST /v1/machines/{id}/revoke-agent":    "machine.revoke",
	"POST /v1/agent-enrollments":             "machine.enrollment_create",
	"DELETE /v1/agent-enrollments/{id}":      "machine.enrollment_revoke",
	"POST /v1/auth/logout":                   "session.sign_out",
	"POST /v1/auth/password":                 "password.change",
	"POST /v1/tokens":                        "token.create",
	"DELETE /v1/tokens/{id}":                 "token.revoke",
	"POST /v1/teams":                         "team.create",
	"PATCH /v1/members/{id}":                 "member.change",
	"POST /v1/invites":                       "invite.create",
	"DELETE /v1/invites/{id}":                "invite.revoke",
	"PATCH /v1/quotas/{class}":               "quota.change",
	"PUT /v1/members/{id}/quotas/{class}":    "limit.set",
	"DELETE /v1/members/{id}/quotas/{class}": "limit.remove",
	"GET /v1/activity/export":                "activity.export",
	"POST /v1/workloads/{id}/keys":           "endpoint_key.create",
	"PATCH /v1/workloads/{id}/keys/{key}":    "endpoint_key.change",
	"DELETE /v1/workloads/{id}/keys/{key}":   "endpoint_key.revoke",
}

// recordedReads are the reads that hand out a whole record: they're in the log too.
var recordedReads = map[string]bool{"GET /v1/workloads/{id}/export": true, "GET /v1/activity/export": true}

func recorded(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return recordedReads[r.Pattern]
	}
	return true
}

// noteActivity says what the request is about, for the activity log: values from the request, which
// the log cleans (no control characters, credentials in text redacted) and caps at 512 bytes; never a
// password, a token, or a key.
func noteActivity(r *http.Request, target, detail string) {
	info := requestInfoFrom(r.Context())
	if target != "" {
		info.target = target
	}
	if detail != "" {
		info.detail = detail
	}
}

func (s *Server) recordActivity(r *http.Request, p domain.Principal, status int, err error) {
	info := requestInfoFrom(r.Context())
	action, ok := activityActions[r.Pattern]
	if !ok {
		action = "api " + r.Pattern
	}
	target := info.target
	if target == "" && r.PathValue("id") != "" {
		// Only what parses as an ID: anything else in the path is the caller's text.
		target = "(not an ID)"
		if id, perr := uuid.Parse(r.PathValue("id")); perr == nil {
			target = id.String()
		}
	}
	if class := r.PathValue("class"); class != "" && info.detail == "" {
		info.detail = "class " + checked(class)
	}
	e := service.ActivityEntry{RequestID: info.id, Action: action, Target: target, Detail: info.detail, Status: status}
	if err != nil {
		e.ErrorCode = "internal"
		if c, ok := domain.CodeOf(err); ok {
			e.ErrorCode = string(c)
		}
		// Refusals cost the caller nothing, so one account's are bounded: past the budget, one entry
		// says the rest of the minute's are in the server's log only (ADR-0031).
		switch s.refusals.take(p.TenantSlug+"\x00"+p.Subject, time.Now()) {
		case refusalOver:
			return
		case refusalLast:
			s.record(r, p, e)
			e.Action, e.Target = "activity.limited", ""
			e.Detail = fmt.Sprintf("over %d refused requests in a minute: the rest of this minute's are in the server's log only", refusalsPerMinute)
		}
	}
	s.record(r, p, e)
}

// record appends to the activity log, even if the client has gone; if it can't, the operator's log
// says so, with the request ID.
func (s *Server) record(r *http.Request, p domain.Principal, e service.ActivityEntry) {
	ctx := context.WithoutCancel(r.Context())
	ok, err := s.svc.RecordActivity(ctx, p, e)
	switch {
	case err != nil:
		s.log.ErrorContext(ctx, "activity not recorded", append(requestInfoFrom(ctx).logAttrs(), "action", e.Action, "err", err)...)
	case !ok:
		s.log.DebugContext(ctx, "activity not recorded: no such team", append(requestInfoFrom(ctx).logAttrs(), "action", e.Action)...)
	}
}

// checked is s as it is if it's a plain name (a class, a kind), or quoted: the caller's own text.
func checked(s string) string {
	if domain.ValidSlug(s) {
		return s
	}
	return strconv.Quote(s)
}

// refusalsPerMinute bounds how many refused requests one account records in a team each minute.
const refusalsPerMinute = 30

type refusalVerdict int

const (
	refusalRecord refusalVerdict = iota // under the budget
	refusalLast                         // the one that goes over: record it, and say the rest aren't
	refusalOver                         // past it: the server's log only
)

// refusalBudget counts each account's refused requests per minute. Its memory is bounded: windows
// that have ended are dropped when there are many.
type refusalBudget struct {
	mu      sync.Mutex
	windows map[string]*refusalWindow
}

type refusalWindow struct {
	start time.Time
	n     int
}

func (b *refusalBudget) take(key string, now time.Time) refusalVerdict {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.windows == nil {
		b.windows = map[string]*refusalWindow{}
	}
	if len(b.windows) > 10000 {
		for k, w := range b.windows {
			if now.Sub(w.start) >= time.Minute {
				delete(b.windows, k)
			}
		}
	}
	w, ok := b.windows[key]
	if !ok || now.Sub(w.start) >= time.Minute {
		w = &refusalWindow{start: now}
		b.windows[key] = w
	}
	w.n++
	switch {
	case w.n <= refusalsPerMinute:
		return refusalRecord
	case w.n == refusalsPerMinute+1:
		return refusalLast
	}
	return refusalOver
}

type activityView struct {
	ID         int64      `json:"id"`
	At         time.Time  `json:"at"`
	RequestID  string     `json:"request_id"`
	Actor      string     `json:"actor"`
	UserID     *uuid.UUID `json:"user_id,omitempty"`
	Credential string     `json:"credential"`
	Action     string     `json:"action"`
	Target     string     `json:"target,omitempty"`
	Detail     string     `json:"detail,omitempty"`
	Status     int        `json:"status"`
	Error      string     `json:"error,omitempty"` // why it was refused
}

func toActivityView(a domain.Activity) activityView {
	v := activityView{ID: a.ID, At: a.At, RequestID: a.RequestID, Actor: a.Actor, Credential: a.Credential, Action: a.Action,
		Target: a.Target, Detail: a.Detail, Status: a.Status, Error: a.ErrorCode}
	if a.UserID != uuid.Nil {
		id := a.UserID
		v.UserID = &id
	}
	return v
}

type activityPageView struct {
	Items []activityView `json:"items"`
	// NextBefore asks for the next, older page (?before=); absent on the last page.
	NextBefore int64 `json:"next_before,omitempty"`
}

func (s *Server) listActivity(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	f := domain.ActivityFilter{}
	q := r.URL.Query()
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return domain.Errorf(domain.CodeInvalid, "before is an entry's id")
		}
		f.Before = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return domain.Errorf(domain.CodeInvalid, "limit is a number")
		}
		f.Limit = n
	}
	if v := q.Get("user"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			return domain.Errorf(domain.CodeInvalid, "user is a member's ID")
		}
		f.UserID = id
	}
	entries, err := s.svc.Activity(r.Context(), p, f)
	if err != nil {
		return err
	}
	out := activityPageView{Items: make([]activityView, len(entries))}
	for i, a := range entries {
		out.Items[i] = toActivityView(a)
	}
	if f.Limit == 0 {
		f.Limit = 100
	}
	if len(entries) == f.Limit {
		out.NextBefore = entries[len(entries)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

const activityExportFormat = "einsora.activity-export/v1"

type activityExportView struct {
	Format     string         `json:"format"`
	Team       teamView       `json:"team"`
	Scope      string         `json:"scope"` // team: everyone's; own: the exporter's own actions
	From       time.Time      `json:"from"`
	To         time.Time      `json:"to"` // not included
	ExportedAt time.Time      `json:"exported_at"`
	ExportedBy string         `json:"exported_by"`
	Entries    []activityView `json:"entries"` // oldest first; every one in the period
}

func (s *Server) exportActivity(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	from, to, err := s.usagePeriod(r)
	if err != nil {
		return err
	}
	exp, err := s.svc.ExportActivity(r.Context(), p, from, to)
	if err != nil {
		return err
	}
	view := activityExportView{Format: activityExportFormat, Team: toTeamView(exp.Team), Scope: exp.Scope, From: exp.From, To: exp.To,
		ExportedAt: exp.ExportedAt, ExportedBy: p.Actor(), Entries: make([]activityView, len(exp.Entries))}
	for i, a := range exp.Entries {
		view.Entries[i] = toActivityView(a)
	}
	noteActivity(r, "", fmt.Sprintf("%s to %s, %d entries", from.Format(time.DateOnly), to.Add(-24*time.Hour).Format(time.DateOnly), len(view.Entries)))
	filename := fmt.Sprintf("einsora-activity-%s-%s-%s.json", exp.Team.Slug, from.Format(time.DateOnly), to.Add(-24*time.Hour).Format(time.DateOnly))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	writeJSON(w, http.StatusOK, view)
	return nil
}
