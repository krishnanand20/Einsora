package service

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/credential"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// AccessTicketTTL is how long a ticket to open a workload lasts: long enough for the browser to
// follow it, too short to be worth stealing.
const AccessTicketTTL = time.Minute

// Opening is how to reach a workload through the access proxy.
type Opening struct {
	Kind    domain.WorkloadKind
	Ticket  string // works once; empty for an endpoint, whose address needs a token on every request
	Expires time.Time
}

// OpenWorkload authorizes access to a running workload through the access proxy. Notebooks and VMs
// (for SSH; ADR-0046) get a one-time ticket; endpoints get none. Only the workload's tenant can (404
// for others). The ticket itself is returned once; only its hash is stored. Who opened it goes in its
// timeline, like who started or stopped it: opening a workload is access to its data.
func (s *Service) OpenWorkload(ctx context.Context, p domain.Principal, id uuid.UUID) (Opening, error) {
	ticket, hash, err := credential.NewToken("tat_")
	if err != nil {
		return Opening{}, err
	}
	now := s.now().UTC()
	open := Opening{Ticket: ticket, Expires: now.Add(AccessTicketTTL)}
	err = s.withTenant(ctx, p, func(q store.Queries, t domain.Tenant) error {
		w, err := q.GetWorkload(ctx, t.ID, id)
		switch {
		case err != nil:
			return err
		case !sees(p, w):
			return hiddenWorkload()
		}
		open.Kind = w.Kind
		if err := managedByEndpoint(w, "open"); err != nil {
			return err
		}
		// An endpoint answers while any of its replicas runs (ADR-0038).
		rs, err := replicasOf(ctx, q, w)
		if err != nil {
			return err
		}
		running, onMachine := false, false
		for _, r := range append(rs, w) {
			if r.State == domain.StateRunning {
				running, onMachine = true, onMachine || r.MachineID != uuid.Nil
			}
		}
		switch {
		case !running:
			return domain.Errorf(domain.CodeConflict, "it isn't running")
		case !onMachine:
			return domain.Errorf(domain.CodeInvalid, "opening workloads that run on Kubernetes isn't available yet")
		}
		if w.Kind == domain.KindEndpoint {
			open.Ticket, open.Expires = "", time.Time{}
			return Note(ctx, q, w, "endpoint API address requested by "+p.Actor(), now)
		}
		if err := q.DeleteExpiredAccessTickets(ctx, now); err != nil {
			return err
		}
		ticket := domain.AccessTicket{Hash: hash, TenantID: t.ID, WorkloadID: id, Subject: p.Actor(), UserID: p.UserID, ExpiresAt: open.Expires}
		if err := q.CreateAccessTicket(ctx, ticket); err != nil {
			return err
		}
		if w.Kind == domain.KindVM {
			return Note(ctx, q, w, "an SSH connection requested by "+p.Actor(), now)
		}
		return Note(ctx, q, w, "opening in the browser requested by "+p.Actor(), now)
	})
	if err != nil {
		return Opening{}, err
	}
	return open, nil
}
