// Package controller reconciles workload intent in the store with the runtime (Kubernetes or node
// agents, through cluster.Backend). It's the only component with runtime access, and the one place
// that decides where workloads run (placement.go). Each pass is idempotent: runtime calls are
// idempotent, and state changes are compare-and-swap transitions.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/catalog"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/output"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// errNotInCatalog marks a workload whose GPU class or image was removed from the catalog.
// Retrying can't fix it; the message is safe to show the owner.
var errNotInCatalog = errors.New("is no longer offered by this installation")

type Options struct {
	// Region is the one region this controller reconciles (ADR-0009). It never sees, counts, or
	// admits another region's workloads. Empty means local, the region of a Solo install.
	Region domain.Region
	// ProvisionTimeout is how long a start may go without getting any further (cluster.Progress) before it
	// fails; without that, how long it may take. No start takes longer than longestStart.
	ProvisionTimeout time.Duration
	// LeaseTTL is how long the region's lease lasts between renewals; zero means three intervals,
	// at least 30 seconds.
	LeaseTTL time.Duration
	// OutputRetention is how long workloads' output is kept (ADR-0024); zero means 14 days.
	OutputRetention time.Duration
}

// DefaultOutputRetention is how long workloads' output is kept unless EINSORA_OUTPUT_RETENTION
// says otherwise.
const DefaultOutputRetention = 14 * 24 * time.Hour

// expireEvery is how often the leader removes output older than the retention period.
const expireEvery = time.Hour

type Controller struct {
	store   store.Store
	backend cluster.Backend
	catalog *catalog.Catalog
	opts    Options
	log     *slog.Logger
	now     func() time.Time

	holder  string        // this process, in the region's lease
	leading chan struct{} // closed once this controller holds the lease
	lead    sync.Once

	expired time.Time // when output was last expired

	// cutOff is what this controller knows of running workloads' timelines since they last changed
	// state: true when the latest reachability note says it can't be reached (cluster.Reachability).
	// A workload missing from it is looked up in its timeline, once, so a new leader neither repeats
	// a note nor misses saying an outage ended.
	cutOff map[uuid.UUID]bool

	// trouble is what's wrong with running workloads, and what their timelines say of it (noteTrouble).
	// A workload missing from it is looked up in its timeline, once, as for cutOff.
	trouble map[uuid.UUID]trouble

	// steps is the step each starting workload is at, and whether its timeline says so (noteStep).
	steps map[uuid.UUID]step

	// Moving back from a fallback (ADR-0039): noted is what was last noted on each workload that
	// could move back, so it's said once while the same holds; paused is when each endpoint's moves
	// may be tried again, after a replica taking another's place failed.
	noted  map[uuid.UUID]movesNote
	paused map[uuid.UUID]time.Time

	// waits is what each queued workload's timeline says it waits for (unplaced.waitsFor), as this
	// controller last confirmed it, so a change is noted once and the timeline is read only then.
	// A workload missing from it is looked up in its timeline.
	waits map[uuid.UUID]string

	// unknown is why the runtime couldn't say how each workload is (cluster.ObservedUnknown, such as
	// while its machine is offline), as noted in its timeline in the last pass, so it's said once
	// while it lasts, whatever else the timeline says in between (rule 14). Each pass rebuilds it
	// (unknownNow): a workload the runtime could say about again, or that changed state, is noted
	// again the next time it can't. A workload missing from it gets c.note's check of its latest entry.
	unknown, unknownNow map[uuid.UUID]unknownNote
}

// unknownNote is what was noted about a workload in one state while the runtime couldn't say.
type unknownNote struct {
	state  domain.State
	reason string
}

func New(st store.Store, b cluster.Backend, cat *catalog.Catalog, opts Options, log *slog.Logger, now func() time.Time) *Controller {
	if now == nil {
		now = time.Now
	}
	if opts.Region == "" {
		opts.Region = domain.RegionLocal
	}
	if opts.OutputRetention <= 0 {
		opts.OutputRetention = DefaultOutputRetention
	}
	return &Controller{store: st, backend: b, catalog: cat, opts: opts, log: log, now: now,
		holder: uuid.NewString(), leading: make(chan struct{})}
}

// Leading is closed once this controller holds its region's lease and reconciles. Work that must
// happen once per region, such as running this machine's in-process agent, waits for it.
func (c *Controller) Leading() <-chan struct{} { return c.leading }

// errLostLease stops a controller that no longer holds its region's lease.
var errLostLease = errors.New("lost the region's lease (another controller took over, or it couldn't be renewed in time)")

// Run reconciles every interval until ctx is cancelled. Only one controller reconciles a region
// at a time (ADR-0016): another waits as a standby until the lease is free. The leader renews its
// lease in the background, every third of its time to live; if it can't renew before the lease
// would run out, or finds another holding it, it cancels what it's doing and stops with an error,
// so it never reconciles beside the one that took over, and whatever supervises it starts it again
// as a standby. Call Release once everything that depends on leading has stopped.
func (c *Controller) Run(ctx context.Context, interval time.Duration) error {
	ttl := c.leaseTTL(interval)
	renewed, err := c.waitForLease(ctx, ttl, interval)
	if err != nil || ctx.Err() != nil {
		return err
	}
	leading, stepDown := context.WithCancelCause(ctx)
	defer stepDown(nil)
	go c.renew(leading, stepDown, renewed, ttl)
	c.cutOff, c.trouble, c.waits, c.unknown = nil, nil, nil, nil // another leader may have noted what happened since: the timelines say
	c.lead.Do(func() {
		if l, ok := c.backend.(cluster.Leader); ok {
			l.Lead()
		}
		c.log.Info("controller started", "region", c.opts.Region, "interval", interval)
		close(c.leading)
	})
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := c.ReconcileOnce(leading); err != nil && leading.Err() == nil {
			c.log.Error("reconcile pass failed", "err", service.RedactSecrets(err.Error()))
		}
		if c.now().Sub(c.expired) >= expireEvery {
			c.ExpireOutput(leading)
		}
		select {
		case <-leading.Done():
			if cause := context.Cause(leading); errors.Is(cause, errLostLease) {
				return fmt.Errorf("region %s: %w", c.opts.Region, cause)
			}
			return nil
		case <-ticker.C:
		}
	}
}

// ExpireOutput removes the region's workloads' output older than the retention period. Readers
// are told how much went (ADR-0024).
func (c *Controller) ExpireOutput(ctx context.Context) {
	c.expired = c.now()
	removed, err := output.Expire(ctx, c.store, c.opts.Region, c.expired.Add(-c.opts.OutputRetention))
	switch {
	case err != nil && ctx.Err() == nil:
		c.log.Error("couldn't remove expired workload output", "err", service.RedactSecrets(err.Error()))
	case removed > 0:
		c.log.Info("removed workload output older than the retention period", "bytes", removed, "retention", c.opts.OutputRetention)
	}
}

func (c *Controller) leaseTTL(interval time.Duration) time.Duration {
	if c.opts.LeaseTTL > 0 {
		return c.opts.LeaseTTL
	}
	return max(3*interval, 30*time.Second)
}

func (c *Controller) leaseName() string { return "controller:" + string(c.opts.Region) }

// waitForLease stands by until this controller holds the lease, and returns when it took it.
func (c *Controller) waitForLease(ctx context.Context, ttl, interval time.Duration) (time.Time, error) {
	waiting := false
	for {
		at := c.now()
		held, err := c.takeLease(ctx, at, ttl)
		switch {
		case held:
			return at, nil
		case err != nil && ctx.Err() == nil:
			c.log.Error("couldn't take the region's lease; retrying", "region", c.opts.Region, "err", service.RedactSecrets(err.Error()))
		case err == nil && !waiting:
			c.log.Warn("another controller reconciles this region; standing by until its lease is free", "region", c.opts.Region)
			waiting = true
		}
		select {
		case <-ctx.Done():
			return time.Time{}, nil
		case <-time.After(interval):
		}
	}
}

// renew keeps the lease while leading. It steps down when another holds it, or when it hasn't
// renewed for two thirds of the lease's time, before the lease could run out under it.
func (c *Controller) renew(ctx context.Context, stepDown context.CancelCauseFunc, renewed time.Time, ttl time.Duration) {
	ticker := time.NewTicker(ttl / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		at := c.now()
		held, err := c.takeLease(ctx, at, ttl)
		switch {
		case held:
			renewed = at
		case err == nil:
			stepDown(errLostLease)
			return
		case c.now().Sub(renewed) >= ttl*2/3:
			c.log.Error("couldn't renew the region's lease in time", "err", service.RedactSecrets(err.Error()))
			stepDown(errLostLease)
			return
		}
	}
}

// Release gives up the region's lease, so a standby can take over at once. Call it after Run has
// returned and everything that depended on leading (the in-process agent) has stopped.
func (c *Controller) Release(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.store.InTx(ctx, func(q store.Queries) error { return q.ReleaseLease(ctx, c.leaseName(), c.holder) }); err != nil {
		c.log.Warn("couldn't release the region's lease; a standby takes over when it expires", "err", service.RedactSecrets(err.Error()))
	}
}

func (c *Controller) takeLease(ctx context.Context, at time.Time, ttl time.Duration) (bool, error) {
	var held bool
	err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		held, err = q.TakeLease(ctx, c.leaseName(), c.holder, at.UTC(), ttl)
		return err
	})
	return held, err
}

// ReconcileOnce runs one pass. Per-workload failures are logged and retried next pass;
// only failures that stop a whole step are returned.
func (c *Controller) ReconcileOnce(ctx context.Context) error {
	c.unknownNow = map[uuid.UUID]unknownNote{}
	defer func() { c.unknown, c.unknownNow = c.unknownNow, nil }()
	return errors.Join(c.restart(ctx), c.admit(ctx), c.observe(ctx), c.park(ctx), c.remove(ctx))
}

// admit places pending and queued workloads where there's room, then runs them, and then moves
// workloads on a fallback back to the class they asked for with what's left (ADR-0039). Capacity
// comes from the backend; allocation comes from the store, because every workload goes through
// Einsora.
func (c *Controller) admit(ctx context.Context) error {
	var waiting, holding []domain.Workload
	var machines []domain.Machine
	err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		if waiting, err = q.WorkloadsInStates(ctx, c.opts.Region, domain.StatePending, domain.StateQueued); err != nil {
			return err
		}
		holding, err = q.WorkloadsInStates(ctx, c.opts.Region, domain.StatesWhere(domain.State.HoldsCapacity)...)
		return err
	})
	if err != nil {
		return wrap("admit", err)
	}
	// Moves under way finish first; they need no capacity.
	c.settleMoves(ctx, slices.Concat(waiting, holding))
	if len(waiting) == 0 && !slices.ContainsFunc(holding, mayMoveBack) {
		clear(c.noted)
		c.waits = nil
		return nil
	}
	if err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		machines, err = q.MachinesInRegion(ctx, c.opts.Region)
		return err
	}); err != nil {
		return wrap("admit", err)
	}
	capacity, err := c.backend.Capacity(ctx)
	if err != nil {
		for _, w := range waiting {
			c.note(ctx, w, "couldn't check for free GPUs on the runtime; retrying. The operator's log has the details.")
		}
		return wrap("admit: capacity", err)
	}
	if capacity.Settling {
		return nil // machines are still reconnecting: decide nothing on their absence
	}
	free := newPool(c.catalog, capacity, machines, holding)
	// FIFO with backfill: a large request at the head does not block smaller ones behind it.
	// TODO(phase-3): add aging so large requests cannot starve.
	var later []unplaced
	for _, w := range waiting {
		// Checked before capacity: a class that left the catalog has no capacity either, so the
		// workload would otherwise wait forever under a misleading reason. The launch rules are
		// checked again too, in case the catalog or the tenant's tier changed since create.
		runtime, err := c.checkLaunch(ctx, w)
		if errors.Is(err, errRetryLater) {
			continue
		}
		if err != nil {
			c.transition(ctx, w, domain.StateFailed, "can't start: "+userMessage(err))
			continue
		}
		g, _ := c.catalog.GPUClass(w.GPUClass) // checkLaunch found it
		// Placed on the requested class first; fallbacks get what's left, below. ADR-0014's sharing
		// rules will choose here too, in the same place.
		pl, n, why, ok := free.choose(w, g)
		c.log.Debug("admission check", "workload", w.ID, "gpu_class", w.GPUClass, "requested", w.GPUCount,
			"free", n, "placed", ok, "machine", pl.machine, "driver", pl.driver)
		if !ok {
			later = append(later, unplaced{w: w, free: n, why: why, format: runtime.ModelFormat})
			continue
		}
		free.take(pl, w)
		img, _ := c.catalog.Image(w.ImageID)
		runtime, ok = img.LaunchRuntime(g.Accelerator, pl.driver)
		if !ok {
			c.transition(ctx, w, domain.StateFailed, "can't start: "+noRuntimeReason(img, g, pl.driver))
			continue
		}
		placed, err := c.place(ctx, w, pl, runtime.Server, "", nil)
		if err != nil {
			continue // counted anyway; the next pass sees what happened
		}
		if err := c.run(ctx, placed); err != nil {
			c.retryLater(ctx, placed, "start it on the runtime", err)
		}
	}
	// Then fallbacks (ADR-0010, ADR-0037), in the same order, for what didn't fit: after every
	// workload has had its own class, so a fallback never takes room another workload asked for.
	waits := make(map[uuid.UUID]string, len(later))
	for _, u := range later {
		w := u.w
		placed, tried := c.admitFallback(ctx, free, w, u.format)
		if placed {
			continue
		}
		reason := func() string {
			why := u.why
			if why == "" {
				why = c.waitingReason(ctx, w, u.free)
			}
			if len(w.Fallback) > 0 && tried == "" {
				why += fmt.Sprintf("; it accepts %s after waiting %s", strings.Join(w.Fallback, " or "), w.FallbackAfter)
			}
			return why
		}
		// A queued workload's timeline says so when what it waits for changes (rule 14): a machine's
		// driver arrives but there's no room, say, or the machine goes away.
		switch kind := u.waitsFor(); {
		case w.State == domain.StatePending:
			if !c.transition(ctx, w, domain.StateQueued, reason()) {
				continue
			}
			w.State = domain.StateQueued
			waits[w.ID] = kind
		case c.waits[w.ID] == kind || c.noteUnlessSaid(ctx, w, waitingFor, kind, waitKind, reason):
			waits[w.ID] = kind
		}
		if tried != "" {
			said := service.CleanReason(tried)
			c.noteUnlessSaid(ctx, w, fallbacksNotYet, said, service.CleanReason, func() string { return tried })
		}
	}
	c.waits = waits
	// Last, so a move back never takes room a waiting workload asked for (ADR-0010).
	c.moveBack(ctx, free, holding)
	return nil
}

// unplaced is a workload its own class had no room for in this pass, and why.
type unplaced struct {
	w    domain.Workload
	free int    // units free on the machines it could use, for trusted tenants' timelines
	why  string // a fixed reason from choose, or empty for "waiting for capacity"
	// format is the model format its own class's server loads, for an endpoint: a fallback must
	// load the same, since an endpoint has one model.
	format string
}

// waitsFor is what u's workload waits for, without the numbers that change while it does (free
// units come and go): its class's capacity, or choose's fixed reason up to its detail.
func (u unplaced) waitsFor() string {
	if u.why == "" {
		return fmt.Sprintf("waiting for %s capacity", u.w.GPUClass)
	}
	return waitKind(u.why)
}

// The start of every waiting reason, and of the note that no fallback can be used yet: what
// noteUnlessSaid looks for.
const (
	waitingFor      = "waiting for "
	fallbacksNotYet = "none of its fallbacks can be used yet"
)

// waitKind is a waiting reason up to its detail. Every one reads "waiting for <what>", then
// perhaps ": <detail>" and "; it accepts <fallbacks> …".
func waitKind(reason string) string {
	if i := strings.IndexAny(reason, ":;"); i >= 0 {
		return reason[:i]
	}
	return reason
}

// noteUnlessSaid notes reason() on waiting w unless its timeline, since this wait began (when it
// last became pending), already has an entry starting with prefix about the same thing: one whose
// kindOf is kind. Other entries in between don't matter. It reports whether the timeline now says it.
func (c *Controller) noteUnlessSaid(ctx context.Context, w domain.Workload, prefix, kind string, kindOf func(string) string, reason func() string) bool {
	said := false
	err := c.store.InTx(ctx, func(q store.Queries) error {
		events, err := q.Events(ctx, w.ID)
		if err != nil {
			return err
		}
		said = false
		for _, e := range slices.Backward(events) {
			if strings.HasPrefix(e.Reason, prefix) {
				said = kindOf(e.Reason) == kind
				break
			}
			if e.To == domain.StatePending && e.From != domain.StatePending {
				break // where this wait began: what's before it was about another
			}
		}
		return nil
	})
	if err != nil {
		c.log.Warn("couldn't read a waiting workload's timeline", "workload", w.ID, "err", err)
		return false
	}
	return said || c.note(ctx, w, reason())
}

// admitFallback places w on the first of its fallbacks it may launch on, that its team's and its
// creator's limits allow, and that has room, once it has waited FallbackAfter for its own class
// (ADR-0037). It never picks a class the user didn't list (rule 10). If none can be used, tried
// says why for each, from a fixed vocabulary; it's empty if w doesn't use its fallbacks yet.
func (c *Controller) admitFallback(ctx context.Context, free *pool, w domain.Workload, format string) (placed bool, tried string) {
	waited := c.now().Sub(w.UpdatedAt)
	if len(w.Fallback) == 0 || waited < w.FallbackAfter {
		return false, ""
	}
	t, err := c.tenant(ctx, w)
	img, ok := c.catalog.Image(w.ImageID)
	if err != nil || !ok {
		return false, "" // checkLaunch found both this pass; nothing is decided until the next
	}
	var skipped []string
	for _, class := range w.Fallback {
		g, ok := c.catalog.GPUClass(class)
		if !ok {
			skipped = append(skipped, fmt.Sprintf("%s is no longer offered", class))
			continue
		}
		fb, err := catalog.CheckLaunch(t.Tier, g, img, w.Kind, w.Region)
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s can't be used: %s", class, userMessage(err)))
			continue
		}
		// Checked at create too; again here, in case the catalog changed since.
		if w.Kind == domain.KindEndpoint && fb.ModelFormat != format {
			skipped = append(skipped, fmt.Sprintf("%s can't be used: it loads %s models, and this endpoint's are %s", class, fb.ModelFormat, format))
			continue
		}
		// Limits first, then room: limits change only with the team's own use, so the reason
		// doesn't flip with everyone else's.
		if err := c.checkQuota(ctx, w, class); err != nil {
			if code, _ := domain.CodeOf(err); code == domain.CodeQuotaExceeded {
				skipped = append(skipped, overLimit(class))
				continue
			}
			c.logError("admission: quota check failed", w, err)
			return false, ""
		}
		pl, _, _, ok := free.choose(w, g)
		if !ok {
			skipped = append(skipped, fmt.Sprintf("%s has no room", class))
			continue
		}
		runtime, ok := img.LaunchRuntime(g.Accelerator, pl.driver)
		if !ok {
			skipped = append(skipped, fmt.Sprintf("%s can't be used: %s", class, noRuntimeReason(img, g, pl.driver)))
			continue
		}
		why := fmt.Sprintf("; on a fallback it accepted, as %s had no room", w.GPUClass)
		if waited >= time.Second {
			why += " for " + waited.Round(time.Second).String()
		}
		for _, s := range skipped {
			why += "; " + s
		}
		placedW, err := c.place(ctx, w, pl, runtime.Server, why, nil)
		if code, _ := domain.CodeOf(err); code == domain.CodeQuotaExceeded {
			skipped = append(skipped, overLimit(class)) // another launch took it since the check
			continue
		}
		free.take(pl, w) // counted anyway, as for its own class
		if err != nil {
			return true, "" // the next pass sees what happened
		}
		if err := c.run(ctx, placedW); err != nil {
			c.retryLater(ctx, placedW, "start it on the runtime", err)
		}
		return true, ""
	}
	return false, fmt.Sprintf(fallbacksNotYet+": %s; still waiting for %s or one of them",
		strings.Join(skipped, "; "), w.GPUClass)
}

// overLimit says a fallback would go past a limit, without the counts behind it: a member's
// timeline mustn't show how much of the team's quota others use.
func overLimit(class string) string {
	return fmt.Sprintf("%s would take the team or its creator past their %s limit", class, class)
}

// checkQuota checks, in its own transaction, whether w's GPUs fit its team's and its creator's
// limits for class. place checks again in the transaction that places it.
func (c *Controller) checkQuota(ctx context.Context, w domain.Workload, class string) error {
	return c.store.InTx(ctx, func(q store.Queries) error { return service.CheckQuota(ctx, q, w, class) })
}

// observe promotes ready workloads to running and fails broken or stuck ones.
func (c *Controller) observe(ctx context.Context) error {
	ws, err := c.inStates(ctx, domain.StateProvisioning, domain.StateRunning)
	if err != nil {
		return wrap("observe", err)
	}
	running, starting := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	defer func() {
		for id := range c.cutOff {
			if !running[id] { // it changed state, which ends what its notes were about
				delete(c.cutOff, id)
			}
		}
		for id := range c.trouble {
			if !running[id] {
				delete(c.trouble, id)
			}
		}
		for id := range c.steps {
			if !starting[id] {
				delete(c.steps, id)
			}
		}
	}()
	for _, w := range ws {
		running[w.ID], starting[w.ID] = w.State == domain.StateRunning, w.State == domain.StateProvisioning
		ref, err := c.ref(ctx, w)
		var obs cluster.Observed
		var reason string
		if err == nil {
			obs, reason, err = c.backend.Observe(ctx, ref)
		}
		if err != nil {
			// A status that can't be read must not hold GPUs forever: the provisioning timeout
			// still applies.
			if why := c.overdue(w, ref, obs); why != "" {
				c.logError("observe failed", w, err)
				c.fail(ctx, w, why+": couldn't read its status from the runtime")
				continue
			}
			c.retryLater(ctx, w, "read its status from the runtime", err)
			continue
		}
		if w.PlacedClass == "" {
			// Admitted by a version that didn't record placement. Fallbacks didn't exist then, so it
			// runs on the class it requested; record that, so it can be counted and accounted.
			if !c.adoptPlacement(ctx, &w) {
				continue
			}
		}
		switch {
		case obs == cluster.ObservedUnknown:
			// Nothing is decided on it, not even the provisioning timeout: the runtime can't say,
			// such as while its machine reconnects after a restart. A machine that stays away is
			// reported failed by the backend in the end. The owner hears why it's waiting.
			c.noteUnknown(ctx, w, reason)
			continue
		case obs == cluster.ObservedFailed:
			c.fail(ctx, w, "workload failed: "+reason)
			continue
		case w.State == domain.StateRunning && obs == cluster.ObservedAbsent:
			c.fail(ctx, w, "it disappeared from the runtime")
			continue
		case w.State == domain.StateRunning && obs == cluster.ObservedStopped:
			// Shut down from inside, or stopped by the runtime: it isn't running, so it mustn't be
			// accounted as running.
			c.fail(ctx, w, "it stopped by itself")
			continue
		case w.State == domain.StateProvisioning && obs == cluster.ObservedAbsent:
			// Placed, but the runtime doesn't have it: starting it failed, or hasn't reached the
			// runtime yet. Run is idempotent, so ask again.
			if err := c.run(ctx, w); err != nil {
				c.retryLater(ctx, w, "start it on the runtime", err)
			}
		case w.State == domain.StateProvisioning && obs == cluster.ObservedReady:
			if c.ready(ctx, w) {
				continue
			}
		case w.State == domain.StateRunning && obs == cluster.ObservedReady:
			c.noteTrouble(ctx, w, "")
			c.noteReachability(ctx, w, ref)
			continue
		case w.State == domain.StateRunning && obs == cluster.ObservedProgressing:
			if reason != "" { // otherwise the machine hasn't said yet, or it's as good as running
				c.noteTrouble(ctx, w, reason)
			}
			continue
		case w.State == domain.StateProvisioning && obs == cluster.ObservedProgressing:
			c.noteStep(ctx, w, reason)
		}
		// Still provisioning, including when the move to running didn't happen: a workload must
		// never hold GPUs forever.
		if why := c.overdue(w, ref, obs); why != "" {
			if reason != "" {
				why += ": " + reason
			}
			c.fail(ctx, w, why)
		}
	}
	return nil
}

// adoptPlacement records the requested class as the placement of a workload that holds capacity
// without one, and says so in its timeline.
func (c *Controller) adoptPlacement(ctx context.Context, w *domain.Workload) bool {
	err := c.store.InTx(ctx, func(q store.Queries) error {
		return q.SetPlacement(ctx, w.ID, w.GPUClass, w.MachineID, w.Driver)
	})
	if err != nil {
		c.logError("adopt placement failed", *w, err)
		return false
	}
	w.PlacedClass = w.GPUClass
	c.note(ctx, *w, fmt.Sprintf("placed on %s: it was admitted before placements were recorded", w.GPUClass))
	return true
}

// park frees the GPUs of stopping workloads while keeping their disks.
func (c *Controller) park(ctx context.Context) error {
	ws, err := c.inStates(ctx, domain.StateStopping)
	if err != nil {
		return wrap("park", err)
	}
	for _, w := range ws {
		if err := c.release(ctx, w); err != nil {
			c.retryLater(ctx, w, "stop it on the runtime", err)
			continue
		}
		ref, err := c.ref(ctx, w)
		var obs cluster.Observed
		var reason string
		if err == nil {
			obs, reason, err = c.backend.Observe(ctx, ref)
		}
		if err != nil {
			c.retryLater(ctx, w, "read its status from the runtime", err)
			continue
		}
		switch obs {
		case cluster.ObservedStopped, cluster.ObservedAbsent:
			c.stopped(ctx, w, "stopped")
		case cluster.ObservedFailed:
			// It isn't running either way, such as when its machine has been offline too long; it's
			// parked when the machine returns.
			c.stopped(ctx, w, "stopped: "+reason)
		case cluster.ObservedUnknown:
			c.noteUnknown(ctx, w, reason)
		case cluster.ObservedProgressing:
			c.noteAgentProblem(ctx, w, reason)
		}
	}
	return nil
}

// remove deletes cluster objects (including volumes) for deleting workloads.
func (c *Controller) remove(ctx context.Context) error {
	ws, err := c.inStates(ctx, domain.StateDeleting)
	if err != nil {
		return wrap("remove", err)
	}
	for _, w := range ws {
		ref, err := c.ref(ctx, w)
		if err == nil {
			err = c.backend.Delete(ctx, ref)
		}
		if err != nil {
			c.retryLater(ctx, w, "delete it from the runtime", err)
			continue
		}
		obs, reason, err := c.backend.Observe(ctx, ref)
		if err != nil {
			c.retryLater(ctx, w, "read its status from the runtime", err)
			continue
		}
		switch obs {
		case cluster.ObservedAbsent:
			c.transition(ctx, w, domain.StateDeleted, "deleted")
		case cluster.ObservedUnknown:
			c.noteUnknown(ctx, w, reason)
		case cluster.ObservedProgressing:
			c.noteAgentProblem(ctx, w, reason)
		}
	}
	return nil
}

// noteIf notes reason unless there's nothing to say.
func (c *Controller) noteIf(ctx context.Context, w domain.Workload, reason string) {
	if reason != "" {
		c.note(ctx, w, reason)
	}
}

// noteUnknown notes why the runtime can't say how w is, once while that lasts in w's state (see
// Controller.unknown).
func (c *Controller) noteUnknown(ctx context.Context, w domain.Workload, reason string) {
	if reason == "" {
		return
	}
	if c.unknownNow == nil { // outside ReconcileOnce
		c.unknownNow = map[uuid.UUID]unknownNote{}
	}
	n := unknownNote{w.State, service.CleanReason(reason)}
	if c.unknown[w.ID] == n || c.note(ctx, w, reason) {
		c.unknownNow[w.ID] = n
	}
}

// noteAgentProblem notes why a stop or delete on a node agent hasn't finished, such as a driver
// that couldn't stop or remove it (rule 14). Kubernetes' progress while stopping ("stopping the
// VM") is routine, so it isn't noted.
func (c *Controller) noteAgentProblem(ctx context.Context, w domain.Workload, reason string) {
	if w.MachineID != uuid.Nil {
		c.noteIf(ctx, w, reason)
	}
}

// noteReachability notes when a running workload is cut off from the access proxy, such as by its
// machine's relay dropping, and when it can be reached again: once each per outage, whatever else its
// timeline says in between (rule 14). A backend that can't cut workloads off says nothing.
func (c *Controller) noteReachability(ctx context.Context, w domain.Workload, ref cluster.Ref) {
	r, ok := c.backend.(cluster.Reachability)
	if !ok {
		return
	}
	reachable, tracked := r.Reachable(ref)
	if !tracked {
		return
	}
	cut, known := c.cutOff[w.ID]
	if !known {
		var err error
		if cut, err = c.cutOffInTimeline(ctx, w); err != nil {
			c.logError("couldn't read its timeline", w, err)
			return
		}
	}
	switch {
	case !reachable && !cut:
		if !c.note(ctx, w, cluster.ReasonUnreachable) {
			return
		}
	case reachable && cut:
		if !c.note(ctx, w, cluster.ReasonReachable) {
			return
		}
	}
	if c.cutOff == nil {
		c.cutOff = map[uuid.UUID]bool{}
	}
	c.cutOff[w.ID] = !reachable
}

// cutOffInTimeline reports whether w's latest reachability note, since it last changed state, says
// it can't be reached.
func (c *Controller) cutOffInTimeline(ctx context.Context, w domain.Workload) (bool, error) {
	var events []domain.Event
	if err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		events, err = q.Events(ctx, w.ID)
		return err
	}); err != nil {
		return false, err
	}
	for _, e := range slices.Backward(events) {
		switch {
		case e.From != e.To:
			return false, nil
		case e.Reason == cluster.ReasonUnreachable:
			return true, nil
		case e.Reason == cluster.ReasonReachable:
			return false, nil
		}
	}
	return false, nil
}

// run asks the runtime to run a placed workload.
func (c *Controller) run(ctx context.Context, w domain.Workload) error {
	spec, err := c.spec(ctx, w)
	if err != nil {
		return err
	}
	return c.backend.Run(ctx, spec)
}

// release parks a workload's GPUs: VMs halt and notebooks scale to zero (disks kept);
// endpoints are deleted because they have nothing worth keeping.
func (c *Controller) release(ctx context.Context, w domain.Workload) error {
	if w.Kind == domain.KindEndpoint {
		ref, err := c.ref(ctx, w)
		if err != nil {
			return err
		}
		return c.backend.Delete(ctx, ref)
	}
	spec, err := c.spec(ctx, w)
	if err != nil {
		return err
	}
	return c.backend.Park(ctx, spec)
}

// fail releases GPUs before marking the workload failed, so failed workloads never
// hold capacity the scheduler believes is free.
func (c *Controller) fail(ctx context.Context, w domain.Workload, reason string) {
	if err := c.release(ctx, w); err != nil {
		// The failure's reason is recorded with the Failed transition. Leaving it out of the note
		// keeps one note per problem, even when the runtime's status keeps changing.
		c.retryLater(ctx, w, "release its GPUs on the runtime after it failed", err)
		return
	}
	switch {
	case w.TakingPlace():
		if c.transition(ctx, w, domain.StateFailed, reason) {
			w.State = domain.StateFailed
			c.replacementFailed(ctx, w)
		}
	case w.Kind == domain.KindEndpoint:
		c.failAndRestart(ctx, w, reason) // ADR-0040
	default:
		c.transition(ctx, w, domain.StateFailed, reason)
	}
}

// waitingReason says why a workload waits for capacity. Only trusted tenants (a machine's owner
// and their team) see how many GPUs are free. For invited and community users that number would
// show when other people use the machines (docs/architecture/tenancy-and-isolation.md).
func (c *Controller) waitingReason(ctx context.Context, w domain.Workload, free int) string {
	units := "GPU(s)"
	if g, ok := c.catalog.GPUClass(w.GPUClass); ok && g.Accelerator == domain.AcceleratorCPU {
		units = "unit(s)"
	}
	if c.trusted(ctx, w) {
		return fmt.Sprintf("waiting for %s capacity: requested %d %s, %d free", w.GPUClass, w.GPUCount, units, free)
	}
	return fmt.Sprintf("waiting for %s capacity: requested %d %s, not enough free right now", w.GPUClass, w.GPUCount, units)
}

// retryLater handles a runtime action that failed and will be retried next pass. The operator's
// log gets the error; the owner's timeline gets a note saying so, never the raw error, which can
// name internal objects or echo inputs.
func (c *Controller) retryLater(ctx context.Context, w domain.Workload, action string, err error) {
	c.logError("couldn't "+action, w, err)
	if errors.Is(err, errNotInCatalog) {
		c.note(ctx, w, fmt.Sprintf("couldn't %s: %v. Retrying won't help until the operator restores it.", action, err))
		return
	}
	c.note(ctx, w, fmt.Sprintf("couldn't %s; retrying. The operator's log has the details under this workload's ID.", action))
}

// note adds a timeline entry without a state change, unless the workload has moved on or its
// latest entry already says the same, so a retry loop adds one entry rather than one per pass. It
// reports whether the timeline now ends with it.
func (c *Controller) note(ctx context.Context, w domain.Workload, reason string) bool {
	reason = service.CleanReason(reason)
	noted := false
	err := c.store.InTx(ctx, func(q store.Queries) error {
		noted = false // in case the transaction is tried again
		current, err := q.GetWorkloadHistory(ctx, w.TenantID, w.ID)
		if err != nil || current.State != w.State {
			return err
		}
		noted = true
		events, err := q.Events(ctx, w.ID)
		if err != nil {
			return err
		}
		if n := len(events); n > 0 && events[n-1].Reason == reason {
			return nil
		}
		return service.Note(ctx, q, w, reason, c.now())
	})
	if err != nil {
		c.log.Warn("note skipped", "workload", w.ID, "err", err)
		return false
	}
	return noted
}

// logError writes a failure to the operator's log. Runtime errors can echo inputs such as a model
// URI, so credentials are redacted first.
func (c *Controller) logError(msg string, w domain.Workload, err error) {
	c.log.Error(msg, "workload", w.ID, "tenant", w.TenantID, "err", service.RedactSecrets(err.Error()))
}

// place records where the workload was placed and moves it to provisioning, in one transaction,
// so a workload is never provisioning without a placement. The reason says the machine and driver
// on agents, and the model server for endpoints, so where and how it runs is never silent (rule 10).
// It returns the workload as placed.
// first, if any, runs at the start of the same transaction: a replica taking another's place is
// created there (ADR-0039).
func (c *Controller) place(ctx context.Context, w domain.Workload, pl placement, server, fallback string,
	first func(store.Queries) error,
) (domain.Workload, error) {
	reason := fmt.Sprintf("admitted: %d × %s", w.GPUCount, pl.class)
	if pl.machineID != uuid.Nil {
		reason += fmt.Sprintf(" on %s with %s", pl.machine, pl.driver)
	}
	if server != "" {
		reason += ", served by " + server
	}
	if w.KeepsDownload() && pl.machineID == w.MachineID {
		reason += "; it ran there before, so it goes on with what it downloaded" // ADR-0049
	}
	reason += fallback
	if g, ok := c.catalog.GPUClass(pl.class); ok && pl.driver == domain.DriverMacOSNative && g.Accelerator == domain.AcceleratorCPU {
		reason += "; Metal remains accessible to native code, so the Apple GPU is reserved exclusively"
	}
	err := c.tryTransition(ctx, w, domain.StateProvisioning, reason,
		func(q store.Queries, w *domain.Workload) error {
			if first != nil {
				if err := first(q); err != nil {
					return err
				}
			}
			if pl.class != w.GPUClass {
				// A fallback: its limits, checked under the team's quota lock (ADR-0037).
				if err := service.CheckQuota(ctx, q, *w, pl.class); err != nil {
					return err
				}
			}
			if err := q.SetPlacement(ctx, w.ID, pl.class, pl.machineID, pl.driver); err != nil {
				return err
			}
			// As the store now has it, so the provisioning event records this attempt's placement.
			w.PlacedClass, w.MachineID, w.Driver = pl.class, pl.machineID, pl.driver
			w.Attempt++
			return nil
		})
	w.PlacedClass, w.MachineID, w.Driver, w.State = pl.class, pl.machineID, pl.driver, domain.StateProvisioning
	w.Attempt++
	return w, err
}

func (c *Controller) transition(ctx context.Context, w domain.Workload, to domain.State, reason string) bool {
	return c.tryTransition(ctx, w, to, reason, nil) == nil
}

// tryTransition runs before (if any) and the transition in one transaction, and says why it didn't
// happen. A quota error from before is the caller's to explain.
func (c *Controller) tryTransition(ctx context.Context, w domain.Workload, to domain.State, reason string,
	before func(store.Queries, *domain.Workload) error,
) error {
	return c.transitionWith(ctx, w, to, reason, before, nil)
}

// tryTransitionThen runs the transition, then after, in one transaction, as tryTransition does.
func (c *Controller) tryTransitionThen(ctx context.Context, w domain.Workload, to domain.State, reason string,
	after func(store.Queries, *domain.Workload) error,
) error {
	return c.transitionWith(ctx, w, to, reason, nil, after)
}

func (c *Controller) transitionWith(ctx context.Context, w domain.Workload, to domain.State, reason string,
	before, after func(store.Queries, *domain.Workload) error,
) error {
	reason = service.CleanReason(reason)
	from := w.State
	err := c.store.InTx(ctx, func(q store.Queries) error {
		w := w // as read, if the transaction is tried again
		if before != nil {
			if err := before(q, &w); err != nil {
				return err
			}
		}
		if err := service.Transition(ctx, q, &w, to, reason, c.now()); err != nil {
			return err
		}
		if after != nil {
			return after(q, &w)
		}
		return nil
	})
	if err != nil {
		c.log.Warn("transition skipped", "workload", w.ID, "from", from, "to", to, "err", service.RedactSecrets(err.Error()))
		// A conflict is a concurrent change, such as a delete during provisioning; the next pass
		// sees the new state, and the timeline already shows it. Anything else is a decision that
		// didn't happen, so the owner hears about it (rule 14).
		if code, _ := domain.CodeOf(err); code != domain.CodeConflict && code != domain.CodeQuotaExceeded {
			c.note(ctx, w, fmt.Sprintf("couldn't move it to %s; retrying. The operator's log has the details under this workload's ID.", to))
		}
		return err
	}
	c.log.Info("workload transitioned", "workload", w.ID, "tenant", w.TenantID, "from", from, "to", to, "reason", reason)
	return nil
}

func (c *Controller) inStates(ctx context.Context, states ...domain.State) ([]domain.Workload, error) {
	var ws []domain.Workload
	err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		ws, err = q.WorkloadsInStates(ctx, c.opts.Region, states...)
		return err
	})
	return ws, err
}

func (c *Controller) tenant(ctx context.Context, w domain.Workload) (domain.Tenant, error) {
	var t domain.Tenant
	err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		t, err = q.TenantByID(ctx, w.TenantID)
		return err
	})
	return t, err
}

// trusted reports whether w's tenant is trusted, so may hear how much room there is. A tenant that
// can't be read isn't.
func (c *Controller) trusted(ctx context.Context, w domain.Workload) bool {
	t, err := c.tenant(ctx, w)
	return err == nil && t.Tier == domain.TierTrusted
}

// ref names the workload in its runtime.
func (c *Controller) ref(ctx context.Context, w domain.Workload) (cluster.Ref, error) {
	t, err := c.tenant(ctx, w)
	return cluster.Ref{ID: w.ID, TenantSlug: t.Slug, Kind: w.Kind, MachineID: w.MachineID, State: w.State, Attempt: w.Attempt}, err
}

// spec is everything the runtime needs to run w as placed.
func (c *Controller) spec(ctx context.Context, w domain.Workload) (cluster.Spec, error) {
	var t domain.Tenant
	var quotas []domain.Quota
	err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		if t, err = q.TenantByID(ctx, w.TenantID); err != nil {
			return err
		}
		quotas, err = q.Quotas(ctx, w.TenantID)
		return err
	})
	if err != nil {
		return cluster.Spec{}, err
	}
	spec := cluster.Spec{Workload: w, TenantSlug: t.Slug, Tier: t.Tier, Quotas: quotas}
	placed := w
	placed.GPUClass = classOf(w)
	gpu, img, runtime, err := c.catalogEntries(placed)
	if err != nil && w.MachineID != uuid.Nil {
		// An agent works out what to run from the store, and parks or removes by ID alone, so a
		// catalog entry removed since doesn't stop a release there.
		return spec, nil
	}
	if err != nil {
		return cluster.Spec{}, err
	}
	spec.Class, spec.Image, spec.Runtime = gpu, img, runtime
	if selected, ok := img.LaunchRuntime(gpu.Accelerator, w.Driver); ok {
		spec.Runtime = selected
	} else if w.MachineID == uuid.Nil {
		return cluster.Spec{}, errors.New("its image has no validated runtime for its driver")
	}
	return spec, nil
}

// noRuntimeReason says why img has no runtime to run with driver on class g. A cluster (no driver)
// serves only the model formats its runtimes load: GGUF endpoints run on node agents (ADR-0022).
func noRuntimeReason(img catalog.Image, g catalog.GPUClass, driver string) string {
	if r, ok := img.RuntimeFor(g.Accelerator); ok && img.Kind == domain.KindEndpoint && driver == "" {
		return fmt.Sprintf("%s endpoints, which load %s models, run only on node agents, and this installation runs workloads on a cluster", r.Server, r.ModelFormat)
	}
	return "its image has no validated runtime for the selected driver"
}

// errRetryLater means a check couldn't be made this pass; nothing is decided.
var errRetryLater = errors.New("retry later")

// checkLaunch re-applies catalog.CheckLaunch at admission, with the tenant's current tier.
func (c *Controller) checkLaunch(ctx context.Context, w domain.Workload) (catalog.Runtime, error) {
	gpu, img, _, err := c.catalogEntries(w)
	if err != nil {
		return catalog.Runtime{}, err
	}
	t, err := c.tenant(ctx, w)
	if err != nil {
		c.logError("admission: tenant lookup failed", w, err)
		return catalog.Runtime{}, errRetryLater
	}
	return catalog.CheckLaunch(t.Tier, gpu, img, w.Kind, w.Region)
}

// userMessage is the part of an error that's safe to show the workload's owner: a domain error's
// message, or the error itself for the controller's own fixed-vocabulary errors.
func userMessage(err error) string {
	var de *domain.Error
	if errors.As(err, &de) {
		return de.Message
	}
	return err.Error()
}

// catalogEntries looks up the workload's class, its image, and the image's runtime for that
// class's accelerator. An operator may have removed any of them since the workload was created.
func (c *Controller) catalogEntries(w domain.Workload) (catalog.GPUClass, catalog.Image, catalog.Runtime, error) {
	gpu, ok := c.catalog.GPUClass(w.GPUClass)
	if !ok {
		return catalog.GPUClass{}, catalog.Image{}, catalog.Runtime{}, fmt.Errorf("GPU class %q %w", w.GPUClass, errNotInCatalog)
	}
	img, ok := c.catalog.Image(w.ImageID)
	if !ok {
		return catalog.GPUClass{}, catalog.Image{}, catalog.Runtime{}, fmt.Errorf("image %q %w", w.ImageID, errNotInCatalog)
	}
	runtime, ok := img.RuntimeFor(gpu.Accelerator)
	if !ok {
		return catalog.GPUClass{}, catalog.Image{}, catalog.Runtime{}, fmt.Errorf("image %q on %s %w", w.ImageID, gpu.Accelerator, errNotInCatalog)
	}
	return gpu, img, runtime, nil
}

func wrap(step string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", step, err)
}
