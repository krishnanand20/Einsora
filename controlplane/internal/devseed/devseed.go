// Package devseed creates the tenants used by `einsora dev` and by tests.
package devseed

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

type seedTenant struct {
	slug, name string
	tier       domain.IsolationTier
	quotas     map[string]int
}

var tenants = []seedTenant{
	{"acme", "Acme Robotics (invited team)", domain.TierUntrusted, map[string]int{"l40s-48gb": 2, "a100-80gb": 1}},
	{"globex", "Globex (community users)", domain.TierUntrusted, map[string]int{"l40s-48gb": 1}},
	// The trusted tenant can also use this machine's GPU or CPUs through the agent backend
	// (EINSORA_CLUSTER_BACKEND=agent EINSORA_MACHINE_OWNER=internal).
	{"internal", "Einsora internal", domain.TierTrusted, map[string]int{
		"l40s-48gb": 4, "a100-80gb": 2, "rtx4090-24gb": 2,
		"apple-silicon-8gb": 1, "apple-silicon-16gb": 1, "apple-silicon-32gb": 1, "apple-silicon-64gb": 1, "apple-silicon-128gb": 1,
		"nvidia-4gb": 1, "nvidia-6gb": 1, "nvidia-8gb": 1, "nvidia-12gb": 1, "nvidia-16gb": 1,
		"nvidia-24gb": 1, "nvidia-32gb": 1, "nvidia-48gb": 1, "nvidia-80gb": 1, "nvidia-96gb": 1,
		"cpu-2c-4g": 4, "cpu-2c-8g": 4, "cpu-4c-16g": 2, "cpu-16c-64g": 1,
	}},
}

// Seed is idempotent: existing tenants are left alone. A new tenant gets its listed limits, and 0 for
// every other class in cat, as a team made through the API has a limit for every class: so filling in
// limits for classes added later (service.AddClassLimits) leaves the dev teams as they are.
func Seed(ctx context.Context, st store.Store, cat *catalog.Catalog, now time.Time) error {
	return st.InTx(ctx, func(q store.Queries) error {
		for _, s := range tenants {
			if _, err := q.TenantBySlug(ctx, s.slug); err == nil {
				continue
			} else if !domain.IsNotFound(err) {
				return err
			}
			t := domain.Tenant{ID: uuid.Must(uuid.NewV7()), Slug: s.slug, Name: s.name, Tier: s.tier, CreatedAt: now.UTC()}
			if err := q.CreateTenant(ctx, t); err != nil {
				return err
			}
			limits := map[string]int{}
			for _, g := range cat.GPUClasses {
				limits[g.ID] = 0
			}
			for class, n := range s.quotas {
				limits[class] = n
			}
			for class, n := range limits {
				if err := q.SetQuota(ctx, domain.Quota{TenantID: t.ID, GPUClass: class, MaxGPUs: n}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
