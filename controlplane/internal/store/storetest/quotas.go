package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// testAddQuota (ADR-0044): AddQuota sets a limit only where a team has none for the class, with its
// cap per person, and never replaces one, a limit of 0 included; only in its own team.
func testAddQuota(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	two := 2
	tx(t, st, func(q store.Queries) error {
		return q.SetQuota(ctx, domain.Quota{TenantID: a.ID, GPUClass: "l40s-48gb", MaxGPUs: 0})
	})
	tx(t, st, func(q store.Queries) error {
		for _, c := range []struct {
			quota domain.Quota
			added bool
		}{
			{domain.Quota{TenantID: a.ID, GPUClass: "nvidia-12gb", MaxGPUs: 4, MaxPerPerson: &two}, true},
			{domain.Quota{TenantID: a.ID, GPUClass: "nvidia-12gb", MaxGPUs: 9}, false},
			{domain.Quota{TenantID: a.ID, GPUClass: "l40s-48gb", MaxGPUs: 9}, false},
			{domain.Quota{TenantID: b.ID, GPUClass: "nvidia-12gb", MaxGPUs: 1}, true},
		} {
			if added, err := q.AddQuota(ctx, c.quota); err != nil || added != c.added {
				t.Errorf("AddQuota(%+v) = %v, %v; want %v", c.quota, added, err, c.added)
			}
		}
		for _, c := range []struct {
			tenant  uuid.UUID
			class   string
			max     int
			perUser *int
		}{{a.ID, "nvidia-12gb", 4, &two}, {a.ID, "l40s-48gb", 0, nil}, {b.ID, "nvidia-12gb", 1, nil}} {
			got, err := q.LockQuota(ctx, c.tenant, c.class)
			if err != nil || got.MaxGPUs != c.max || (got.MaxPerPerson == nil) != (c.perUser == nil) ||
				got.MaxPerPerson != nil && *got.MaxPerPerson != *c.perUser {
				t.Errorf("%s after AddQuota = %+v, %v; want %d, per person %v", c.class, got, err, c.max, c.perUser)
			}
		}
		return nil
	})
	minus := -1
	for what, quota := range map[string]domain.Quota{
		"a negative limit":         {TenantID: a.ID, GPUClass: "nvidia-8gb", MaxGPUs: -1},
		"a negative cap by person": {TenantID: a.ID, GPUClass: "nvidia-8gb", MaxGPUs: 1, MaxPerPerson: &minus},
	} {
		if err := st.InTx(ctx, func(q store.Queries) error { _, err := q.AddQuota(ctx, quota); return err }); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	if err := st.InTx(ctx, func(q store.Queries) error {
		_, err := q.AddQuota(ctx, domain.Quota{TenantID: uuid.New(), GPUClass: "nvidia-8gb", MaxGPUs: 1})
		return err
	}); !domain.IsNotFound(err) {
		t.Errorf("AddQuota for a team that doesn't exist = %v, want not found", err)
	}
}

// testPersonQuotas (ADR-0030): a team's quota may cap what one person holds; an account may have
// its own cap, only in its own team; what each account holds is counted from its own workloads; and
// usage sums by account, class, and region, only within the team and the period.
func testPersonQuotas(t *testing.T, st store.Store) {
	ctx := context.Background()
	a, b := tenant(t, st, "alpha"), tenant(t, st, "bravo")
	user := func(tn domain.Tenant, email string) domain.User {
		t.Helper()
		u := domain.User{ID: uuid.New(), TenantID: tn.ID, Email: email, PasswordHash: "hash", Role: domain.RoleMember, CreatedAt: t0}
		tx(t, st, func(q store.Queries) error { return q.CreateUser(ctx, u) })
		return u
	}
	alice, bob, carol := user(a, "alice@example.com"), user(a, "bob@example.com"), user(b, "carol@example.com")
	launch := func(tn domain.Tenant, by uuid.UUID, state domain.State, gpus int) domain.Workload {
		t.Helper()
		w := domain.Workload{ID: uuid.New(), TenantID: tn.ID, Name: "w", Kind: domain.KindNotebook, State: state,
			ImageID: "img", GPUClass: "l40s-48gb", GPUCount: gpus, Params: map[string]string{}, CreatedBy: "test",
			UserID: by, CreatedAt: t0, UpdatedAt: t0, Region: domain.RegionLocal}
		if state.HoldsCapacity() {
			w.PlacedClass = w.GPUClass
		}
		tx(t, st, func(q store.Queries) error { return q.CreateWorkload(ctx, w) })
		return w
	}
	refused := func(what string, fn func(store.Queries) error) {
		t.Helper()
		if err := st.InTx(ctx, fn); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}
	notFound := func(what string, fn func(store.Queries) error) {
		t.Helper()
		if err := st.InTx(ctx, fn); !domain.IsNotFound(err) {
			t.Errorf("%s = %v, want not found", what, err)
		}
	}

	// The team's quota, with and without a per-person cap.
	one, minus := 1, -1
	tx(t, st, func(q store.Queries) error {
		return q.SetQuota(ctx, domain.Quota{TenantID: a.ID, GPUClass: "l40s-48gb", MaxGPUs: 4, MaxPerPerson: &one})
	})
	one = 7 // the store kept its own copy
	tx(t, st, func(q store.Queries) error {
		got, err := q.LockQuota(ctx, a.ID, "l40s-48gb")
		if err != nil || got.MaxGPUs != 4 || got.MaxPerPerson == nil || *got.MaxPerPerson != 1 {
			t.Errorf("LockQuota with a per-person cap = %+v, %v", got, err)
		}
		qs, err := q.Quotas(ctx, a.ID)
		if err != nil || len(qs) != 1 || qs[0].MaxPerPerson == nil || *qs[0].MaxPerPerson != 1 {
			t.Errorf("Quotas = %+v, %v", qs, err)
		}
		return nil
	})
	refused("a negative per-person cap", func(q store.Queries) error {
		return q.SetQuota(ctx, domain.Quota{TenantID: a.ID, GPUClass: "l40s-48gb", MaxGPUs: 4, MaxPerPerson: &minus})
	})
	zero := 0
	tx(t, st, func(q store.Queries) error {
		if err := q.SetQuota(ctx, domain.Quota{TenantID: a.ID, GPUClass: "h100-80gb", MaxGPUs: 2, MaxPerPerson: &zero}); err != nil {
			return err
		}
		got, err := q.LockQuota(ctx, a.ID, "h100-80gb")
		if err != nil || got.MaxPerPerson == nil || *got.MaxPerPerson != 0 {
			t.Errorf("a per-person cap of 0 = %+v, %v; want kept as 0, not none", got, err)
		}
		if err := q.SetQuota(ctx, domain.Quota{TenantID: a.ID, GPUClass: "h100-80gb", MaxGPUs: 2}); err != nil {
			return err
		}
		got, err = q.LockQuota(ctx, a.ID, "h100-80gb")
		if err != nil || got.MaxPerPerson != nil {
			t.Errorf("a cleared per-person cap = %+v, %v; want none", got, err)
		}
		return nil
	})

	// What each account holds: its own workloads, in quota-holding states, in its team.
	launch(a, alice.ID, domain.StateQueued, 1)
	launch(a, alice.ID, domain.StateStopped, 2)
	launch(a, bob.ID, domain.StateRunning, 2)
	launch(a, uuid.Nil, domain.StateRunning, 1)
	tx(t, st, func(q store.Queries) error {
		for _, c := range []struct {
			tenant, user uuid.UUID
			want         int
		}{{a.ID, alice.ID, 1}, {a.ID, bob.ID, 2}, {b.ID, alice.ID, 0}, {a.ID, carol.ID, 0}} {
			if n, err := q.GPUsHeldBy(ctx, c.tenant, c.user, "l40s-48gb"); err != nil || n != c.want {
				t.Errorf("GPUsHeldBy(%v) = %d, %v; want %d", c.user, n, err, c.want)
			}
		}
		if n, err := q.GPUsHeld(ctx, a.ID, "l40s-48gb"); err != nil || n != 4 {
			t.Errorf("GPUsHeld = %d, %v; want every account's and none's", n, err)
		}
		return nil
	})

	// Fallbacks (ADR-0037): a workload holding capacity counts under the class it runs on; one waiting
	// counts under the class it asked for, even if an earlier attempt ran on a fallback.
	for _, w := range []domain.Workload{
		{State: domain.StateRunning, GPUCount: 3},
		{State: domain.StateQueued, GPUCount: 1},
	} {
		w.ID, w.TenantID, w.Name, w.Kind, w.ImageID, w.Params, w.CreatedBy = uuid.New(), a.ID, "w", domain.KindNotebook, "img", map[string]string{}, "test"
		w.UserID, w.CreatedAt, w.UpdatedAt, w.Region = bob.ID, t0, t0, domain.RegionLocal
		w.GPUClass, w.Fallback, w.PlacedClass = "l40s-48gb", []string{"a100-80gb"}, "a100-80gb"
		tx(t, st, func(q store.Queries) error { return q.CreateWorkload(ctx, w) })
	}
	tx(t, st, func(q store.Queries) error {
		for class, want := range map[string]int{"l40s-48gb": 3, "a100-80gb": 3} {
			if n, err := q.GPUsHeldBy(ctx, a.ID, bob.ID, class); err != nil || n != want {
				t.Errorf("GPUsHeldBy(bob, %s) with a fallback = %d, %v; want %d", class, n, err, want)
			}
		}
		if n, err := q.GPUsHeld(ctx, a.ID, "a100-80gb"); err != nil || n != 3 {
			t.Errorf("GPUsHeld(a100-80gb) with a fallback = %d, %v; want 3", n, err)
		}
		return nil
	})

	// Account quotas: only for an account in the team.
	tx(t, st, func(q store.Queries) error {
		return q.SetAccountQuota(ctx, domain.AccountQuota{TenantID: a.ID, UserID: alice.ID, GPUClass: "l40s-48gb", MaxGPUs: 2})
	})
	notFound("an account quota for another team's account", func(q store.Queries) error {
		return q.SetAccountQuota(ctx, domain.AccountQuota{TenantID: a.ID, UserID: carol.ID, GPUClass: "l40s-48gb", MaxGPUs: 2})
	})
	notFound("an account quota naming another team", func(q store.Queries) error {
		return q.SetAccountQuota(ctx, domain.AccountQuota{TenantID: b.ID, UserID: alice.ID, GPUClass: "l40s-48gb", MaxGPUs: 2})
	})
	refused("a negative account quota", func(q store.Queries) error {
		return q.SetAccountQuota(ctx, domain.AccountQuota{TenantID: a.ID, UserID: bob.ID, GPUClass: "l40s-48gb", MaxGPUs: -1})
	})
	tx(t, st, func(q store.Queries) error {
		if err := q.SetAccountQuota(ctx, domain.AccountQuota{TenantID: a.ID, UserID: alice.ID, GPUClass: "l40s-48gb", MaxGPUs: 3}); err != nil {
			return err
		}
		got, err := q.AccountQuotas(ctx, a.ID)
		if err != nil || len(got) != 1 || got[0].UserID != alice.ID || got[0].MaxGPUs != 3 {
			t.Errorf("AccountQuotas(alpha) = %+v, %v; want alice's, replaced", got, err)
		}
		if got, err := q.AccountQuotas(ctx, b.ID); err != nil || len(got) != 0 {
			t.Errorf("AccountQuotas(bravo) = %+v, %v; want none", got, err)
		}
		return nil
	})
	notFound("deleting it from another team", func(q store.Queries) error { return q.DeleteAccountQuota(ctx, b.ID, alice.ID, "l40s-48gb") })
	tx(t, st, func(q store.Queries) error { return q.DeleteAccountQuota(ctx, a.ID, alice.ID, "l40s-48gb") })
	notFound("deleting it twice", func(q store.Queries) error { return q.DeleteAccountQuota(ctx, a.ID, alice.ID, "l40s-48gb") })

	// Usage totals: by account, class, and region; within the team and the period.
	w1, w2 := launch(a, alice.ID, domain.StateStopped, 1), launch(a, alice.ID, domain.StateStopped, 2)
	wb, wn := launch(a, bob.ID, domain.StateStopped, 1), launch(a, uuid.Nil, domain.StateStopped, 1)
	wc := launch(b, carol.ID, domain.StateStopped, 1)
	record := func(w domain.Workload, at time.Time, class string, seconds int64) {
		t.Helper()
		tx(t, st, func(q store.Queries) error {
			_, err := q.InsertUsageIfAbsent(ctx, domain.UsageRecord{WorkloadID: w.ID, PeriodStart: at, TenantID: w.TenantID,
				GPUClass: class, GPUCount: w.GPUCount, Seconds: seconds, Region: domain.RegionLocal})
			return err
		})
	}
	record(w1, t0, "l40s-48gb", 3600)
	record(w1, t0.Add(time.Hour), "l40s-48gb", 1800)
	record(w2, t0, "l40s-48gb", 600)
	record(w2, t0.Add(2*time.Hour), "cpu-4c-16g", 60) // a fallback ran on CPU: its own row
	record(wb, t0, "l40s-48gb", 100)
	record(wn, t0, "l40s-48gb", 10)
	record(wb, t0.Add(-time.Hour), "l40s-48gb", 999)  // before the period
	record(wb, t0.Add(3*time.Hour), "l40s-48gb", 999) // at its end: excluded
	record(wc, t0, "l40s-48gb", 999)                  // another team
	tx(t, st, func(q store.Queries) error {
		got, err := q.UsageTotals(ctx, a.ID, t0, t0.Add(3*time.Hour))
		if err != nil {
			return err
		}
		type key struct {
			user  uuid.UUID
			class string
		}
		want := map[key]domain.UsageTotal{
			{alice.ID, "l40s-48gb"}:  {Workloads: 2, Seconds: 3600 + 1800 + 600, GPUSeconds: 3600 + 1800 + 2*600},
			{alice.ID, "cpu-4c-16g"}: {Workloads: 1, Seconds: 60, GPUSeconds: 120},
			{bob.ID, "l40s-48gb"}:    {Workloads: 1, Seconds: 100, GPUSeconds: 100},
			{uuid.Nil, "l40s-48gb"}:  {Workloads: 1, Seconds: 10, GPUSeconds: 10},
		}
		if len(got) != len(want) {
			t.Errorf("UsageTotals = %+v; want %d rows", got, len(want))
		}
		for _, u := range got {
			w, ok := want[key{u.UserID, u.GPUClass}]
			if !ok || u.Region != domain.RegionLocal || u.Workloads != w.Workloads || u.Seconds != w.Seconds || u.GPUSeconds != w.GPUSeconds {
				t.Errorf("UsageTotals row %+v; want %+v", u, w)
			}
		}
		if got[0].UserID != uuid.Nil {
			t.Errorf("UsageTotals' first row = %+v; want the workloads without an account first", got[0])
		}
		if got, err := q.UsageTotals(ctx, b.ID, t0, t0.Add(time.Hour)); err != nil || len(got) != 1 || got[0].UserID != carol.ID {
			t.Errorf("UsageTotals(bravo) = %+v, %v; want only carol's", got, err)
		}
		return nil
	})
}
