package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// Moving back from a fallback (ADR-0039). Once the class a workload asked for has room again, after
// every waiting workload has had its turn, an endpoint is moved back to it the way a rolling update
// replaces pods, never leaving it with nothing running:
//
//   - another of its replicas on a fallback gets a replica on the class asked for to take its place,
//     and is removed once that one runs;
//   - the endpoint itself, while another of its replicas serves on the class asked for, stops and
//     starts again there;
//   - the endpoint alone gets a replica there to serve meanwhile, when there's room for both, then
//     moves as above, and that replica is removed once the endpoint runs there.
//
// One move at a time per endpoint. Anything that would mean a pause (an endpoint with room for only
// itself) or losing what's in memory (a notebook or VM) isn't moved on its own: its timeline says the
// class has room, and its user moves it back (service.MoveBack).

// movePause is how long an endpoint's moves wait after a replica taking another's place failed, so a
// class that can't run it isn't tried over and over.
const movePause = 10 * time.Minute

// movesNote is what was noted on a workload about moving it back, and during which attempt.
type movesNote struct {
	attempt int64
	reason  string
}

// mayMoveBack reports whether w runs on a fallback and isn't moving already.
func mayMoveBack(w domain.Workload) bool {
	return w.State == domain.StateRunning && w.OnFallback() && !w.Restarting
}

// settleMoves finishes moves under way. A replica taking another replica's place that runs has that
// one removed. One serving while its endpoint moves is removed when the endpoint runs again (ready),
// or stops; if the endpoint failed and won't restart on its own, it goes on serving, counted among its
// replicas. A move whose replica was removed some other way, such as by scaling, is over.
func (c *Controller) settleMoves(ctx context.Context, ws []domain.Workload) {
	for _, r := range ws {
		if !r.TakingPlace() || r.State == domain.StateStopping || r.State == domain.StateDeleting {
			continue
		}
		var t domain.Workload
		if err := c.store.InTx(ctx, func(q store.Queries) error {
			var err error
			t, err = q.GetWorkloadHistory(ctx, r.TenantID, r.Replaces)
			return err
		}); err != nil {
			c.logError("moving back: couldn't read the workload a replica takes the place of", r, err)
			continue
		}
		switch {
		case t.ID == r.ReplicaOf:
			switch {
			case t.Restarting: // it's moving; ready settles this once it runs
			case t.State == domain.StateRunning && t.PlacedClass == t.GPUClass:
				c.transition(ctx, r, domain.StateDeleting, servedMeanwhile(t.GPUClass))
			case t.State == domain.StateFailed && !t.RestartAt.IsZero(): // it restarts on its own (ADR-0040); this serves meanwhile
			case t.State == domain.StateFailed:
				c.moveOver(ctx, r, "counted among its endpoint's replicas now: the endpoint failed while moving back, so this replica goes on serving")
			case t.State == domain.StateStopping || t.State == domain.StateStopped:
				c.transition(ctx, r, domain.StateDeleting, "removed: the endpoint stopped, which ends its move back")
			}
		case t.State == domain.StateDeleting || t.State == domain.StateDeleted:
			c.moveOver(ctx, r, fmt.Sprintf("counted among its endpoint's replicas now: replica %d, whose place it was taking, was removed", t.Replica))
		case r.State == domain.StateRunning:
			why := fmt.Sprintf("removed: replica %d took its place on %s", r.Replica, r.PlacedClass)
			if t.OnFallback() {
				why += ", moving it back from its fallback, " + t.PlacedClass
			}
			// Logged, and noted if it's more than a concurrent change; the next pass tries again.
			_ = c.tryTransition(ctx, t, domain.StateDeleting, why, func(q store.Queries, _ *domain.Workload) error {
				return q.ClearReplaces(ctx, r.TenantID, r.ID)
			})
		}
	}
}

// moveOver marks r's move done, saying why in its timeline.
func (c *Controller) moveOver(ctx context.Context, r domain.Workload, reason string) {
	if err := c.store.InTx(ctx, func(q store.Queries) error {
		if err := q.ClearReplaces(ctx, r.TenantID, r.ID); err != nil {
			return err
		}
		return service.Note(ctx, q, r, service.CleanReason(reason), c.now())
	}); err != nil {
		c.logError("moving back: couldn't mark a move done", r, err)
	}
}

// moveBack starts moving workloads on a fallback back to the class they asked for, with the room
// left in free once every waiting workload has had its turn.
func (c *Controller) moveBack(ctx context.Context, free *pool, holding []domain.Workload) {
	seen, endpoints := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, w := range holding {
		if !mayMoveBack(w) {
			continue
		}
		seen[w.ID] = true
		switch {
		case w.Kind != domain.KindEndpoint:
			c.offerMoveBack(ctx, free, w)
		case !endpoints[w.EndpointID()]:
			endpoints[w.EndpointID()] = true
			c.moveEndpointBack(ctx, free, w)
		}
	}
	for id := range c.noted {
		if !seen[id] {
			delete(c.noted, id)
		}
	}
}

// offerMoveBack says in a notebook's or VM's timeline, once, that the class it asked for has room
// again. Its user moves it back: it would restart, losing what's in memory (ADR-0010).
func (c *Controller) offerMoveBack(ctx context.Context, free *pool, w domain.Workload) {
	g, ok := c.catalog.GPUClass(w.GPUClass)
	if !ok {
		return
	}
	trial := free.clone()
	trial.release(w)
	if _, _, _, ok := trial.choose(w, g); !ok || !c.fitsLimits(ctx, w, w, w.GPUCount) {
		return
	}
	c.noteOnce(ctx, w, fmt.Sprintf("%s has room again: move it back to run there. It isn't moved on its own: it would restart, losing what's in memory", g.ID))
}

// moveEndpointBack moves one of x's endpoint's replicas on a fallback back, if none is moving.
func (c *Controller) moveEndpointBack(ctx context.Context, free *pool, x domain.Workload) {
	var e domain.Workload
	var rs []domain.Workload
	if err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		e, rs, err = q.GetWorkloadAndReplicas(ctx, x.TenantID, x.EndpointID())
		return err
	}); err != nil {
		c.logError("moving back: couldn't read its endpoint's replicas", x, err)
		return
	}
	if until, ok := c.paused[e.ID]; ok {
		if c.now().Before(until) {
			return
		}
		delete(c.paused, e.ID)
	}
	g, ok := c.catalog.GPUClass(e.GPUClass)
	if !ok || e.Restarting {
		return
	}
	// One move at a time. A replica serving while the endpoint moves, once it runs, lets the
	// endpoint go on to restart.
	covering := -1
	for i, r := range rs {
		switch {
		case r.State == domain.StateDeleting:
		case r.TakingPlace() && r.Replaces == e.ID && r.State == domain.StateRunning:
			covering = i
		case r.TakingPlace() || r.Restarting:
			return
		}
	}
	if covering >= 0 {
		if mayMoveBack(e) {
			c.restartEndpoint(ctx, free, g, e, rs[covering])
		}
		return
	}
	// Another replica first, the highest-numbered first; the endpoint itself last.
	for _, r := range slices.Backward(rs) {
		if mayMoveBack(r) {
			c.replaceReplica(ctx, free, g, e, rs, r)
			return
		}
	}
	if !mayMoveBack(e) {
		return
	}
	if i := slices.IndexFunc(rs, func(r domain.Workload) bool {
		return r.State == domain.StateRunning && r.PlacedClass == r.GPUClass
	}); i >= 0 {
		c.restartEndpoint(ctx, free, g, e, rs[i])
		return
	}
	c.coverEndpoint(ctx, free, g, e, rs)
}

// replaceReplica adds a replica on the class e asked for to take x's place.
func (c *Controller) replaceReplica(ctx context.Context, free *pool, g catalog.GPUClass, e domain.Workload, rs []domain.Workload, x domain.Workload) {
	n := service.FreeReplicaNumber(rs)
	r := service.NewReplacement(e, n, x.ID, c.now().UTC())
	pl, _, _, ok := free.choose(r, g)
	switch {
	case !ok:
		return
	case n == 0:
		c.noteOnce(ctx, x, fmt.Sprintf("%s has room again, but this replica can't move back: its endpoint has %d replicas, the most, so none is free to take its place",
			g.ID, domain.MaxReplicas))
		return
	case !c.fitsLimits(ctx, x, e, e.GPUCount):
		return
	}
	c.addReplacement(ctx, free, g, x, r, pl,
		fmt.Sprintf("added as replica %d, to take the place of replica %d, which runs on its fallback, %s: %s has room again", n, x.Replica, x.PlacedClass, g.ID),
		fmt.Sprintf("moving it back to %s, which has room again: replica %d is starting there, and this one is removed once it runs", g.ID, n))
}

// restartEndpoint stops endpoint e on its fallback to start it again on the class it asked for,
// while serving, one of its replicas on that class, takes its requests.
func (c *Controller) restartEndpoint(ctx context.Context, free *pool, g catalog.GPUClass, e, serving domain.Workload) {
	trial := free.clone()
	trial.release(e)
	pl, _, _, ok := trial.choose(e, g)
	if !ok || !c.fitsLimits(ctx, e, e, e.GPUCount) {
		return
	}
	reason := fmt.Sprintf("moving it back to %s, which has room again: it stops on %s, then starts again on %s, while replica %d serves",
		g.ID, e.PlacedClass, g.ID, serving.Replica)
	if err := c.tryTransition(ctx, e, domain.StateStopping, reason, func(q store.Queries, w *domain.Workload) error {
		w.Restarting = true
		return q.SetRestarting(ctx, w.TenantID, w.ID, w.State, true)
	}); err != nil {
		return
	}
	free.take(pl, e) // its room there, kept from other moves this pass
}

// coverEndpoint moves endpoint e back when nothing else of it runs: a replica on the class it asked
// for serves first, and that takes room for two there. With room for e alone, moving it would mean a
// pause, so its user is told instead.
func (c *Controller) coverEndpoint(ctx context.Context, free *pool, g catalog.GPUClass, e domain.Workload, rs []domain.Workload) {
	alone := free.clone()
	alone.release(e)
	if _, _, _, ok := alone.choose(e, g); !ok {
		return
	}
	n := service.FreeReplicaNumber(rs)
	r := service.NewReplacement(e, n, e.ID, c.now().UTC())
	both := free.clone()
	pl, _, _, ok := both.choose(r, g)
	if ok {
		both.take(pl, r)
		both.release(e)
		_, _, _, ok = both.choose(e, g)
	}
	manual := fmt.Sprintf("Move it back to restart it on %s now; it's unavailable while it starts", g.ID)
	switch {
	case n == 0:
		c.noteOnce(ctx, e, fmt.Sprintf("%s has room again, but the endpoint can't move back on its own without a pause: it has %d replicas, the most, so none is free to serve while it moves. %s",
			g.ID, domain.MaxReplicas, manual))
		return
	case !ok:
		// Only trusted tenants hear how much room there is, as in waitingReason.
		why := "no other replica of it serves while it moves"
		if c.trusted(ctx, e) {
			why = "with no other replica to serve while it moves, that takes room for two there"
		}
		c.noteOnce(ctx, e, fmt.Sprintf("%s has room again, but the endpoint can't move back on its own without a pause: %s. %s", g.ID, why, manual))
		return
	case !c.fitsLimits(ctx, e, e, 2*e.GPUCount):
		return
	}
	c.addReplacement(ctx, free, g, e, r, pl,
		fmt.Sprintf("added as replica %d, to serve on %s while the endpoint moves back there from its fallback, %s; removed once the endpoint runs there", n, g.ID, e.PlacedClass),
		fmt.Sprintf("moving it back to %s, which has room again: replica %d is starting there to serve meanwhile; then it stops on %s and starts again on %s",
			g.ID, n, e.PlacedClass, g.ID))
}

// addReplacement creates replica r, taking target's place, and places it, in one transaction, with a
// note in target's timeline; then runs it.
func (c *Controller) addReplacement(ctx context.Context, free *pool, g catalog.GPUClass, target, r domain.Workload, pl placement, created, targetNote string) {
	img, _ := c.catalog.Image(r.ImageID)
	runtime, ok := img.LaunchRuntime(g.Accelerator, pl.driver)
	if !ok {
		return // choose found a driver that runs it
	}
	now := c.now()
	placed, err := c.place(ctx, r, pl, runtime.Server, "", func(q store.Queries) error {
		// It's new, so it isn't counted yet; checked under the team's quota lock (ADR-0030).
		if err := service.CheckQuota(ctx, q, r, r.GPUClass); err != nil {
			return err
		}
		if err := service.CreateReplica(ctx, q, r, service.CleanReason(created), now); err != nil {
			return err
		}
		return service.Note(ctx, q, target, service.CleanReason(targetNote), now)
	})
	if code, _ := domain.CodeOf(err); code == domain.CodeQuotaExceeded {
		c.noteOnce(ctx, target, overLimitMoving(g.ID))
		return
	}
	if err != nil {
		return // logged; the next pass sees what happened
	}
	free.take(pl, placed)
	if err := c.run(ctx, placed); err != nil {
		c.retryLater(ctx, placed, "start it on the runtime", err)
	}
}

// fitsLimits reports whether gpus more GPUs of e's class fit its team's and its creator's limits.
// If they don't, w's timeline says so, once.
func (c *Controller) fitsLimits(ctx context.Context, w, e domain.Workload, gpus int) bool {
	probe := e
	probe.GPUCount = gpus
	err := c.checkQuota(ctx, probe, e.GPUClass)
	switch code, _ := domain.CodeOf(err); {
	case err == nil:
		return true
	case code == domain.CodeQuotaExceeded:
		c.noteOnce(ctx, w, overLimitMoving(e.GPUClass))
	default:
		c.logError("moving back: quota check failed", w, err)
	}
	return false
}

// overLimitMoving says moving back would pass a limit, without the counts behind it, as overLimit.
func overLimitMoving(class string) string {
	return fmt.Sprintf("%s has room again, but moving it back would take the team or its creator past their %s limit", class, class)
}

// noteOnce notes reason in w's timeline unless it was the last thing noted about moving w back during
// this attempt, so a class with room is mentioned once, not once a pass.
func (c *Controller) noteOnce(ctx context.Context, w domain.Workload, reason string) {
	n := movesNote{attempt: w.Attempt, reason: service.CleanReason(reason)}
	if c.noted[w.ID] == n {
		return
	}
	if !c.note(ctx, w, reason) {
		return
	}
	if c.noted == nil {
		c.noted = map[uuid.UUID]movesNote{}
	}
	c.noted[w.ID] = n
}

// replacementFailed removes replica r, which failed while taking another's place: that one still
// runs where it was. Its endpoint's moves pause, so a class that can't run it isn't tried over and
// over.
func (c *Controller) replacementFailed(ctx context.Context, r domain.Workload) {
	c.pause(r.ReplicaOf)
	c.transition(ctx, r, domain.StateDeleting, fmt.Sprintf(
		"removed: it failed while taking another's place on %s, which stays as it was; moving back is tried again in %s", r.GPUClass, movePause))
}

// pause stops endpoint id's moves for movePause.
func (c *Controller) pause(id uuid.UUID) {
	if c.paused == nil {
		c.paused = map[uuid.UUID]time.Time{}
	}
	c.paused[id] = c.now().Add(movePause)
}

// servedMeanwhile is why a replica that served while its endpoint moved back is removed.
func servedMeanwhile(class string) string {
	return fmt.Sprintf("removed: the endpoint runs on %s again, so the replica that served while it moved back isn't needed", class)
}

// ready records that provisioning workload w runs. One moving back by starting again has arrived: in
// the same transaction, a replica that served while the endpoint moved is removed, its work done if
// the endpoint runs on the class it asked for. If it landed on a fallback again, the move is over for
// now, and its endpoint's moves pause, so it isn't restarted over and over.
func (c *Controller) ready(ctx context.Context, w domain.Workload) bool {
	if !w.Restarting {
		return c.transition(ctx, w, domain.StateRunning, "ready")
	}
	landed := !w.OnFallback()
	err := c.tryTransition(ctx, w, domain.StateRunning, "ready", func(q store.Queries, e *domain.Workload) error {
		if e.Kind != domain.KindEndpoint || e.ReplicaOf != uuid.Nil {
			return nil
		}
		_, rs, err := q.GetWorkloadAndReplicas(ctx, e.TenantID, e.ID)
		if err != nil {
			return err
		}
		why := servedMeanwhile(e.GPUClass)
		if !landed {
			why = fmt.Sprintf("removed: the endpoint started again on its fallback, %s, so its move back is over for now; it's tried again in %s",
				e.PlacedClass, movePause)
		}
		for _, r := range rs {
			if r.Replaces == e.ID && r.State != domain.StateDeleting && r.State != domain.StateDeleted {
				if err := service.Transition(ctx, q, &r, domain.StateDeleting, service.CleanReason(why), c.now()); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return false
	}
	if !landed && w.Kind == domain.KindEndpoint {
		c.pause(w.EndpointID())
	}
	return true
}

// stopped records that stopping workload w has stopped. One stopping only to move back starts again
// at once, in the same transaction, if its limits allow; it's placed on the class it asked for if that
// has room, and its fallbacks apply as before. It's moving back until it runs again (ready).
func (c *Controller) stopped(ctx context.Context, w domain.Workload, reason string) {
	if !w.Restarting {
		c.transition(ctx, w, domain.StateStopped, reason)
		return
	}
	now := c.now()
	started := false
	err := c.store.InTx(ctx, func(q store.Queries) error {
		w := w // as read, if the transaction is tried again
		started = false
		if err := service.Transition(ctx, q, &w, domain.StateStopped, service.CleanReason(reason), now); err != nil {
			return err
		}
		// Read again now that the row is this transaction's: its user may have stopped it since park
		// read it, calling the move off. A stop that comes later finds it moved on, a conflict.
		current, err := q.GetWorkloadHistory(ctx, w.TenantID, w.ID)
		if err != nil {
			return err
		}
		if !current.Restarting {
			return nil
		}
		err = service.CheckQuota(ctx, q, w, w.GPUClass)
		if code, _ := domain.CodeOf(err); code == domain.CodeQuotaExceeded {
			if err := q.SetRestarting(ctx, w.TenantID, w.ID, w.State, false); err != nil {
				return err
			}
			return service.Note(ctx, q, w, service.CleanReason("it won't start again to move back: "+userMessage(err)+". Start it when its limits allow"), now)
		}
		if err != nil {
			return err
		}
		started = true
		return service.Transition(ctx, q, &w, domain.StatePending, "starting again, to run on "+w.GPUClass, now)
	})
	if err != nil {
		c.logError("couldn't stop it and start it again to move it back; retrying", w, err)
		return
	}
	c.log.Info("workload stopped to move back", "workload", w.ID, "tenant", w.TenantID, "started_again", started)
}
