package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Replicas that restart on their own (ADR-0040). An endpoint's replica, the endpoint itself included,
// that fails while it starts or runs starts again after a back-off, as Kubernetes restarts a
// crashing container: 10 seconds, then twice as long each time, up to 5 minutes. One that ran for 10
// minutes before it failed counts from 0 again. After restartsInARow restarts in a row it stays
// failed, because GPUs are shared and a replica that can't run shouldn't keep taking one: its timeline
// says so, and starting it tries again. Each restart is a new attempt, within its limits like a start.
// Notebooks and VMs aren't restarted on their own: what's in memory is their user's to decide about.
const (
	restartFirst   = 10 * time.Second
	restartLongest = 5 * time.Minute
	restartReset   = 10 * time.Minute
	restartsInARow = 5
	// restartsInPlace is how many of those prefer the machine that has the replica's download (ADR-0049).
	restartsInPlace = 3
)

// restartDelay is how long a replica waits before its nth restart in a row, from 1.
func restartDelay(n int) time.Duration {
	d := restartFirst
	for i := 1; i < n && d < restartLongest; i++ {
		d *= 2
	}
	return min(d, restartLongest)
}

// failAndRestart records that endpoint replica w failed while it started or ran, and in the same
// transaction when it starts again on its own, or that it won't.
func (c *Controller) failAndRestart(ctx context.Context, w domain.Workload, reason string) {
	now := c.now()
	n := w.Restarts
	if w.State == domain.StateRunning && now.Sub(w.UpdatedAt) >= restartReset {
		n = 0 // it ran a while, so this is a new failure, not the last one again
	}
	_ = c.tryTransitionThen(ctx, w, domain.StateFailed, reason, func(q store.Queries, w *domain.Workload) error {
		// The failure's own time (Transition sets UpdatedAt): a note dated now, read before the
		// transaction, would come before the failure in the timeline, which sorts by time.
		at := w.UpdatedAt
		if n >= restartsInARow {
			if err := q.SetRestart(ctx, w.TenantID, w.ID, w.State, n, time.Time{}); err != nil {
				return err
			}
			w.Restarts = n
			return service.Note(ctx, q, *w, fmt.Sprintf(
				"it isn't restarted on its own again: it failed after %d restarts in a row. Start it to try again", n), at)
		}
		d := restartDelay(n + 1)
		if err := q.SetRestart(ctx, w.TenantID, w.ID, w.State, n+1, at.Add(d)); err != nil {
			return err
		}
		w.Restarts, w.RestartAt = n+1, at.Add(d)
		return service.Note(ctx, q, *w, fmt.Sprintf("restarting on its own in %s (restart %d of %d in a row)", d, n+1, restartsInARow), at)
	})
}

// restart starts again the failed replicas whose restart on their own is due.
func (c *Controller) restart(ctx context.Context) error {
	var due []domain.Workload
	if err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		due, err = q.WorkloadsToRestart(ctx, c.opts.Region, c.now())
		return err
	}); err != nil {
		return wrap("restart", err)
	}
	for _, w := range due {
		c.restartOne(ctx, w)
	}
	return nil
}

// restartOne starts failed replica w again, if it's still to be, while its endpoint isn't stopped, as
// the launch rules allow, and within its limits. Otherwise its timeline says why it wasn't.
func (c *Controller) restartOne(ctx context.Context, w domain.Workload) {
	now := c.now()
	started := false
	err := c.store.InTx(ctx, func(q store.Queries) error {
		w := w // as read, if the transaction is tried again
		started = false
		// Taken only while still scheduled: its user may have stopped it since it was read.
		if err := q.ClaimRestart(ctx, w.TenantID, w.ID); err != nil {
			return err
		}
		w.RestartAt = time.Time{}
		if w.IsReplica() {
			e, err := q.GetWorkloadHistory(ctx, w.TenantID, w.ReplicaOf)
			if err != nil {
				return err
			}
			switch e.State {
			case domain.StateStopping, domain.StateStopped, domain.StateDeleting, domain.StateDeleted:
				return service.Note(ctx, q, w, "it isn't restarted on its own: its endpoint is "+string(e.State), now)
			}
		}
		// The launch rules again, as a start checks them: the catalog or its team's tier may have changed.
		t, err := q.TenantByID(ctx, w.TenantID)
		if err != nil {
			return err
		}
		gpu, img, _, err := c.catalogEntries(w)
		if err == nil {
			_, err = catalog.CheckLaunch(t.Tier, gpu, img, w.Kind, w.Region)
		}
		if err != nil {
			return service.Note(ctx, q, w, service.CleanReason("it isn't restarted on its own: "+userMessage(err)), now)
		}
		err = service.CheckQuota(ctx, q, w, w.GPUClass)
		if code, _ := domain.CodeOf(err); code == domain.CodeQuotaExceeded {
			return service.Note(ctx, q, w, service.CleanReason("it isn't restarted on its own: "+userMessage(err)+". Start it when its limits allow"), now)
		}
		if err != nil {
			return err
		}
		started = true
		return service.Transition(ctx, q, &w, domain.StatePending,
			fmt.Sprintf("restarting on its own after it failed (restart %d of %d in a row)", w.Restarts, restartsInARow), now)
	})
	switch code, _ := domain.CodeOf(err); {
	case err == nil:
		c.log.Info("failed replica restarted on its own", "workload", w.ID, "tenant", w.TenantID, "restart", w.Restarts, "started", started)
	case code == domain.CodeConflict: // called off or changed meanwhile; the next pass sees it as it is
		c.log.Debug("restart on its own skipped", "workload", w.ID, "err", service.RedactSecrets(err.Error()))
	default:
		c.logError("couldn't restart it on its own; retrying", w, err)
	}
}
