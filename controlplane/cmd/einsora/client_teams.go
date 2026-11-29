package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// Teams, members, and invites (ADR-0029). EINSORA_TEAM picks the team to act in; only the
// instance's owner may name another team than their own.

const (
	teamsUsage   = "einsora teams [-json] | einsora teams create <slug> [-name text] [-trusted] [-gpus n] [-json]"
	membersUsage = "einsora members [-json] | einsora members set <email-or-id> [-role member|admin|owner] [-disable | -enable] [-json]"
	invitesUsage = "einsora invites [-json] | einsora invites create <email> [-role member|admin] [-json] | einsora invites revoke <id>"
)

// subcommand splits off a leading word (`create`, `set`, `revoke`) from args, if there is one.
func subcommand(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func runTeams(ctx context.Context, c *client.Client, args []string, term cli) error {
	sub, args := subcommand(args)
	fs := flag.NewFlagSet("teams", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print what the API returned")
	switch sub {
	case "":
		if _, err := parseArgs(fs, args, 0, teamsUsage); err != nil {
			return err
		}
		teams, err := c.ListTeams(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSONList(term.out, teams, func(t client.Team) json.RawMessage { return t.JSON })
		}
		tw := tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "SLUG\tNAME\tTIER\tCREATED") // errors surface from Flush
		for _, t := range teams {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", printable(t.Slug), printable(t.Name), printable(t.Tier), t.CreatedAt.Format(time.RFC3339))
		}
		return tw.Flush()
	case "create":
		name := fs.String("name", "", "the team's display name (default: its slug)")
		trusted := fs.Bool("trusted", false, "your own people, who may run native workloads on your machines; invited people should not be")
		gpus := fs.Int("gpus", 0, "GPUs of each class the team may hold at once (default 2)")
		pos, err := parseArgs(fs, args, 1, teamsUsage)
		if err != nil {
			return err
		}
		t, err := c.CreateTeam(ctx, client.CreateTeamInput{Slug: pos[0], Name: *name, Trusted: *trusted, GPUs: *gpus})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, t.JSON)
		}
		_, err = fmt.Fprintf(term.out, "Created team %s (%s, %s). Invite people with: EINSORA_TEAM=%s einsora invites create <email>\n",
			printable(t.Slug), printable(t.Name), printable(t.Tier), printable(t.Slug))
		return err
	}
	return fmt.Errorf("unknown teams command %q\nusage: %s", printable(sub), teamsUsage)
}

func runMembers(ctx context.Context, c *client.Client, args []string, term cli) error {
	sub, args := subcommand(args)
	fs := flag.NewFlagSet("members", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print what the API returned")
	switch sub {
	case "":
		if _, err := parseArgs(fs, args, 0, membersUsage); err != nil {
			return err
		}
		members, err := c.ListMembers(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSONList(term.out, members, func(m client.Member) json.RawMessage { return m.JSON })
		}
		tw := tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tEMAIL\tROLE\tSTATUS\tJOINED")
		for _, m := range members {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", printable(m.ID), printable(m.Email), printable(m.Role), memberStatus(m), m.CreatedAt.Format(time.RFC3339))
		}
		return tw.Flush()
	case "set":
		role := fs.String("role", "", "member, admin, or owner")
		disable := fs.Bool("disable", false, "stop the account's sessions and API tokens; its workloads keep running")
		enable := fs.Bool("enable", false, "let a disabled account sign in again")
		pos, err := parseArgs(fs, args, 1, membersUsage)
		if err != nil {
			return err
		}
		ch := client.MemberChange{Role: *role}
		switch {
		case *disable && *enable:
			return errors.New("-disable and -enable can't both be given\nusage: " + membersUsage)
		case *disable || *enable:
			ch.Disabled = disable
		case *role == "":
			return errors.New("nothing to change: give -role, -disable, or -enable\nusage: " + membersUsage)
		}
		id, err := memberID(ctx, c, pos[0])
		if err != nil {
			return err
		}
		m, err := c.ChangeMember(ctx, id, ch)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, m.JSON)
		}
		_, err = fmt.Fprintf(term.out, "%s is now %s, %s.\n", printable(m.Email), printable(m.Role), memberStatus(m))
		return err
	}
	return fmt.Errorf("unknown members command %q\nusage: %s", printable(sub), membersUsage)
}

func memberStatus(m client.Member) string {
	if m.DisabledAt != nil {
		return "disabled"
	}
	return "active"
}

// memberID is ref's ID: ref itself, or the ID of the member with that email.
func memberID(ctx context.Context, c *client.Client, ref string) (string, error) {
	if _, err := uuid.Parse(ref); err == nil {
		return ref, nil
	}
	members, err := c.ListMembers(ctx)
	if err != nil {
		return "", err
	}
	want := strings.ToLower(strings.TrimSpace(ref))
	for _, m := range members {
		if m.Email == want {
			return m.ID, nil
		}
	}
	return "", fmt.Errorf("no member %q in this team (run `einsora members` to list them)", printable(ref))
}

func runInvites(ctx context.Context, c *client.Client, args []string, term cli) error {
	sub, args := subcommand(args)
	fs := flag.NewFlagSet("invites", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print what the API returned")
	switch sub {
	case "":
		if _, err := parseArgs(fs, args, 0, invitesUsage); err != nil {
			return err
		}
		invites, err := c.ListInvites(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSONList(term.out, invites, func(i client.Invite) json.RawMessage { return i.JSON })
		}
		now := time.Now()
		tw := tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tEMAIL\tROLE\tSTATUS\tEXPIRES")
		for _, i := range invites {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", printable(i.ID), printable(i.Email), printable(i.Role), i.Status(now), i.ExpiresAt.Format(time.RFC3339))
		}
		return tw.Flush()
	case "create":
		role := fs.String("role", "", "member (the default) or admin")
		pos, err := parseArgs(fs, args, 1, invitesUsage)
		if err != nil {
			return err
		}
		inv, err := c.CreateInvite(ctx, pos[0], *role)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, inv.JSON)
		}
		_, _ = fmt.Fprintf(term.errOut, "Invited %s as %s. Send them this link privately; it works once, until %s:\n",
			printable(inv.Email), printable(inv.Role), inv.ExpiresAt.Local().Format("2 Jan 2006 15:04"))
		_, err = fmt.Fprintln(term.out, printable(c.InviteLink(inv.Token)))
		return err
	case "revoke":
		pos, err := parseArgs(fs, args, 1, invitesUsage)
		if err != nil {
			return err
		}
		if err := c.RevokeInvite(ctx, pos[0]); err != nil {
			return err
		}
		_, err = fmt.Fprintln(term.out, "Revoked; its link no longer works.")
		return err
	}
	return fmt.Errorf("unknown invites command %q\nusage: %s", printable(sub), invitesUsage)
}
