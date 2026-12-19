package service

import (
	"context"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Transition is the only way a workload changes state (AGENTS.md rule 7). It validates
// the step, compare-and-swaps the row, and appends the event usage accounting depends on.
// The reason is shown to the workload's owner, so it's cleaned first (CleanReason).
// On success w reflects the new state.
func Transition(ctx context.Context, q store.Queries, w *domain.Workload, to domain.State, reason string, at time.Time) error {
	if !domain.CanTransition(w.State, to) {
		return domain.Errorf(domain.CodeInvalidTransition, "cannot go from %s to %s", w.State, to)
	}
	if err := w.CheckPlaced(to); err != nil {
		return err
	}
	at = at.UTC()
	if err := q.UpdateWorkloadState(ctx, w.ID, w.State, to, at); err != nil {
		return err
	}
	if err := q.AppendEvent(ctx, event(*w, to, reason, at)); err != nil {
		return err
	}
	// Moving back by starting again (ADR-0039) is over once it runs again, fails, or is removed.
	if w.Restarting && (to == domain.StateRunning || to == domain.StateFailed || to == domain.StateDeleting || to == domain.StateDeleted) {
		if err := q.SetRestarting(ctx, w.TenantID, w.ID, to, false); err != nil {
			return err
		}
		w.Restarting = false
	}
	w.State, w.UpdatedAt = to, at
	if to != domain.StateFailed {
		w.RestartAt = time.Time{} // the store cleared it (ADR-0040)
	}
	return nil
}

// Note adds a timeline entry without changing state (From == To), for decisions that aren't a
// state change, such as "still waiting" or "retrying". Usage accounting ignores notes, because
// only changes into or out of a metered state matter to it.
func Note(ctx context.Context, q store.Queries, w domain.Workload, reason string, at time.Time) error {
	return q.AppendEvent(ctx, event(w, w.State, reason, at.UTC()))
}

// event is a timeline entry for w moving to to (or staying, for a note). It records the attempt
// and placement w has, so usage accounting knows what ran in each interval (ADR-0037).
func event(w domain.Workload, to domain.State, reason string, at time.Time) domain.Event {
	return domain.Event{WorkloadID: w.ID, From: w.State, To: to, Reason: CleanReason(reason), At: at,
		Attempt: w.Attempt, PlacedClass: w.PlacedClass, MachineID: w.MachineID}
}
