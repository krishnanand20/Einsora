package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// Teams, members, and invites (ADR-0029).

// TeamHeader names the team a request acts in; it matches the API's.
const TeamHeader = "X-Einsora-Team"

// Team is a team: the owner sees every team, anyone else only their own.
type Team struct {
	Slug      string          `json:"slug"`
	Name      string          `json:"name"`
	Tier      string          `json:"tier"` // trusted or untrusted
	CreatedAt time.Time       `json:"created_at"`
	JSON      json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the server's JSON beside the fields this client knows.
func (t *Team) UnmarshalJSON(b []byte) error {
	type fields Team
	if err := json.Unmarshal(b, (*fields)(t)); err != nil {
		return err
	}
	t.JSON = append(json.RawMessage(nil), b...)
	return nil
}

// Member is an account in the team.
type Member struct {
	ID         string          `json:"id"`
	Email      string          `json:"email"`
	Role       string          `json:"role"`
	CreatedAt  time.Time       `json:"created_at"`
	DisabledAt *time.Time      `json:"disabled_at"`
	JSON       json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the server's JSON beside the fields this client knows.
func (m *Member) UnmarshalJSON(b []byte) error {
	type fields Member
	if err := json.Unmarshal(b, (*fields)(m)); err != nil {
		return err
	}
	m.JSON = append(json.RawMessage(nil), b...)
	return nil
}

// Invite is an invite into the team. Token is set only in the response that creates it.
type Invite struct {
	ID         string          `json:"id"`
	Email      string          `json:"email"`
	Role       string          `json:"role"`
	CreatedAt  time.Time       `json:"created_at"`
	ExpiresAt  time.Time       `json:"expires_at"`
	AcceptedAt *time.Time      `json:"accepted_at"`
	RevokedAt  *time.Time      `json:"revoked_at"`
	Token      string          `json:"token"`
	JSON       json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the server's JSON beside the fields this client knows.
func (i *Invite) UnmarshalJSON(b []byte) error {
	type fields Invite
	if err := json.Unmarshal(b, (*fields)(i)); err != nil {
		return err
	}
	i.JSON = append(json.RawMessage(nil), b...)
	return nil
}

// Status is open, accepted, revoked, or expired, as of now.
func (i Invite) Status(now time.Time) string {
	switch {
	case i.AcceptedAt != nil:
		return "accepted"
	case i.RevokedAt != nil:
		return "revoked"
	case !now.Before(i.ExpiresAt):
		return "expired"
	}
	return "open"
}

// ListTeams lists the teams the caller can act in.
func (c *Client) ListTeams(ctx context.Context) ([]Team, error) {
	var out struct {
		Items []Team `json:"items"`
	}
	err := c.getJSON(ctx, "/v1/teams", &out)
	return out.Items, err
}

// CreateTeamInput is a new team. GPUs is how many of each class it may hold at once (0: the default).
type CreateTeamInput struct {
	Slug    string `json:"slug"`
	Name    string `json:"name,omitempty"`
	Trusted bool   `json:"trusted"`
	GPUs    int    `json:"gpus,omitempty"`
}

// CreateTeam creates a team; only the instance's owner can.
func (c *Client) CreateTeam(ctx context.Context, in CreateTeamInput) (Team, error) {
	var out Team
	err := c.doJSON(ctx, http.MethodPost, "/v1/teams", in, &out)
	return out, err
}

// ListMembers lists the accounts in the team, for its admins.
func (c *Client) ListMembers(ctx context.Context) ([]Member, error) {
	var out struct {
		Items []Member `json:"items"`
	}
	err := c.getJSON(ctx, "/v1/members", &out)
	return out.Items, err
}

// MemberChange changes an account: Role, if set, and Disabled, if not nil.
type MemberChange struct {
	Role     string `json:"role,omitempty"`
	Disabled *bool  `json:"disabled,omitempty"`
}

// ChangeMember changes the account with id.
func (c *Client) ChangeMember(ctx context.Context, id string, ch MemberChange) (Member, error) {
	u, err := uuid.Parse(id)
	if err != nil {
		return Member{}, fmt.Errorf("%q is not a member ID (run `einsora members` to list them)", id)
	}
	var out Member
	err = c.doJSON(ctx, http.MethodPatch, "/v1/members/"+u.String(), ch, &out)
	return out, err
}

// ListInvites lists the team's invites, without their tokens.
func (c *Client) ListInvites(ctx context.Context) ([]Invite, error) {
	var out struct {
		Items []Invite `json:"items"`
	}
	err := c.getJSON(ctx, "/v1/invites", &out)
	return out.Items, err
}

// CreateInvite invites email into the team with role (member when empty, or admin). The returned
// invite's Token is shown only now.
func (c *Client) CreateInvite(ctx context.Context, email, role string) (Invite, error) {
	in := struct {
		Email string `json:"email"`
		Role  string `json:"role,omitempty"`
	}{email, role}
	var out Invite
	err := c.doJSON(ctx, http.MethodPost, "/v1/invites", in, &out)
	return out, err
}

// RevokeInvite revokes an invite that hasn't been accepted.
func (c *Client) RevokeInvite(ctx context.Context, id string) error {
	u, err := uuid.Parse(id)
	if err != nil {
		return fmt.Errorf("%q is not an invite ID (run `einsora invites` to list them)", id)
	}
	resp, err := c.do(ctx, http.MethodDelete, "/v1/invites/"+u.String(), nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// InviteLink is the dashboard's page for accepting token. The token goes in the fragment, which
// browsers never send to a server.
func (c *Client) InviteLink(token string) string {
	return c.BaseURL + "/invite#" + token
}
