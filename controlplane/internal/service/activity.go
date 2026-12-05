package service

import (
	"context"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// The activity log (ADR-0031): every action someone takes in a team through the API, whether it
// succeeded or was refused, with its request ID. A team's admins read it all; a member reads their
// own. It holds only checked values: never a request body, a password, or a token.

const (
	maxActivityField    = 512
	defaultActivityPage = 100
	maxActivityPage     = 500
)

// ActivityEntry is what the API records about one request.
type ActivityEntry struct {
	RequestID string
	Action    string // from the API's fixed vocabulary
	Target    string
	Detail    string
	Status    int
	ErrorCode string
}

// activityCut marks a field that was too long; the cut falls between characters, so the text stays
// valid UTF-8, which Postgres requires.
const activityCut = "… [cut]"

// activityField is text fit for the log: no control characters, secrets redacted, and bounded.
func activityField(s string) string {
	s = CleanReason(s)
	if len(s) <= maxActivityField {
		return s
	}
	cut := maxActivityField - len(activityCut)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + activityCut
}

// RecordActivity appends an action p took in its team, and reports whether it did: a team that
// doesn't exist (a dev caller naming one) has no log to record it in.
func (s *Service) RecordActivity(ctx context.Context, p domain.Principal, e ActivityEntry) (bool, error) {
	credential := p.Credential
	if credential == "" {
		credential = string(p.Via)
	}
	recorded := false
	err := s.store.InTx(ctx, func(q store.Queries) error {
		t, err := q.TenantBySlug(ctx, p.TenantSlug)
		if domain.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		recorded = true
		return q.AppendActivity(ctx, domain.Activity{TenantID: t.ID, At: s.now().UTC(), RequestID: e.RequestID,
			Actor: activityField(p.Subject), UserID: p.UserID, Credential: activityField(credential),
			Action: activityField(e.Action), Target: activityField(e.Target), Detail: activityField(e.Detail),
			Status: e.Status, ErrorCode: e.ErrorCode})
	})
	return recorded && err == nil, err
}

// scopeActivity limits f to what p may read: a member's own actions, or anyone's in the team for its
// admins (who may pick one account with f.UserID).
func scopeActivity(p domain.Principal, f domain.ActivityFilter) (domain.ActivityFilter, error) {
	if !seesTeam(p) {
		if p.UserID == uuid.Nil {
			return f, domain.Errorf(domain.CodeForbidden, "this needs a local account")
		}
		f.UserID = p.UserID
	}
	return f, nil
}

// Activity is a page of p's team's activity, newest first: Limit entries (100 by default, at most
// 500), older than Before when it's set.
func (s *Service) Activity(ctx context.Context, p domain.Principal, f domain.ActivityFilter) ([]domain.Activity, error) {
	switch {
	case f.Limit == 0:
		f.Limit = defaultActivityPage
	case f.Limit < 0 || f.Limit > maxActivityPage:
		return nil, invalid("limit is between 1 and %d", maxActivityPage)
	}
	f, err := scopeActivity(p, f)
	if err != nil {
		return nil, err
	}
	var out []domain.Activity
	err = s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		var err error
		out, err = q.ListActivity(ctx, t.ID, f)
		return err
	})
	return out, err
}

// ActivityExport is all of p's team's activity over a period, oldest first: the team's, or a
// member's own (Scope "own").
type ActivityExport struct {
	Team       domain.Tenant
	Scope      string // "team" or "own"
	From, To   time.Time
	ExportedAt time.Time
	Entries    []domain.Activity
}

// ExportActivity is every entry in [from, to) that p may read, oldest first, with nothing left out.
func (s *Service) ExportActivity(ctx context.Context, p domain.Principal, from, to time.Time) (ActivityExport, error) {
	f, err := scopeActivity(p, domain.ActivityFilter{From: from, To: to})
	if err != nil {
		return ActivityExport{}, err
	}
	out := ActivityExport{Scope: "team", From: from, To: to, ExportedAt: s.now().UTC()}
	if f.UserID != uuid.Nil {
		out.Scope = "own"
	}
	err = s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		out.Team = t
		entries, err := q.ListActivity(ctx, t.ID, f)
		slices.Reverse(entries)
		out.Entries = entries
		return err
	})
	return out, err
}
