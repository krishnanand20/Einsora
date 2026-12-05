package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/client"
)

// GPU limits and usage reports (ADR-0030): limits count GPUs of a class held at once; reports are
// hours of what ran, never money.

const (
	quotasUsage = "einsora quotas [-json] | einsora quotas set <class> [-team n] [-per-person n|none] [-member email-or-id -max n|none]"
	usageUsage  = "einsora usage [-from YYYY-MM-DD] [-to YYYY-MM-DD] [-teams | -requests] [-json]"
)

// limitFlag is a limit given on the command line: a number, or "none".
type limitFlag struct {
	set   bool
	value *int
}

func (l *limitFlag) String() string {
	if l.value == nil {
		return "none"
	}
	return strconv.Itoa(*l.value)
}

func (l *limitFlag) Set(v string) error {
	l.set = true
	if v == "none" {
		l.value = nil
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return errors.New("a limit is a number of GPUs, or none")
	}
	l.value = &n
	return nil
}

func limitShown(n *int) string {
	if n == nil {
		return "none"
	}
	return strconv.Itoa(*n)
}

func runQuotas(ctx context.Context, c *client.Client, args []string, term cli) error {
	sub, args := subcommand(args)
	fs := flag.NewFlagSet("quotas", flag.ContinueOnError)
	switch sub {
	case "":
		asJSON := fs.Bool("json", false, "print what the API returned")
		if _, err := parseArgs(fs, args, 0, quotasUsage); err != nil {
			return err
		}
		q, err := c.Quotas(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, q.JSON)
		}
		tw := tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "CLASS\tTEAM IN USE\tTEAM MAX\tPER PERSON\tYOU IN USE\tYOUR MAX") // errors surface from Flush
		for _, r := range q.Items {
			you, yours := "-", "-"
			if r.You != nil {
				you, yours = strconv.Itoa(r.You.InUse), limitShown(r.You.MaxGPUs)
				if r.You.Own {
					yours += " (own)"
				}
			}
			_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%s\n", printable(r.GPUClass), r.Team.InUse, r.Team.MaxGPUs,
				limitShown(r.PerPersonMaxGPUs), you, yours)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if len(q.Accounts) == 0 {
			return nil
		}
		_, _ = fmt.Fprintln(term.out, "\nOwn limits, instead of the cap per person:")
		tw = tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "EMAIL\tCLASS\tIN USE\tMAX")
		for _, a := range q.Accounts {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%d\n", printable(a.Email), printable(a.GPUClass), a.InUse, a.MaxGPUs)
		}
		return tw.Flush()

	case "set":
		team := fs.Int("team", -1, "the team's quota: GPUs of the class it may hold at once (the instance's owner only)")
		var perPerson, max limitFlag
		fs.Var(&perPerson, "per-person", "what one person in the team may hold at once, or none")
		member := fs.String("member", "", "an account (email or ID) to give its own limit, with -max")
		fs.Var(&max, "max", "with -member: its own limit, or none to use the cap per person again")
		pos, err := parseArgs(fs, args, 1, quotasUsage)
		if err != nil {
			return err
		}
		class := pos[0]
		if *member != "" {
			if !max.set || *team >= 0 || perPerson.set {
				return errors.New("-member takes -max, and only that\nusage: " + quotasUsage)
			}
			id, err := memberID(ctx, c, *member)
			if err != nil {
				return err
			}
			if err := c.SetAccountLimit(ctx, id, class, max.value); err != nil {
				return err
			}
			_, err = fmt.Fprintf(term.out, "%s's own %s limit: %s.\n", printable(*member), printable(class), limitShown(max.value))
			return err
		}
		if max.set {
			return errors.New("-max needs -member\nusage: " + quotasUsage)
		}
		ch := client.QuotaChange{SetPerPerson: perPerson.set, PerPerson: perPerson.value}
		if *team >= 0 {
			ch.MaxGPUs = team
		}
		if ch.MaxGPUs == nil && !ch.SetPerPerson {
			return errors.New("nothing to change: give -team, -per-person, or -member with -max\nusage: " + quotasUsage)
		}
		if err := c.SetTeamQuota(ctx, class, ch); err != nil {
			return err
		}
		_, err = fmt.Fprintf(term.out, "Changed the team's %s limits. See them with: einsora quotas\n", printable(class))
		return err
	}
	return fmt.Errorf("unknown quotas command %q\nusage: %s", printable(sub), quotasUsage)
}

func hours(seconds int64) string { return strconv.FormatFloat(float64(seconds)/3600, 'f', 2, 64) }

func runUsage(ctx context.Context, c *client.Client, args []string, term cli) error {
	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	from := fs.String("from", "", "first day (YYYY-MM-DD, UTC); default: the 1st of this month")
	to := fs.String("to", "", "last day, included (YYYY-MM-DD, UTC); default: today")
	teams := fs.Bool("teams", false, "every team's totals (the instance's owner only)")
	requests := fs.Bool("requests", false, "model requests and tokens per endpoint and key, instead of hours")
	asJSON := fs.Bool("json", false, "print what the API returned")
	if _, err := parseArgs(fs, args, 0, usageUsage); err != nil {
		return err
	}
	period := func(from, to time.Time) { // to isn't included: the day before it is the last
		_, _ = fmt.Fprintf(term.errOut, "Hours of what ran, %s to %s, UTC (an hour counts once it has ended):\n",
			from.Format(time.DateOnly), to.Add(-24*time.Hour).Format(time.DateOnly))
	}
	if *teams && *requests {
		return errors.New("-teams and -requests can't both be given\nusage: " + usageUsage)
	}
	tw := tabwriter.NewWriter(term.out, 0, 0, 2, ' ', 0)
	if *requests {
		r, err := c.InferenceUsage(ctx, *from, *to)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, r.JSON)
		}
		_, _ = fmt.Fprintf(term.errOut, "Model requests, %s to %s, UTC (tokens as the model server reported them):\n",
			r.From.Format(time.DateOnly), r.To.Add(-24*time.Hour).Format(time.DateOnly))
		_, _ = fmt.Fprintln(tw, "ENDPOINT\tCREDENTIAL\tACCOUNT\tREQUESTS\tERRORS\tPROMPT TOKENS\tCOMPLETION TOKENS\tUNREPORTED\tLIMITED")
		var sum client.InferenceRow
		for _, u := range r.Items {
			credential := "API token"
			if u.Via == "endpoint_key" {
				credential = fmt.Sprintf("key %q (%s…)", u.KeyName, u.KeyPrefix)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n", printable(u.Workload), printable(credential), printable(u.Account),
				u.Requests, u.Errors, u.PromptTokens, u.CompletionTokens, u.Unreported, u.Limited)
			sum.Requests, sum.Errors, sum.Unreported = sum.Requests+u.Requests, sum.Errors+u.Errors, sum.Unreported+u.Unreported
			sum.PromptTokens, sum.CompletionTokens = sum.PromptTokens+u.PromptTokens, sum.CompletionTokens+u.CompletionTokens
			sum.Limited += u.Limited
		}
		_, _ = fmt.Fprintf(tw, "TOTAL\t\t\t%d\t%d\t%d\t%d\t%d\t%d\n", sum.Requests, sum.Errors, sum.PromptTokens, sum.CompletionTokens,
			sum.Unreported, sum.Limited)
		return tw.Flush()
	}
	var total, totalGPU int64
	if *teams {
		r, err := c.TeamsUsage(ctx, *from, *to)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, r.JSON)
		}
		period(r.From, r.To)
		_, _ = fmt.Fprintln(tw, "TEAM\tCLASS\tWORKLOADS\tHOURS\tGPU-HOURS")
		for _, u := range r.Items {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n", printable(u.Team.Slug), printable(u.GPUClass), u.Workloads, hours(u.Seconds), hours(u.GPUSeconds))
			total, totalGPU = total+u.Seconds, totalGPU+u.GPUSeconds
		}
	} else {
		r, err := c.Usage(ctx, *from, *to)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(term.out, r.JSON)
		}
		period(r.From, r.To)
		_, _ = fmt.Fprintln(tw, "PERSON\tCLASS\tREGION\tWORKLOADS\tHOURS\tGPU-HOURS")
		for _, u := range r.Items {
			who := u.Email
			if who == "" {
				who = "(no account)"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", printable(who), printable(u.GPUClass), printable(u.Region), u.Workloads, hours(u.Seconds), hours(u.GPUSeconds))
			total, totalGPU = total+u.Seconds, totalGPU+u.GPUSeconds
		}
	}
	_, _ = fmt.Fprintf(tw, "TOTAL\t\t\t\t%s\t%s\n", hours(total), hours(totalGPU))
	return tw.Flush()
}
