package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// Endpoint keys (ADR-0032): give an app access to one model endpoint, without an API token, and limit
// how fast it may call it (ADR-0034).

const keysUsage = "einsora keys <endpoint> [-json] | einsora keys create <endpoint> -name text [-expires-days n] [-rpm n] [-json] | " +
	"einsora keys limit <endpoint> <key-id> <requests-a-minute, 0 for none> | einsora keys revoke <endpoint> <key-id>"

func runKeys(ctx context.Context, c *client.Client, args []string, term cli) error {
	sub, rest := subcommand(args)
	if sub != "create" && sub != "limit" && sub != "revoke" {
		sub, rest = "", args // the first word is the endpoint
	}
	fs := flag.NewFlagSet("keys", flag.ContinueOnError)
	switch sub {
	case "":
		asJSON := fs.Bool("json", false, "print what the API returned")
		pos, err := parseArgs(fs, rest, 1, keysUsage)
		if err != nil {
			return err
		}
		id, err := c.WorkloadID(ctx, pos[0], false)
		if err != nil {
			return err
		}
		keys, err := c.EndpointKeys(ctx, id)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSONList(term.out, keys, func(k client.EndpointKey) json.RawMessage { return k.JSON })
		}
		when := func(t *time.Time, none string) string {
			if t == nil {
				return none
			}
			return t.UTC().Format(time.RFC3339)
		}
		tw := tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tNAME\tKEY\tBY\tCREATED\tEXPIRES\tLAST USED\tREVOKED\tLIMIT") // errors surface from Flush
		for _, k := range keys {
			limit := "none"
			if k.RequestsPerMinute > 0 {
				limit = fmt.Sprintf("%d/min", k.RequestsPerMinute)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s…\t%s\t%s\t%s\t%s\t%s\t%s\n", printable(k.ID), printable(k.Name), printable(k.Prefix),
				printable(k.CreatedBy), k.CreatedAt.UTC().Format(time.RFC3339), when(k.ExpiresAt, "never"), when(k.LastUsedAt, "never"),
				when(k.RevokedAt, "-"), limit)
		}
		return tw.Flush()

	case "create":
		name := fs.String("name", "", "what the key is for, such as the app that uses it")
		days := fs.Int("expires-days", 90, "days until it stops working (0: never)")
		rpm := fs.Int("rpm", 0, "the most requests a minute it may send, in bursts of up to that many (0: no limit)")
		asJSON := fs.Bool("json", false, "print what the API returned")
		pos, err := parseArgs(fs, rest, 1, keysUsage)
		if err != nil {
			return err
		}
		id, err := c.WorkloadID(ctx, pos[0], false)
		if err != nil {
			return err
		}
		k, err := c.CreateEndpointKey(ctx, id, *name, *days, *rpm)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, k.JSON)
		}
		_, _ = fmt.Fprintf(term.errOut, "Made key %q for %s. It's shown only now, and opens only this endpoint:\n", printable(k.Name), printable(pos[0]))
		_, err = fmt.Fprintln(term.out, printable(k.Key))
		if base, aerr := c.Access(ctx, id); aerr == nil {
			_, _ = fmt.Fprintf(term.errOut, "Use it as the API key with base URL %s\n", printable(base))
		}
		return err

	case "limit":
		pos, err := parseArgs(fs, rest, 3, keysUsage)
		if err != nil {
			return err
		}
		rpm, err := strconv.Atoi(pos[2])
		if err != nil {
			return fmt.Errorf("%q is not a number of requests a minute (0 for no limit)\nusage: %s", pos[2], keysUsage)
		}
		id, err := c.WorkloadID(ctx, pos[0], false)
		if err != nil {
			return err
		}
		if err := c.SetEndpointKeyLimit(ctx, id, pos[1], rpm); err != nil {
			return err
		}
		msg := "The key has no rate limit now."
		if rpm > 0 {
			msg = fmt.Sprintf("The key may send %d requests a minute, from its next request.", rpm)
		}
		_, err = fmt.Fprintln(term.out, msg)
		return err

	case "revoke":
		pos, err := parseArgs(fs, rest, 2, keysUsage)
		if err != nil {
			return err
		}
		id, err := c.WorkloadID(ctx, pos[0], false)
		if err != nil {
			return err
		}
		if err := c.RevokeEndpointKey(ctx, id, pos[1]); err != nil {
			return err
		}
		_, err = fmt.Fprintln(term.out, "Revoked: the key no longer works.")
		return err
	}
	return fmt.Errorf("usage: %s", keysUsage)
}
