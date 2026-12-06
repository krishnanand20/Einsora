// Package service holds the business operations behind the API. Every method is
// tenant-scoped through the caller's Principal; nothing here talks to Kubernetes.
package service

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

type Service struct {
	enrollment *enrollmentConfig
	store      store.Store
	catalog    *catalog.Catalog
	now        func() time.Time
	logins     *loginLimiter
	dummy      dummyHash
	// hashSlots bounds concurrent password hashing: each argon2id call takes 64 MiB, so unbounded
	// parallel sign-ins could exhaust memory (on a Mac, the memory the owner's GPU work shares).
	hashSlots chan struct{}
	// swept is when expired idempotency keys were last removed (Unix nanoseconds), so it's done at
	// most once a minute (ADR-0037).
	swept atomic.Int64
}

func New(st store.Store, cat *catalog.Catalog, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{store: st, catalog: cat, now: now, logins: newLoginLimiter(),
		hashSlots: make(chan struct{}, min(4, max(1, runtime.NumCPU()/2)))}
}

// withTenant resolves the caller's tenant and runs fn in the same transaction.
func (s *Service) withTenant(ctx context.Context, p domain.Principal, fn func(store.Queries, domain.Tenant) error) error {
	return s.store.InTx(ctx, func(q store.Queries) error {
		t, err := q.TenantBySlug(ctx, p.TenantSlug)
		if domain.IsNotFound(err) {
			return domain.Errorf(domain.CodeForbidden, "account is not a member of tenant %q", p.TenantSlug)
		}
		if err != nil {
			return err
		}
		return fn(q, t)
	})
}

// VisibleCatalog returns the regions, and the classes and images the caller's tenant may launch.
func (s *Service) VisibleCatalog(ctx context.Context, p domain.Principal) (catalog.Catalog, error) {
	out := catalog.Catalog{Regions: s.catalog.Regions, Images: s.catalog.Images}
	err := s.withTenant(ctx, p, func(_ store.Queries, t domain.Tenant) error {
		for _, g := range s.catalog.GPUClasses {
			if g.VisibleTo(t.Tier) {
				out.GPUClasses = append(out.GPUClasses, g)
			}
		}
		return nil
	})
	return out, err
}

func (s *Service) CreateWorkload(ctx context.Context, p domain.Principal, in CreateWorkloadInput) (domain.Workload, error) {
	if err := in.validate(); err != nil {
		return domain.Workload{}, err
	}
	var w domain.Workload
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		region, err := s.checkCatalog(t, in)
		if err != nil {
			return err
		}
		if err := checkQuota(ctx, q, t.ID, in.GPUClass, in.GPUCount, p.UserID, true); err != nil {
			return err
		}
		after, _ := in.fallbackAfter() // validated above
		now := s.now().UTC()
		w = domain.Workload{
			ID: uuid.Must(uuid.NewV7()), TenantID: t.ID, Name: in.Name, Kind: in.Kind,
			State: domain.StatePending, ImageID: in.ImageID, GPUClass: in.GPUClass,
			GPUCount: in.GPUCount, Params: in.params(), CreatedBy: p.Subject, UserID: p.UserID,
			CreatedAt: now, UpdatedAt: now, Region: region,
			Fallback: slices.Clone(in.Fallback), FallbackAfter: after,
		}
		if err := q.CreateWorkload(ctx, w); err != nil {
			return err
		}
		created := w
		created.State = "" // the first event comes from nowhere
		return q.AppendEvent(ctx, event(created, domain.StatePending, "created by "+p.Actor(), now))
	})
	return w, err
}

// ListWorkloads returns the caller's workloads: their team's, or a member's own (ADR-0029).
// includeDeleted adds deleted ones, whose timeline and export stay available (ADR-0015).
func (s *Service) ListWorkloads(ctx context.Context, p domain.Principal, includeDeleted bool) ([]domain.Workload, error) {
	var out []domain.Workload
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		var err error
		if includeDeleted {
			out, err = q.ListWorkloadHistory(ctx, t.ID)
		} else {
			out, err = q.ListWorkloads(ctx, t.ID)
		}
		out = visible(p, out)
		return err
	})
	return out, err
}

func (s *Service) GetWorkload(ctx context.Context, p domain.Principal, id uuid.UUID) (domain.Workload, error) {
	return s.withWorkload(ctx, p, id, func(store.Queries, domain.Tenant, *domain.Workload) error { return nil })
}

// GetWorkloadHistory is GetWorkload including deleted workloads, for reading their history.
func (s *Service) GetWorkloadHistory(ctx context.Context, p domain.Principal, id uuid.UUID) (domain.Workload, error) {
	var w domain.Workload
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		var err error
		if w, err = q.GetWorkloadHistory(ctx, t.ID, id); err == nil && !sees(p, w) {
			return hiddenWorkload()
		}
		return err
	})
	return w, err
}

// StopWorkload releases the GPU. VMs and notebooks keep their disks; endpoints are torn down.
func (s *Service) StopWorkload(ctx context.Context, p domain.Principal, id uuid.UUID) (domain.Workload, error) {
	return s.withWorkload(ctx, p, id, func(q store.Queries, _ domain.Tenant, w *domain.Workload) error {
		if w.State != domain.StateProvisioning && w.State != domain.StateRunning {
			return domain.Errorf(domain.CodeInvalidTransition, "only provisioning or running workloads can be stopped (this one is %s)", w.State)
		}
		return Transition(ctx, q, w, domain.StateStopping, "stop requested by "+p.Actor(), s.now())
	})
}

// StartWorkload re-queues a stopped or failed workload; it must fit the quota again.
func (s *Service) StartWorkload(ctx context.Context, p domain.Principal, id uuid.UUID) (domain.Workload, error) {
	return s.withWorkload(ctx, p, id, func(q store.Queries, t domain.Tenant, w *domain.Workload) error {
		if w.State != domain.StateStopped && w.State != domain.StateFailed {
			return domain.Errorf(domain.CodeInvalidTransition, "only stopped or failed workloads can be started (this one is %s)", w.State)
		}
		// The catalog or the tenant's tier may have changed since it was created.
		img, okImage := s.catalog.Image(w.ImageID)
		gpu, okClass := s.catalog.GPUClass(w.GPUClass)
		if !okImage || !okClass {
			return domain.Errorf(domain.CodeInvalid, "its image or gpu_class is no longer offered by this installation")
		}
		if _, err := catalog.CheckLaunch(t.Tier, gpu, img, w.Kind, w.Region); err != nil {
			return err
		}
		// It counts against the account that made it, whoever starts it (ADR-0030).
		if err := checkQuota(ctx, q, t.ID, w.GPUClass, w.GPUCount, w.UserID, w.UserID == p.UserID); err != nil {
			return err
		}
		return Transition(ctx, q, w, domain.StatePending, "start requested by "+p.Actor(), s.now())
	})
}

// DeleteWorkload is idempotent: deleting a workload that is already deleting succeeds.
func (s *Service) DeleteWorkload(ctx context.Context, p domain.Principal, id uuid.UUID) (domain.Workload, error) {
	return s.withWorkload(ctx, p, id, func(q store.Queries, _ domain.Tenant, w *domain.Workload) error {
		if w.State == domain.StateDeleting {
			return nil
		}
		return Transition(ctx, q, w, domain.StateDeleting, "delete requested by "+p.Actor(), s.now())
	})
}

// withWorkload loads the caller's workload id and runs fn on it in one transaction. A workload the
// caller mayn't see is not found (ADR-0029).
func (s *Service) withWorkload(ctx context.Context, p domain.Principal, id uuid.UUID,
	fn func(store.Queries, domain.Tenant, *domain.Workload) error,
) (domain.Workload, error) {
	var w domain.Workload
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		var err error
		if w, err = q.GetWorkload(ctx, t.ID, id); err != nil {
			return err
		}
		if !sees(p, w) {
			return hiddenWorkload()
		}
		return fn(q, t, &w)
	})
	return w, err
}

// checkCatalog checks a new workload against the catalog and returns its region: the one
// requested, or the catalog's default (ADR-0009).
func (s *Service) checkCatalog(t domain.Tenant, in CreateWorkloadInput) (domain.Region, error) {
	region := in.Region
	if region == "" {
		region = s.catalog.DefaultRegion()
	}
	if _, ok := s.catalog.Region(region); !ok {
		return "", domain.Errorf(domain.CodeInvalid, "unknown region %q", region)
	}
	img, ok := s.catalog.Image(in.ImageID)
	if !ok || img.Kind != in.Kind {
		return "", domain.Errorf(domain.CodeInvalid, "unknown %s image %q", in.Kind, in.ImageID)
	}
	gpu, ok := s.catalog.GPUClass(in.GPUClass)
	if !ok || !gpu.VisibleTo(t.Tier) {
		return "", domain.Errorf(domain.CodeInvalid, "unknown gpu_class %q", in.GPUClass) // don't confirm hidden classes exist
	}
	rt, err := catalog.CheckLaunch(t.Tier, gpu, img, in.Kind, region)
	if err != nil {
		return "", err
	}
	// Each fallback must be one it could launch on too (ADR-0037), checked again at admission.
	for _, class := range in.Fallback {
		fb, ok := s.catalog.GPUClass(class)
		if !ok || !fb.VisibleTo(t.Tier) {
			return "", domain.Errorf(domain.CodeInvalid, "unknown fallback class %q", class)
		}
		fbRuntime, err := catalog.CheckLaunch(t.Tier, fb, img, in.Kind, region)
		if err != nil {
			return "", domain.Errorf(domain.CodeInvalid, "fallback %q: %s", class, userMessage(err))
		}
		// An endpoint has one model, so every class it may run on must load the same format.
		if in.Kind == domain.KindEndpoint && fbRuntime.ModelFormat != rt.ModelFormat {
			return "", domain.Errorf(domain.CodeInvalid, "fallback %q loads %s models, and %q loads %s: an endpoint's model has one format",
				class, fbRuntime.ModelFormat, in.GPUClass, rt.ModelFormat)
		}
	}
	return region, nil
}

// userMessage is a domain error's message, shown to users, or the error itself.
func userMessage(err error) string {
	var de *domain.Error
	if errors.As(err, &de) {
		return de.Message
	}
	return err.Error()
}

// CheckQuota refuses placing w on class, a fallback (ADR-0037), if its GPUs would take the team or
// w's creator past their limit for that class. Call it in the transaction that places w: LockQuota
// serializes it with launches in the team. While waiting, w counts under the class it asked for.
func CheckQuota(ctx context.Context, q store.Queries, w domain.Workload, class string) error {
	return checkQuota(ctx, q, w.TenantID, class, w.GPUCount, w.UserID, false)
}

// checkQuota refuses want more GPUs of gpuClass if they'd take the team, or account (the workload's
// creator; uuid.Nil for none), past a limit (ADR-0030). mine says whether account is the caller, for
// the message. LockQuota serializes launches in the team, so both checks hold under concurrency.
func checkQuota(ctx context.Context, q store.Queries, tenantID uuid.UUID, gpuClass string, want int, account uuid.UUID, mine bool) error {
	quota, err := q.LockQuota(ctx, tenantID, gpuClass)
	if err != nil {
		return err
	}
	used, err := q.GPUsHeld(ctx, tenantID, gpuClass)
	if err != nil {
		return err
	}
	if used+want > quota.MaxGPUs {
		return domain.Errorf(domain.CodeQuotaExceeded,
			"the team's %s quota: %d of %d GPUs in use by its people, %d requested", gpuClass, used, quota.MaxGPUs, want)
	}
	if account == uuid.Nil {
		return nil
	}
	limit, own, err := personLimit(ctx, q, tenantID, account, quota)
	if err != nil || limit == nil {
		return err
	}
	held, err := q.GPUsHeldBy(ctx, tenantID, account, gpuClass)
	if err != nil {
		return err
	}
	if held+want > *limit {
		whose := "your"
		if !mine {
			whose = "its creator's"
		}
		which := fmt.Sprintf("the team's %s limit per person", gpuClass)
		if own {
			which = fmt.Sprintf("%s own %s limit", whose, gpuClass)
		}
		return domain.Errorf(domain.CodeQuotaExceeded, "%s: %d of %d GPUs in use by %s workloads, %d requested",
			which, held, *limit, whose, want)
	}
	return nil
}
