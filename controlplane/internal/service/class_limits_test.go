package service_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/store/memstore"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// Classes added to the catalog after a team was made get a limit like the team's others, from its
// limits for classes like them: the same accelerator, offered to the same teams (ADR-0044). With none,
// 0. Limits that exist never change.
func TestAddClassLimits(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	cat := testutil.Catalog(t)
	svc := service.New(st, cat, testutil.NewClock(testutil.T0).Now)
	team := func(slug string, limits map[string]domain.Quota) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if err := st.InTx(ctx, func(q store.Queries) error {
			if err := q.CreateTenant(ctx, domain.Tenant{ID: id, Slug: slug, Name: slug, Tier: domain.TierTrusted, CreatedAt: testutil.T0}); err != nil {
				return err
			}
			for class, quota := range limits {
				quota.TenantID, quota.GPUClass = id, class
				if err := q.SetQuota(ctx, quota); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// Made before the catalog had classes by memory. Its consumer NVIDIA limit (the RTX 4090's, not the
	// datacenter cards'), the strictest cap between its two largest Apple limits, and its CPU limit.
	before := team("before", map[string]domain.Quota{
		"l40s-48gb": {MaxGPUs: 4, MaxPerPerson: ptr(2)}, "a100-80gb": {MaxGPUs: 4}, "rtx4090-24gb": {MaxGPUs: 1, MaxPerPerson: ptr(1)},
		"apple-silicon-16gb": {MaxGPUs: 3}, "apple-silicon-32gb": {MaxGPUs: 3, MaxPerPerson: ptr(2)}, "cpu-2c-8g": {MaxGPUs: 8},
	})
	// Datacenter cards allowed, the RTX 4090 refused on purpose; and no CPU class at all.
	no4090 := team("no-4090", map[string]domain.Quota{"l40s-48gb": {MaxGPUs: 4}, "a100-80gb": {MaxGPUs: 4}, "rtx4090-24gb": {MaxGPUs: 0}})
	// Only Apple limits: nothing is inferred for NVIDIA or CPU classes from them.
	appleOnly := team("apple-only", map[string]domain.Quota{"apple-silicon-16gb": {MaxGPUs: 2}})
	none := team("none", nil)

	added, err := svc.AddClassLimits(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) == 0 {
		t.Fatal("added no limits")
	}
	for _, c := range []struct {
		tenant    uuid.UUID
		class     string
		max       int
		perPerson *int
	}{
		{before, "l40s-48gb", 4, ptr(2)}, // unchanged
		{before, "rtx4090-24gb", 1, ptr(1)},
		{before, "nvidia-12gb", 1, ptr(1)},
		{before, "nvidia-96gb", 1, ptr(1)},
		{before, "apple-silicon-8gb", 3, ptr(2)},
		{before, "apple-silicon-128gb", 3, ptr(2)},
		{before, "cpu-16c-64g", 8, nil},
		{no4090, "rtx4090-24gb", 0, nil},
		{no4090, "nvidia-12gb", 0, nil},
		{no4090, "nvidia-80gb", 0, nil},
		{no4090, "apple-silicon-8gb", 0, nil},
		{no4090, "cpu-2c-8g", 0, nil},
		{appleOnly, "apple-silicon-8gb", 2, nil},
		{appleOnly, "nvidia-12gb", 0, nil},
		{appleOnly, "l40s-48gb", 0, nil},
		{appleOnly, "cpu-2c-8g", 0, nil},
	} {
		var got domain.Quota
		if err := st.InTx(ctx, func(q store.Queries) (err error) { got, err = q.LockQuota(ctx, c.tenant, c.class); return err }); err != nil {
			t.Fatal(err)
		}
		if got.MaxGPUs != c.max || (got.MaxPerPerson == nil) != (c.perPerson == nil) || got.MaxPerPerson != nil && *got.MaxPerPerson != *c.perPerson {
			t.Errorf("%s: limit = %d, per person %v; want %d, %v", c.class, got.MaxGPUs, got.MaxPerPerson, c.max, c.perPerson)
		}
	}
	for _, id := range []uuid.UUID{before, no4090, appleOnly, none} {
		var quotas []domain.Quota
		if err := st.InTx(ctx, func(q store.Queries) (err error) { quotas, err = q.Quotas(ctx, id); return err }); err != nil {
			t.Fatal(err)
		}
		if want := len(cat.GPUClasses); id == none && len(quotas) != 0 || id != none && len(quotas) != want {
			t.Errorf("team %s has %d limits; want one per class (%d), or none for a team with none", id, len(quotas), want)
		}
	}
	if again, err := svc.AddClassLimits(ctx); err != nil || len(again) != 0 {
		t.Errorf("a second run added %v, %v; want nothing", again, err)
	}

	// Teams made with a limit for every class, the dev teams among them, get nothing.
	svc, _ = setup(t)
	if added, err := svc.AddClassLimits(ctx); err != nil || len(added) != 0 {
		t.Errorf("on the dev teams: added %v, %v; want nothing", added, err)
	}
}
