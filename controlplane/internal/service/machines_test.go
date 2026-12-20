package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

func TestMachineCertificateLifecycleMetadata(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		before, after, revoked time.Time
		status                 string
		online                 bool
	}{
		{"active", testutil.T0.Add(-time.Minute), testutil.T0.Add(time.Hour), time.Time{}, "active", true},
		{"expires at the deadline", testutil.T0.Add(-time.Hour), testutil.T0, time.Time{}, "expired", false},
		{"not yet valid", testutil.T0.Add(time.Minute), testutil.T0.Add(time.Hour), time.Time{}, "not_yet_valid", false},
		{"revoked", testutil.T0.Add(-time.Minute), testutil.T0.Add(time.Hour), testutil.T0, "revoked", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := testutil.SeededStore(t)
			clock := testutil.NewClock(testutil.T0)
			svc := service.New(st, testutil.Catalog(t), clock.Now)
			id := uuid.New()
			if err := st.InTx(ctx, func(q store.Queries) error {
				tenant, err := q.TenantBySlug(ctx, "acme")
				if err != nil {
					return err
				}
				m := domain.Machine{ID: id, TenantID: tenant.ID, Name: "worker", Region: domain.RegionLocal, OS: "linux", Arch: "amd64", Sharing: domain.SharingPrivate, LastSeenAt: clock.Now(), CreatedAt: clock.Now()}
				if err = q.CreateMachine(ctx, m); err != nil {
					return err
				}
				return q.CreateAgentCertificate(ctx, domain.AgentCertificate{MachineID: id, TenantID: tenant.ID, Fingerprint: "public-fingerprint", Certificate: []byte("public certificate"), NotBefore: tc.before, NotAfter: tc.after, RevokedAt: tc.revoked})
			}); err != nil {
				t.Fatal(err)
			}
			info, err := svc.GetMachine(ctx, testutil.Acme, id)
			if err != nil {
				t.Fatal(err)
			}
			if info.AgentCertificate == nil || info.AgentCertificate.Status != tc.status || !info.AgentCertificate.ExpiresAt.Equal(tc.after) || info.Online != tc.online {
				t.Fatalf("incorrect certificate metadata: %+v", info.AgentCertificate)
			}
			list, err := svc.ListMachines(ctx, testutil.Acme)
			if err != nil || len(list) != 1 || list[0].AgentCertificate.Status != tc.status {
				t.Fatal("list metadata differs from get")
			}
			if _, err = svc.GetMachine(ctx, testutil.Globex, id); !domain.IsNotFound(err) {
				t.Fatal("certificate metadata leaked across tenants")
			}
		})
	}
}

// A tenant sees only its own machines, with only its own workloads counted on them; another tenant's
// machine is not found.
func TestMachinesAreTheTenantsOwn(t *testing.T) {
	st := testutil.SeededStore(t)
	clock := testutil.NewClock(testutil.T0)
	svc := service.New(st, testutil.Catalog(t), clock.Now)
	ctx := context.Background()
	studio, laptop := uuid.New(), uuid.New()
	err := st.InTx(ctx, func(q store.Queries) error {
		acme, err := q.TenantBySlug(ctx, "acme")
		if err != nil {
			return err
		}
		for _, m := range []domain.Machine{
			{ID: studio, TenantID: acme.ID, Name: "studio", Region: domain.RegionLocal, OS: "darwin", Arch: "arm64", CPUs: 12,
				MemoryMiB: 36 * 1024, Sharing: domain.SharingPrivate, LastSeenAt: testutil.T0.Add(-time.Minute), CreatedAt: testutil.T0},
			{ID: laptop, TenantID: acme.ID, Name: "laptop", Region: domain.RegionLocal, OS: "darwin", Arch: "arm64",
				Sharing: domain.SharingPrivate, LastSeenAt: testutil.T0.Add(-time.Hour), CreatedAt: testutil.T0},
		} {
			if err := q.CreateMachine(ctx, m); err != nil {
				return err
			}
		}
		for i, state := range []domain.State{domain.StateRunning, domain.StateProvisioning, domain.StateStopped} {
			if err := q.CreateWorkload(ctx, domain.Workload{ID: uuid.New(), TenantID: acme.ID, Name: "w", Kind: domain.KindNotebook,
				State: state, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1, CreatedBy: "t", MachineID: studio,
				CreatedAt: testutil.T0.Add(time.Duration(i) * time.Second), UpdatedAt: testutil.T0, Region: domain.RegionLocal}); err != nil {
				return err
			}
		}
		// Another tenant's workload on acme's machine (as a guest will be, with sharing): it must
		// never count, or show, in acme's view.
		globex, err := q.TenantBySlug(ctx, "globex")
		if err != nil {
			return err
		}
		return q.CreateWorkload(ctx, domain.Workload{ID: uuid.New(), TenantID: globex.ID, Name: "guest", Kind: domain.KindNotebook,
			State: domain.StateRunning, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1, CreatedBy: "t", MachineID: studio,
			CreatedAt: testutil.T0, UpdatedAt: testutil.T0, Region: domain.RegionLocal})
	})
	if err != nil {
		t.Fatal(err)
	}

	machines, err := svc.ListMachines(ctx, testutil.Acme)
	if err != nil || len(machines) != 2 {
		t.Fatalf("acme's machines = %+v, %v", machines, err)
	}
	byName := map[string]service.MachineInfo{}
	for _, m := range machines {
		byName[m.Name] = m
	}
	if s := byName["studio"]; !s.Online || s.Workloads != 2 {
		t.Errorf("studio = online %v, %d workloads; want online, 2 (not the stopped one, nor globex's)", s.Online, s.Workloads)
	}
	if l := byName["laptop"]; l.Online || l.Workloads != 0 {
		t.Errorf("laptop = online %v, %d workloads; want offline (seen an hour ago), 0", l.Online, l.Workloads)
	}

	if others, err := svc.ListMachines(ctx, testutil.Globex); err != nil || len(others) != 0 {
		t.Errorf("globex sees %+v, %v; want none of acme's", others, err)
	}
	_, err = svc.GetMachine(ctx, testutil.Globex, studio)
	wantCode(t, err, domain.CodeNotFound)
	if m, err := svc.GetMachine(ctx, testutil.Acme, studio); err != nil || m.Name != "studio" {
		t.Errorf("acme's own machine = %+v, %v", m, err)
	}
}

// Each of a machine's GPUs shows the class it runs as (ADR-0044): by name, or by memory; none for a
// card below every class, or for a class the team may not launch (an invited team and a GeForce).
func TestMachinesShowEachGPUsClass(t *testing.T) {
	st := testutil.SeededStore(t)
	svc := service.New(st, testutil.Catalog(t), testutil.NewClock(testutil.T0).Now)
	ctx := context.Background()
	gpus := []domain.Accelerator{
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA L40S", Count: 1, MemoryMiB: 46068},
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce RTX 3060", Count: 1, MemoryMiB: 12288},
		{Kind: domain.AcceleratorNVIDIA, Model: "NVIDIA GeForce GT 1030", Count: 1, MemoryMiB: 2048},
	}
	for _, slug := range []string{"internal", "acme"} {
		if err := st.InTx(ctx, func(q store.Queries) error {
			tn, err := q.TenantBySlug(ctx, slug)
			if err != nil {
				return err
			}
			return q.CreateMachine(ctx, domain.Machine{ID: uuid.New(), TenantID: tn.ID, Name: "pc", Region: domain.RegionLocal, OS: "linux",
				Arch: "amd64", CPUs: 16, MemoryMiB: 64 * 1024, Accelerators: gpus, Sharing: domain.SharingPrivate, CreatedAt: testutil.T0})
		}); err != nil {
			t.Fatal(err)
		}
	}
	for p, want := range map[*domain.Principal][]string{
		&testutil.Internal: {"l40s-48gb", "nvidia-12gb", ""},
		&testutil.Acme:     {"l40s-48gb", "", ""}, // nvidia-12gb is internal_only
	} {
		machines, err := svc.ListMachines(ctx, *p)
		if err != nil || len(machines) != 1 {
			t.Fatalf("%s's machines = %+v, %v", p.TenantSlug, machines, err)
		}
		if got := machines[0].GPUClasses; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Errorf("%s's GPU classes = %q, want %q", p.TenantSlug, got, want)
		}
	}
}
