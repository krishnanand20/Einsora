package metering

import (
	"context"
	"log/slog"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

const (
	// settleDelay gives in-flight transitions time to commit before an hour is closed.
	settleDelay = 5 * time.Minute
	// lookback bounds each pass; hours older than this are assumed final.
	lookback = 48 * time.Hour
)

type Meter struct {
	store store.Store
	log   *slog.Logger
	now   func() time.Time
}

func New(st store.Store, log *slog.Logger, now func() time.Time) *Meter {
	if now == nil {
		now = time.Now
	}
	return &Meter{store: st, log: log, now: now}
}

func (m *Meter) Run(ctx context.Context, interval time.Duration) error {
	m.log.Info("metering started", "interval", interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if n, err := m.MeterOnce(ctx); err != nil {
			m.log.Error("metering pass failed", "err", err)
		} else if n > 0 {
			m.log.Info("usage records written", "count", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// MeterOnce writes a usage record for every workload-hour that has closed and has no
// record yet. Records are never updated, so running it repeatedly is safe.
// TODO(phase-3): batch by workload instead of one transaction once volume warrants it.
func (m *Meter) MeterOnce(ctx context.Context) (int, error) {
	closed := m.now().UTC().Add(-settleDelay).Truncate(time.Hour)
	since := closed.Add(-lookback)
	written := 0
	err := m.store.InTx(ctx, func(q store.Queries) error {
		ws, err := q.WorkloadsForMetering(ctx, since)
		if err != nil {
			return err
		}
		for _, w := range ws {
			events, err := q.Events(ctx, w.ID)
			if err != nil {
				return err
			}
			ran := MeteredIntervals(events, closed)
			if w.PlacedClass == "" {
				// Never write a record that says nothing about what ran: records are permanent. The
				// controller records a missing placement, and the next pass accounts these hours.
				if len(ran) > 0 { // one that only waited, and never ran, has nothing to account
					m.log.Error("usage not accounted yet: the workload has no placement", "workload", w.ID, "tenant", w.TenantID)
				}
				continue
			}
			// Accounted for what actually ran and where (ADR-0010, rule 9): each interval under the
			// attempt and placement its opening event recorded, since a fallback or a restart can
			// place a workload on another class or machine (ADR-0037).
			// Events from before migration 00017 recorded no placement. Fallbacks came with it, so
			// they ran on the class asked for, even if the workload is on a fallback by now; and on
			// its machine, as they were accounted before.
			legacy := Placement{Attempt: 0, Class: w.GPUClass, MachineID: w.MachineID}
			for p, intervals := range ByAttempt(ran, legacy) {
				for hour, secs := range SplitHourly(intervals) {
					if hour.Before(since) || secs == 0 {
						continue
					}
					ok, err := q.InsertUsageIfAbsent(ctx, domain.UsageRecord{
						WorkloadID: w.ID, PeriodStart: hour, TenantID: w.TenantID,
						GPUClass: p.Class, GPUCount: w.GPUCount, Seconds: secs,
						Region: w.Region, MachineID: p.MachineID, Attempt: p.Attempt,
					})
					if err != nil {
						return err
					}
					if ok {
						written++
					}
				}
			}
		}
		return nil
	})
	return written, err
}
