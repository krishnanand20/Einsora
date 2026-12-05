package api

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
)

// Teams, members, and invites (ADR-0029). These routes exist only with local accounts.

// TeamHeader names the team a request acts in. Only the instance's owner may name another team;
// for anyone else another team is not found. Without it, a request acts in the caller's own team.
const TeamHeader = "X-Einsora-Team"

type teamView struct {
	Slug      string               `json:"slug"`
	Name      string               `json:"name"`
	Tier      domain.IsolationTier `json:"tier"` // trusted: the owner's own people; untrusted: invited
	CreatedAt time.Time            `json:"created_at"`
}

func toTeamView(t domain.Tenant) teamView {
	return teamView{Slug: t.Slug, Name: t.Name, Tier: t.Tier, CreatedAt: t.CreatedAt}
}

type memberView struct {
	ID         uuid.UUID   `json:"id"`
	Email      string      `json:"email"`
	Role       domain.Role `json:"role"`
	CreatedAt  time.Time   `json:"created_at"`
	DisabledAt *time.Time  `json:"disabled_at,omitempty"`
}

func toMemberView(u domain.User) memberView { // never the password hash
	return memberView{ID: u.ID, Email: u.Email, Role: u.Role, CreatedAt: u.CreatedAt, DisabledAt: optional(u.DisabledAt)}
}

type inviteView struct {
	ID         uuid.UUID   `json:"id"`
	Email      string      `json:"email"`
	Role       domain.Role `json:"role"`
	CreatedAt  time.Time   `json:"created_at"`
	ExpiresAt  time.Time   `json:"expires_at"`
	AcceptedAt *time.Time  `json:"accepted_at,omitempty"`
	RevokedAt  *time.Time  `json:"revoked_at,omitempty"`
}

func toInviteView(i domain.Invite) inviteView { // never the token's hash
	return inviteView{ID: i.ID, Email: i.Email, Role: i.Role, CreatedAt: i.CreatedAt, ExpiresAt: i.ExpiresAt,
		AcceptedAt: optional(i.AcceptedAt), RevokedAt: optional(i.RevokedAt)}
}

// createdInviteView is the only response that ever contains an invite's token. The link to share is
// the dashboard's /invite#<token>: in the fragment, so browsers don't send it in requests or the
// Referer header.
type createdInviteView struct {
	inviteView
	Token string `json:"token"`
}

type invitePreviewView struct {
	Team      teamView    `json:"team"`
	Email     string      `json:"email"`
	Role      domain.Role `json:"role"`
	ExpiresAt time.Time   `json:"expires_at"`
}

func (s *Server) listTeams(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	teams, err := s.svc.ListTeams(r.Context(), p)
	if err != nil {
		return err
	}
	items := make([]teamView, len(teams))
	for i, t := range teams {
		items[i] = toTeamView(t)
	}
	writeJSON(w, http.StatusOK, listView[teamView]{Items: items})
	return nil
}

func (s *Server) createTeam(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	var in struct {
		Slug    string `json:"slug"`
		Name    string `json:"name"`
		Trusted bool   `json:"trusted"`
		GPUs    int    `json:"gpus"` // of each class at once; 0: the default
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	noteActivity(r, in.Slug, fmt.Sprintf("trusted: %t, GPUs of each class: %d", in.Trusted, in.GPUs))
	t, err := s.svc.CreateTeam(r.Context(), p, service.CreateTeamInput{Slug: in.Slug, Name: in.Name, Trusted: in.Trusted, GPUs: in.GPUs})
	if err != nil {
		return err
	}
	gpus := in.GPUs
	if gpus == 0 {
		gpus = service.DefaultTeamGPUs
	}
	noteActivity(r, "", fmt.Sprintf("%s, GPUs of each class: %d", t.Tier, gpus))
	writeJSON(w, http.StatusCreated, toTeamView(t))
	return nil
}

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	users, err := s.svc.ListMembers(r.Context(), p)
	if err != nil {
		return err
	}
	items := make([]memberView, len(users))
	for i, u := range users {
		items[i] = toMemberView(u)
	}
	writeJSON(w, http.StatusOK, listView[memberView]{Items: items})
	return nil
}

func (s *Server) changeMember(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "member")
	if err != nil {
		return err
	}
	var in struct {
		Role     domain.Role `json:"role"`     // empty: unchanged
		Disabled *bool       `json:"disabled"` // absent: unchanged
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	change := ""
	if in.Role != "" {
		change = "role " + string(in.Role)
	}
	if in.Disabled != nil {
		change += fmt.Sprintf(" disabled %t", *in.Disabled)
	}
	noteActivity(r, "", strings.TrimSpace(change))
	u, err := s.svc.ChangeMember(r.Context(), p, id, service.MemberChange{Role: in.Role, Disabled: in.Disabled})
	if err != nil {
		return err
	}
	noteActivity(r, u.Email, "")
	writeJSON(w, http.StatusOK, toMemberView(u))
	return nil
}

func (s *Server) listInvites(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	invites, err := s.svc.ListInvites(r.Context(), p)
	if err != nil {
		return err
	}
	items := make([]inviteView, len(invites))
	for i, inv := range invites {
		items[i] = toInviteView(inv)
	}
	writeJSON(w, http.StatusOK, listView[inviteView]{Items: items})
	return nil
}

func (s *Server) createInvite(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	var in struct {
		Email string      `json:"email"`
		Role  domain.Role `json:"role"` // member (the default) or admin
	}
	if err := decodeJSON(r, &in); err != nil {
		return err
	}
	asked := in.Role
	if asked == "" {
		asked = domain.RoleMember
	}
	noteActivity(r, in.Email, "as "+string(asked))
	created, err := s.svc.CreateInvite(r.Context(), p, in.Email, in.Role)
	if err != nil {
		return err
	}
	noteActivity(r, created.Invite.Email, "as "+string(created.Invite.Role))
	writeJSON(w, http.StatusCreated, createdInviteView{inviteView: toInviteView(created.Invite), Token: created.Token})
	return nil
}

func (s *Server) revokeInvite(w http.ResponseWriter, r *http.Request, p domain.Principal) error {
	id, err := pathID(r, "invite")
	if err != nil {
		return err
	}
	if err := s.svc.RevokeInvite(r.Context(), p, id); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
	return nil
}

// previewInvite and acceptInvite are for someone who has no account yet, so they aren't behind
// authed. Like sign-in, they need the CSRF header and a private connection, and guessing is limited.
// The token travels in the body, never the URL, so it stays out of logs.
func (s *Server) previewInvite(w http.ResponseWriter, r *http.Request) {
	err := func() error {
		client, err := s.local.CheckSignIn(r)
		if err != nil {
			return err
		}
		var in struct {
			Token string `json:"token"`
		}
		if err := decodeJSON(r, &in); err != nil {
			return err
		}
		pv, err := s.svc.PreviewInvite(r.Context(), in.Token, client)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, invitePreviewView{Team: toTeamView(pv.Team), Email: pv.Email, Role: pv.Role, ExpiresAt: pv.ExpiresAt})
		return nil
	}()
	if err != nil {
		s.writeError(w, r, err)
	}
}

func (s *Server) acceptInvite(w http.ResponseWriter, r *http.Request) {
	client := ""
	err := func() error {
		var err error
		if client, err = s.local.CheckSignIn(r); err != nil {
			return err
		}
		var in struct {
			Token    string `json:"token"`
			Password string `json:"password"`
		}
		if err := decodeJSON(r, &in); err != nil {
			return err
		}
		session, _, err := s.svc.AcceptInvite(r.Context(), in.Token, in.Password, client)
		if err != nil {
			return err
		}
		p, err := s.svc.PrincipalForSession(r.Context(), session)
		if err != nil {
			return err
		}
		info := requestInfoFrom(r.Context())
		info.tenant, info.subject = p.TenantSlug, p.Subject
		s.log.InfoContext(r.Context(), "joined a team by invite", append(info.logAttrs(), "client", client, "role", p.Role)...)
		s.record(r, p, service.ActivityEntry{RequestID: info.id, Action: "invite.accept", Target: p.Email,
			Detail: "as " + string(p.Role), Status: http.StatusCreated})
		http.SetCookie(w, s.sessionCookie(r, session, int(service.SessionTTL/time.Second)))
		writeJSON(w, http.StatusCreated, toMeView(p, "local"))
		return nil
	}()
	if err != nil {
		s.log.WarnContext(r.Context(), "invite refused", append(requestInfoFrom(r.Context()).logAttrs(),
			"client", client, "peer", r.RemoteAddr, "reason", userMessage(err))...)
		s.writeError(w, r, err)
	}
}
