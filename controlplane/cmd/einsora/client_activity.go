package main

import (
	"context"
	"flag"
	"fmt"
	"path/filepath"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// The activity log (ADR-0031): what people did in the team, through the API, with each request's ID.

const activityUsage = "einsora activity [-limit n] [-before id] [-member email-or-id] [-json] | " +
	"einsora activity export [-from YYYY-MM-DD] [-to YYYY-MM-DD] [-o file] [-f]"

func runActivity(ctx context.Context, c *client.Client, args []string, term cli) error {
	sub, args := subcommand(args)
	fs := flag.NewFlagSet("activity", flag.ContinueOnError)
	switch sub {
	case "":
		limit := fs.Int("limit", 0, "how many entries (default 100, at most 500)")
		before := fs.Int64("before", 0, "only entries older than this one (an entry's ID), for the next page")
		member := fs.String("member", "", "one member's actions (admins; a member sees only their own)")
		asJSON := fs.Bool("json", false, "print what the API returned")
		if _, err := parseArgs(fs, args, 0, activityUsage); err != nil {
			return err
		}
		user := ""
		if *member != "" {
			var err error
			if user, err = memberID(ctx, c, *member); err != nil {
				return err
			}
		}
		page, err := c.Activity(ctx, *before, *limit, user)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, page.JSON)
		}
		tw := tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tTIME\tWHO\tACTION\tTARGET\tDETAIL\tRESULT\tREQUEST ID") // errors surface from Flush
		for _, e := range page.Items {
			result := strconv.Itoa(e.Status)
			if e.Error != "" {
				result += " " + e.Error
			}
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.ID, e.At.UTC().Format(time.RFC3339), printable(e.Actor),
				printable(e.Action), printable(e.Target), printable(e.Detail), printable(result), printable(e.RequestID))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if page.NextBefore > 0 {
			_, _ = fmt.Fprintf(term.errOut, "Older entries: einsora activity -before %d\n", page.NextBefore)
		}
		return nil

	case "export":
		from := fs.String("from", "", "first day (YYYY-MM-DD, UTC); default: the 1st of this month")
		to := fs.String("to", "", "last day, included (YYYY-MM-DD, UTC); default: today")
		out := fs.String("o", "", "file to write (default: einsora-activity-<team>-<from>-<to>.json; - for stdout)")
		force := fs.Bool("f", false, "replace the file if it exists")
		if _, err := parseArgs(fs, args, 0, activityUsage); err != nil {
			return err
		}
		body, filename, err := c.ExportActivity(ctx, *from, *to)
		if err != nil {
			return err
		}
		if *out == "-" {
			_, err := term.out.Write(body)
			return err
		}
		path := *out
		if path == "" {
			path = filepath.Base(filename) // never a directory the server picked
		}
		if err := writePrivate(path, body, *force); err != nil {
			return err
		}
		_, err = fmt.Fprintf(term.out, "wrote %s (%d bytes)\n", path, len(body))
		return err
	}
	return fmt.Errorf("unknown activity command %q\nusage: %s", printable(sub), activityUsage)
}
