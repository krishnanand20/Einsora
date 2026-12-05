package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// The owner sets a class's limits from the CLI, and reads its usage (ADR-0030).
func TestCLIQuotasAndUsage(t *testing.T) {
	h, svc := newLocalCLIHarness(t)
	ctx := context.Background()
	h.must("quotas", "set", "l40s-48gb", "-team", "8")
	if out := h.must("quotas"); !strings.Contains(out, "l40s-48gb") || !strings.Contains(out, "8") {
		t.Errorf("quotas:\n%s", out)
	}

	h.must("teams", "create", "cs101")
	t.Setenv("EINSORA_TEAM", "cs101")
	link, err := runClientOut(t, "invites", "create", "s1@example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, token, _ := strings.Cut(strings.TrimSpace(link), "/invite#")
	if _, _, err := svc.AcceptInvite(ctx, token, cliPassword, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	h.must("quotas", "set", "l40s-48gb", "-per-person", "1")
	h.must("quotas", "set", "l40s-48gb", "-member", "s1@example.com", "-max", "2")
	out := h.must("quotas")
	if !strings.Contains(out, "Own limits") || !strings.Contains(out, "s1@example.com") {
		t.Errorf("quotas with an own limit:\n%s", out)
	}
	h.must("quotas", "set", "l40s-48gb", "-member", "s1@example.com", "-max", "none")
	if out := h.must("quotas"); strings.Contains(out, "Own limits") {
		t.Errorf("quotas after removing the own limit:\n%s", out)
	}
	for _, args := range [][]string{
		{"quotas", "set", "l40s-48gb"},
		{"quotas", "set", "l40s-48gb", "-max", "2"},
		{"quotas", "set", "l40s-48gb", "-per-person", "-1"},
		{"quotas", "set", "l40s-48gb", "-member", "s1@example.com"},
		{"quotas", "set", "no-such-class", "-per-person", "1"},
		{"usage", "-from", "yesterday"},
	} {
		if _, err := h.run("", args...); err == nil {
			t.Errorf("einsora %s succeeded", strings.Join(args, " "))
		}
	}

	// s1 ran a notebook for an hour and a half, as metering records it.
	session, err := svc.Login(ctx, "s1@example.com", cliPassword, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	s1, err := svc.PrincipalForSession(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	w, err := svc.CreateWorkload(ctx, s1, service.CreateWorkloadInput{Name: "nb", Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	err = h.st.InTx(ctx, func(q store.Queries) error {
		for i, seconds := range []int64{3600, 1800} {
			if _, err := q.InsertUsageIfAbsent(ctx, domain.UsageRecord{WorkloadID: w.ID, TenantID: w.TenantID, GPUClass: "l40s-48gb",
				GPUCount: 1, Seconds: seconds, Region: w.Region, PeriodStart: hour.Add(time.Duration(i) * time.Hour)}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	from := hour.Format(time.DateOnly)
	if out := h.must("usage", "-from", from); !strings.Contains(out, "s1@example.com") || !strings.Contains(out, "1.50") {
		t.Errorf("usage:\n%s", out)
	}
	t.Setenv("EINSORA_TEAM", "")
	if out := h.must("usage", "-teams", "-from", from); !strings.Contains(out, "cs101") || !strings.Contains(out, "1.50") {
		t.Errorf("usage -teams:\n%s", out)
	}
}
