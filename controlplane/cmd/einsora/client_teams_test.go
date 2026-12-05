package main

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krishnanand20/einsora/controlplane/internal/api"
	"github.com/krishnanand20/einsora/controlplane/internal/auth"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

const cliPassword = "correct horse battery staple"

// newLocalCLIHarness is the real API with local accounts, and the CLI signed in as the instance's
// owner with an API token.
func newLocalCLIHarness(t *testing.T) (*cliHarness, *service.Service) {
	t.Helper()
	ctx := context.Background()
	st := testutil.SeededStore(t)
	svc := service.New(st, testutil.Catalog(t), nil)
	if _, err := svc.SetupOwner(ctx, service.SetupInput{Email: "owner@example.com", Password: cliPassword, TenantSlug: "internal"}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.New(svc, auth.NewLocal(svc, auth.Transport{}), slog.New(slog.DiscardHandler), st.Ping).Handler())
	t.Cleanup(srv.Close)
	t.Setenv("EINSORA_API_URL", srv.URL)
	t.Setenv("EINSORA_TOKEN", apiToken(t, svc, "owner@example.com"))
	return &cliHarness{t: t, st: st}, svc
}

func apiToken(t *testing.T, svc *service.Service, email string) string {
	t.Helper()
	ctx := context.Background()
	session, err := svc.Login(ctx, email, cliPassword, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.PrincipalForSession(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := svc.CreateAPIToken(ctx, p, "cli", 0, cliPassword, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// The owner makes a class, invites a TA into it by link, promotes, disables, and revokes.
func TestCLITeamsMembersAndInvites(t *testing.T) {
	h, svc := newLocalCLIHarness(t)
	if out := h.must("teams", "create", "cs101", "-name", "CS 101", "-gpus", "1"); !strings.Contains(out, "Created team cs101 (CS 101, untrusted)") {
		t.Fatalf("teams create:\n%s", out)
	}
	if out := h.must("teams"); !strings.Contains(out, "cs101") || !strings.Contains(out, "internal") {
		t.Errorf("teams:\n%s", out)
	}

	t.Setenv("EINSORA_TEAM", "cs101")
	var link, prompts strings.Builder
	term := cli{in: strings.NewReader(""), out: &link, errOut: &prompts}
	if err := runClient(context.Background(), "invites", []string{"create", "ta@example.com", "-role", "admin"}, term); err != nil {
		t.Fatal(err)
	}
	// The link alone on stdout, so a script can capture it; the explanation goes to stderr.
	_, token, ok := strings.Cut(strings.TrimSpace(link.String()), "/invite#")
	if !ok || !strings.HasPrefix(token, service.InvitePrefix) || !strings.Contains(prompts.String(), "Invited ta@example.com as admin") {
		t.Fatalf("invites create: stdout %q, stderr %q", link.String(), prompts.String())
	}
	if out := h.must("invites"); !strings.Contains(out, "ta@example.com") || !strings.Contains(out, "open") || strings.Contains(out, token) {
		t.Errorf("invites:\n%s", out)
	}
	if _, _, err := svc.AcceptInvite(context.Background(), token, cliPassword, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if out := h.must("invites"); !strings.Contains(out, "accepted") {
		t.Errorf("invites after accepting:\n%s", out)
	}
	if out := h.must("members"); !strings.Contains(out, "ta@example.com") || !strings.Contains(out, "admin") || !strings.Contains(out, "active") {
		t.Errorf("members:\n%s", out)
	}
	if out := h.must("members", "set", "TA@example.com", "-role", "member"); !strings.Contains(out, "ta@example.com is now member, active.") {
		t.Errorf("members set -role:\n%s", out)
	}
	if out := h.must("members", "set", "ta@example.com", "-disable"); !strings.Contains(out, "is now member, disabled.") {
		t.Errorf("members set -disable:\n%s", out)
	}
	for _, args := range [][]string{
		{"members", "set", "ta@example.com"},
		{"members", "set", "ta@example.com", "-disable", "-enable"},
		{"members", "set", "nobody@example.com", "-enable"},
		{"teams", "rename", "x"},
		{"invites", "revoke", "not-an-id"},
	} {
		if _, err := h.run("", args...); err == nil {
			t.Errorf("einsora %s succeeded", strings.Join(args, " "))
		}
	}

	if _, err := runClientOut(t, "invites", "create", "late@example.com"); err != nil {
		t.Fatal(err)
	}
	var lateID string
	for _, line := range strings.Split(h.must("invites"), "\n") {
		if strings.Contains(line, "late@example.com") {
			lateID = strings.Fields(line)[0]
		}
	}
	if out := h.must("invites", "revoke", lateID); !strings.Contains(out, "Revoked") {
		t.Errorf("invites revoke:\n%s", out)
	}
	if out := h.must("invites"); !strings.Contains(out, "revoked") {
		t.Errorf("invites after revoking:\n%s", out)
	}
}

// A member's token can't reach another team, even by naming it.
func TestCLIMemberCantNameAnotherTeam(t *testing.T) {
	h, svc := newLocalCLIHarness(t)
	h.must("teams", "create", "cs101")
	t.Setenv("EINSORA_TEAM", "cs101")
	out, err := runClientOut(t, "invites", "create", "s@example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, token, _ := strings.Cut(strings.TrimSpace(out), "/invite#")
	if _, _, err := svc.AcceptInvite(context.Background(), token, cliPassword, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EINSORA_TOKEN", apiToken(t, svc, "s@example.com"))
	t.Setenv("EINSORA_TEAM", "internal")
	if _, err := h.run("", "workloads"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("a member naming another team: %v; want not found", err)
	}
	t.Setenv("EINSORA_TEAM", "")
	if _, err := h.run("", "members"); err == nil || !strings.Contains(err.Error(), "admins") {
		t.Errorf("a member listing members: %v; want refused", err)
	}
}

// runClientOut runs a client command and returns only its standard output.
func runClientOut(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, prompts strings.Builder
	err := runClient(context.Background(), args[0], args[1:], cli{in: strings.NewReader(""), out: &out, errOut: &prompts})
	return out.String(), err
}
