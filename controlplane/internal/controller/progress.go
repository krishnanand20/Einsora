package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Starts that take a while (ADR-0049). Before it's ready, a workload may have to download an image and a
// model, which on a slow line takes hours. It fails once it's stuck: when it hasn't got any further for
// ProvisionTimeout. Its timeline says what it's doing meanwhile.
const (
	// longestStart ends any start, whatever its agent reports: agents aren't trusted to hold a GPU.
	longestStart = 24 * time.Hour
	// stepAfter is how long a step lasts before the timeline mentions it: most are over in a moment, such
	// as checking that an image is already there.
	stepAfter = 10 * time.Second
)

// step is what a starting workload is doing, as its timeline would say it.
type step struct {
	reason string
	since  time.Time
	noted  bool
}

// overdue says why w is given up while it's still starting, or nothing if it may go on. obs is what the
// runtime says of it now: one that's ready got as far as it can, and only couldn't be recorded as running.
func (c *Controller) overdue(w domain.Workload, ref cluster.Ref, obs cluster.Observed) string {
	if w.State != domain.StateProvisioning {
		return ""
	}
	limit, longest := c.opts.ProvisionTimeout, max(longestStart, c.opts.ProvisionTimeout)
	var last time.Time
	if p, ok := c.backend.(cluster.Progress); ok {
		last = p.LastProgress(ref)
	}
	now := c.now()
	if obs == cluster.ObservedReady {
		last = now
	}
	switch {
	case now.Sub(w.UpdatedAt) > longest:
		return fmt.Sprintf("not ready after %s", longest)
	case last.After(w.UpdatedAt) && now.Sub(last) > limit:
		return fmt.Sprintf("it got no further for %s", limit)
	case !last.After(w.UpdatedAt) && now.Sub(w.UpdatedAt) > limit:
		return fmt.Sprintf("not ready after %s", limit)
	}
	return ""
}

// noteStep notes in a starting workload's timeline what it's doing, such as downloading its model, once
// for each step that lasts (rule 14). reason is empty when there's nothing worth saying.
func (c *Controller) noteStep(ctx context.Context, w domain.Workload, reason string) {
	if w.MachineID == uuid.Nil || reason == "" {
		return // agents report this; Kubernetes' reasons aren't a fixed vocabulary
	}
	s := c.steps[w.ID]
	if s.reason != reason {
		s = step{reason: reason, since: c.now()}
	}
	if !s.noted && c.now().Sub(s.since) >= stepAfter {
		said, err := c.saidOfAttempt(ctx, w, reason)
		if err != nil {
			c.logError("couldn't read its timeline", w, err)
			return
		}
		s.noted = said || c.note(ctx, w, reason)
	}
	if c.steps == nil {
		c.steps = map[uuid.UUID]step{}
	}
	c.steps[w.ID] = s
}

// saidOfAttempt reports whether w's timeline says reason already since it was last placed, such as by an
// earlier controller, or before its agent said something else for a while.
func (c *Controller) saidOfAttempt(ctx context.Context, w domain.Workload, reason string) (bool, error) {
	var events []domain.Event
	if err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		events, err = q.Events(ctx, w.ID)
		return err
	}); err != nil {
		return false, err
	}
	reason = service.CleanReason(reason)
	for _, e := range slices.Backward(events) {
		if e.From != e.To {
			return false, nil
		}
		if e.Reason == reason {
			return true, nil
		}
	}
	return false, nil
}
