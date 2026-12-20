package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// MachineInfo is one of the caller's tenant's machines, as the store knows it: whether it's online
// comes from when its agent was last seen, never from asking the machine (rule 1).
type MachineInfo struct {
	domain.Machine
	Online           bool
	AgentCertificate *MachineCertificateInfo
	// Workloads counts the tenant's own workloads holding the machine now (provisioning, running,
	// stopping, or being deleted). Another tenant's never show here, even on the tenant's machine.
	Workloads int
	// GPUClasses holds, for each of Accelerators, the class it belongs to in the machine's region, as
	// placement matches it (ADR-0044); "" for none, or for a class the team may not launch.
	GPUClasses []string
}

// MachineCertificateInfo is public lifecycle metadata, never certificate/key material.
type MachineCertificateInfo struct {
	Status    string // active | expired | revoked | not_yet_valid
	ExpiresAt time.Time
	RevokedAt time.Time
}

// ListMachines lists the caller's tenant's machines, by name.
func (s *Service) ListMachines(ctx context.Context, p domain.Principal) ([]MachineInfo, error) {
	var out []MachineInfo
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		machines, err := q.ListMachines(ctx, t.ID)
		if err != nil {
			return err
		}
		counts, err := workloadsByMachine(ctx, q, p, t.ID)
		if err != nil {
			return err
		}
		now := s.now()
		for _, m := range machines {
			info, err := s.machineInfo(ctx, q, t, m, counts[m.ID], now)
			if err != nil {
				return err
			}
			out = append(out, info)
		}
		return nil
	})
	return out, err
}

// GetMachine returns one of the caller's tenant's machines. Another tenant's is not found.
func (s *Service) GetMachine(ctx context.Context, p domain.Principal, id uuid.UUID) (MachineInfo, error) {
	var out MachineInfo
	err := s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		m, err := q.GetMachine(ctx, t.ID, id)
		if err != nil {
			return err
		}
		counts, err := workloadsByMachine(ctx, q, p, t.ID)
		if err != nil {
			return err
		}
		out, err = s.machineInfo(ctx, q, t, m, counts[m.ID], s.now())
		return err
	})
	return out, err
}

func (s *Service) machineInfo(ctx context.Context, q store.Queries, t domain.Tenant, m domain.Machine, workloads int, now time.Time) (MachineInfo, error) {
	out := MachineInfo{Machine: m, Online: m.Online(now), Workloads: workloads, GPUClasses: make([]string, len(m.Accelerators))}
	for i, a := range m.Accelerators {
		if g, ok := s.catalog.ClassOf(a, m.Region); ok && g.VisibleTo(t.Tier) {
			out.GPUClasses[i] = g.ID
		}
	}
	c, err := q.AgentCertificate(ctx, m.TenantID, m.ID)
	if domain.IsNotFound(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	status := "active"
	switch {
	case !c.RevokedAt.IsZero():
		status = "revoked"
	case !now.Before(c.NotAfter):
		status = "expired"
	case now.Before(c.NotBefore):
		status = "not_yet_valid"
	}
	out.Online = out.Online && c.ValidAt(now)
	out.AgentCertificate = &MachineCertificateInfo{Status: status, ExpiresAt: c.NotAfter, RevokedAt: c.RevokedAt}
	return out, nil
}

// workloadsByMachine counts the workloads holding each machine that p may see: its team's, or a
// member's own (ADR-0029), so counts don't show a member anyone else's work.
func workloadsByMachine(ctx context.Context, q store.Queries, p domain.Principal, tenantID uuid.UUID) (map[uuid.UUID]int, error) {
	ws, err := q.ListWorkloads(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	counts := map[uuid.UUID]int{}
	for _, w := range visible(p, ws) {
		if w.MachineID != uuid.Nil && w.State.HoldsCapacity() {
			counts[w.MachineID]++
		}
	}
	return counts, nil
}
