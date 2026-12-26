package metering_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/metering"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

var base = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func at(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }

func ev(minutes int, to domain.State) domain.Event { return domain.Event{To: to, At: at(minutes)} }

func TestMeteredIntervals(t *testing.T) {
	events := []domain.Event{
		ev(0, domain.StatePending), ev(1, domain.StateProvisioning), ev(2, domain.StateRunning),
		ev(62, domain.StateStopping), ev(63, domain.StateStopped),
		ev(100, domain.StatePending), ev(101, domain.StateProvisioning), ev(102, domain.StateRunning),
	}
	got := metering.MeteredIntervals(events, at(130))
	want := []metering.Interval{{Start: at(2), End: at(62)}, {Start: at(102), End: at(130)}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if !got[i].Start.Equal(want[i].Start) || !got[i].End.Equal(want[i].End) {
			t.Errorf("interval %d = %v, want %v", i, got[i], want[i])
		}
	}
}

// Notes are timeline entries without a state change (From == To); they never open or close an interval.
func TestNotesDoNotChangeUsage(t *testing.T) {
	note := func(minutes int, s domain.State) domain.Event {
		return domain.Event{From: s, To: s, Reason: "note", At: at(minutes)}
	}
	events := []domain.Event{
		ev(0, domain.StatePending), note(1, domain.StatePending), ev(2, domain.StateRunning),
		note(30, domain.StateRunning), ev(62, domain.StateStopping), note(63, domain.StateStopping),
	}
	got := metering.MeteredIntervals(events, at(130))
	if len(got) != 1 || !got[0].Start.Equal(at(2)) || !got[0].End.Equal(at(62)) {
		t.Fatalf("got %v, want one interval 10:02–11:02", got)
	}

	// A note written against a stale state (running, after the workload moved to stopping) must
	// not reopen metering.
	stale := []domain.Event{ev(0, domain.StateRunning), ev(60, domain.StateStopping), note(61, domain.StateRunning)}
	got = metering.MeteredIntervals(stale, at(130))
	if len(got) != 1 || !got[0].End.Equal(at(60)) {
		t.Fatalf("stale note reopened metering: %v", got)
	}
}

func TestEventsAfterUntilAreIgnored(t *testing.T) {
	got := metering.MeteredIntervals([]domain.Event{ev(70, domain.StateRunning)}, at(60))
	if len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestSplitHourly(t *testing.T) {
	got := metering.SplitHourly([]metering.Interval{{Start: at(2), End: at(62)}, {Start: at(102), End: at(130)}})
	want := map[time.Time]int64{
		at(0):   58 * 60,      // 10:02–11:00
		at(60):  2*60 + 18*60, // 11:00–11:02 and 11:42–12:00
		at(120): 10 * 60,      // 12:00–12:10
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for hour, secs := range want {
		if got[hour] != secs {
			t.Errorf("%s: got %d, want %d", hour.Format("15:04"), got[hour], secs)
		}
	}
}

// Closed hours are accounted once, for the class that actually ran and where (ADR-0010, rule 9).
func TestMeterOnceAccountsClosedHoursExactlyOnce(t *testing.T) {
	st := testutil.SeededStore(t)
	ctx := context.Background()
	var tenantID uuid.UUID
	w := domain.Workload{
		ID: uuid.New(), Name: "w", Kind: domain.KindNotebook, State: domain.StatePending, ImageID: "pytorch-notebook",
		GPUClass: "l40s-48gb", GPUCount: 2, Params: map[string]string{}, CreatedBy: "t", CreatedAt: at(0), UpdatedAt: at(0),
		Region: "eu-fra-1", Fallback: []string{"a100-80gb"},
	}
	err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "acme")
		if err != nil {
			return err
		}
		tenantID, w.TenantID = tn.ID, tn.ID
		if err := q.CreateWorkload(ctx, w); err != nil {
			return err
		}
		// Admitted on an opt-in fallback class, not the one requested.
		if err := q.SetPlacement(ctx, w.ID, "a100-80gb", uuid.Nil, ""); err != nil {
			return err
		}
		w.PlacedClass = "a100-80gb"
		steps := []struct {
			min int
			to  domain.State
		}{{1, domain.StateProvisioning}, {2, domain.StateRunning}, {62, domain.StateStopping}, {63, domain.StateStopped}}
		for _, s := range steps {
			if err := service.Transition(ctx, q, &w, s.to, "test", at(s.min)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	now := at(150) // 12:30 → hours 10:00 and 11:00 are closed
	m := metering.New(st, slog.New(slog.DiscardHandler), func() time.Time { return now })
	for pass, wantWritten := range []int{2, 0} {
		n, err := m.MeterOnce(ctx)
		if err != nil || n != wantWritten {
			t.Fatalf("pass %d: wrote %d, %v; want %d", pass, n, err, wantWritten)
		}
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		recs, _ := q.Usage(ctx, tenantID, base, base.Add(24*time.Hour))
		if len(recs) != 2 || recs[0].Seconds != 58*60 || recs[1].Seconds != 2*60 || recs[0].GPUSeconds() != 2*58*60 {
			t.Errorf("records = %+v", recs)
		}
		for _, r := range recs {
			if r.GPUClass != "a100-80gb" || r.Region != "eu-fra-1" {
				t.Errorf("record %+v: want the class and region that actually ran", r)
			}
		}
		return nil
	})
}

// A usage record is permanent, so none is written without a placement: the hours wait until the
// controller records one, then they're accounted (none lost, none with an empty class).
func TestUnplacedWorkloadsAreAccountedOnlyOncePlaced(t *testing.T) {
	st := testutil.SeededStore(t)
	ctx := context.Background()
	var tenantID uuid.UUID
	w := domain.Workload{
		ID: uuid.New(), Name: "w", Kind: domain.KindNotebook, State: domain.StateRunning, ImageID: "pytorch-notebook",
		GPUClass: "l40s-48gb", GPUCount: 1, Params: map[string]string{}, CreatedBy: "t", CreatedAt: at(0), UpdatedAt: at(2),
		Region: domain.RegionLocal,
	}
	err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "acme")
		if err != nil {
			return err
		}
		tenantID, w.TenantID = tn.ID, tn.ID
		if err := q.CreateWorkload(ctx, w); err != nil {
			return err
		}
		for i, to := range []domain.State{domain.StatePending, domain.StateProvisioning, domain.StateRunning} {
			if err := q.AppendEvent(ctx, domain.Event{WorkloadID: w.ID, To: to, Reason: "test", At: at(i)}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m := metering.New(st, slog.New(slog.DiscardHandler), func() time.Time { return at(90) })
	if n, err := m.MeterOnce(ctx); err != nil || n != 0 {
		t.Fatalf("unplaced: wrote %d, %v; want nothing yet", n, err)
	}
	if err := st.InTx(ctx, func(q store.Queries) error { return q.SetPlacement(ctx, w.ID, "l40s-48gb", uuid.Nil, "") }); err != nil {
		t.Fatal(err)
	}
	if n, err := m.MeterOnce(ctx); err != nil || n != 1 {
		t.Fatalf("placed: wrote %d, %v; want the waiting hour", n, err)
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		recs, _ := q.Usage(ctx, tenantID, base, base.Add(24*time.Hour))
		// Events from before migration 00017 recorded no placement: attempt 0, on the workload's own.
		if len(recs) != 1 || recs[0].GPUClass != "l40s-48gb" || recs[0].Attempt != 0 {
			t.Errorf("records = %+v", recs)
		}
		return nil
	})
}

// Each interval takes the attempt and placement of the event that opened it (ADR-0037).
func TestIntervalsCarryTheirPlacement(t *testing.T) {
	machine := uuid.New()
	placed := func(minutes int, to domain.State, attempt int64, class string) domain.Event {
		return domain.Event{To: to, At: at(minutes), Attempt: attempt, PlacedClass: class, MachineID: machine}
	}
	events := []domain.Event{
		ev(0, domain.StateRunning), ev(10, domain.StateStopping), // before events recorded placement
		placed(20, domain.StateRunning, 3, "a100-80gb"), placed(30, domain.StateFailed, 3, "a100-80gb"),
		placed(40, domain.StateRunning, 4, "l40s-48gb"),
	}
	got := metering.MeteredIntervals(events, at(50))
	if len(got) != 3 || got[0].Placement != (metering.Placement{}) ||
		got[1].Placement != (metering.Placement{Attempt: 3, Class: "a100-80gb", MachineID: machine}) ||
		got[2].Placement != (metering.Placement{Attempt: 4, Class: "l40s-48gb", MachineID: machine}) {
		t.Fatalf("intervals = %+v", got)
	}

	current := metering.Placement{Attempt: 4, Class: "l40s-48gb", MachineID: machine}
	groups := metering.ByAttempt(append(got, metering.Interval{Start: at(45), End: at(50), Placement: got[1].Placement}), current)
	legacy := metering.Placement{Attempt: 0, Class: "l40s-48gb", MachineID: machine}
	if len(groups) != 3 || len(groups[legacy]) != 1 || len(groups[got[1].Placement]) != 2 || len(groups[current]) != 1 {
		t.Errorf("ByAttempt = %+v; want the unrecorded interval as attempt 0 on the placement given for those", groups)
	}
	// One placement per attempt: records are keyed by attempt, so two can never collide.
	odd := []metering.Interval{
		{Start: at(0), End: at(5), Placement: metering.Placement{Attempt: 5, Class: "a100-80gb"}},
		{Start: at(6), End: at(9), Placement: metering.Placement{Attempt: 5, Class: "l40s-48gb"}},
	}
	if groups := metering.ByAttempt(odd, current); len(groups) != 1 {
		t.Errorf("ByAttempt with one attempt = %+v; want one group", groups)
	}
}

// An hour split between two placements is two records, each for what ran then (ADR-0037).
func TestAnHourSplitBetweenPlacementsIsTwoRecords(t *testing.T) {
	st := testutil.SeededStore(t)
	ctx := context.Background()
	var tenantID uuid.UUID
	w := domain.Workload{
		ID: uuid.New(), Name: "w", Kind: domain.KindNotebook, State: domain.StatePending, ImageID: "pytorch-notebook",
		GPUClass: "l40s-48gb", GPUCount: 1, Params: map[string]string{}, CreatedBy: "t", CreatedAt: at(0), UpdatedAt: at(0),
		Region: domain.RegionLocal, Fallback: []string{"a100-80gb"},
	}
	place := func(q store.Queries, class string) error {
		if err := q.SetPlacement(ctx, w.ID, class, uuid.Nil, ""); err != nil {
			return err
		}
		w.PlacedClass, w.Attempt = class, w.Attempt+1 // as the controller's place step does
		return nil
	}
	err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "acme")
		if err != nil {
			return err
		}
		tenantID, w.TenantID = tn.ID, tn.ID
		if err := q.CreateWorkload(ctx, w); err != nil {
			return err
		}
		steps := []struct {
			min   int
			to    domain.State
			class string // placed first, for a new attempt
		}{
			{1, domain.StateProvisioning, "a100-80gb"}, {2, domain.StateRunning, ""}, {20, domain.StateFailed, ""},
			{21, domain.StatePending, ""}, {22, domain.StateProvisioning, "l40s-48gb"}, {25, domain.StateRunning, ""},
			{50, domain.StateStopping, ""}, {51, domain.StateStopped, ""},
		}
		for _, s := range steps {
			if s.class != "" {
				if err := place(q, s.class); err != nil {
					return err
				}
			}
			if err := service.Transition(ctx, q, &w, s.to, "test", at(s.min)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m := metering.New(st, slog.New(slog.DiscardHandler), func() time.Time { return at(90) })
	for pass, wantWritten := range []int{2, 0} {
		if n, err := m.MeterOnce(ctx); err != nil || n != wantWritten {
			t.Fatalf("pass %d: wrote %d, %v; want %d", pass, n, err, wantWritten)
		}
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		recs, _ := q.UsageForWorkload(ctx, tenantID, w.ID)
		if len(recs) != 2 ||
			recs[0].Attempt != 1 || recs[0].GPUClass != "a100-80gb" || recs[0].Seconds != 18*60 ||
			recs[1].Attempt != 2 || recs[1].GPUClass != "l40s-48gb" || recs[1].Seconds != 25*60 {
			t.Errorf("records = %+v; want 18 minutes on the fallback, then 25 on the class requested", recs)
		}
		return nil
	})
}

// A workload deleted while it waited for a machine never ran: there's nothing to account, and nothing
// wrong to log. One that ran without a placement is logged until it can be accounted.
func TestOnlyUnaccountedTimeIsAnError(t *testing.T) {
	for name, c := range map[string]struct {
		states []domain.State
		logged bool
	}{
		"deleted while queued":        {[]domain.State{domain.StatePending, domain.StateQueued, domain.StateDeleting, domain.StateDeleted}, false},
		"still queued":                {[]domain.State{domain.StatePending, domain.StateQueued}, false},
		"running without a placement": {[]domain.State{domain.StatePending, domain.StateProvisioning, domain.StateRunning}, true},
	} {
		st := testutil.SeededStore(t)
		ctx := context.Background()
		if err := st.InTx(ctx, func(q store.Queries) error {
			tn, err := q.TenantBySlug(ctx, "acme")
			if err != nil {
				return err
			}
			w := domain.Workload{ID: uuid.New(), TenantID: tn.ID, Name: "w", Kind: domain.KindVM, State: c.states[len(c.states)-1], ImageID: "ubuntu-24.04",
				GPUClass: "cpu-2c-4g", GPUCount: 1, Params: map[string]string{}, CreatedBy: "t", CreatedAt: at(0), UpdatedAt: at(3), Region: domain.RegionLocal}
			if err := q.CreateWorkload(ctx, w); err != nil {
				return err
			}
			var from domain.State
			for i, to := range c.states {
				if err := q.AppendEvent(ctx, domain.Event{WorkloadID: w.ID, From: from, To: to, Reason: "test", At: at(i)}); err != nil {
					return err
				}
				from = to
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		m := metering.New(st, slog.New(slog.NewTextHandler(&log, nil)), func() time.Time { return at(90) })
		if n, err := m.MeterOnce(ctx); err != nil || n != 0 {
			t.Errorf("%s: wrote %d, %v; want nothing", name, n, err)
		}
		if got := strings.Contains(log.String(), "not accounted yet"); got != c.logged {
			t.Errorf("%s: logged %v, want %v: %s", name, got, c.logged, log.String())
		}
	}
}

// Events from before migration 00017 recorded no placement. Fallbacks came with it, so those hours
// ran on the class asked for, and are accounted so even if the workload has moved to a fallback
// by the time they're metered.
func TestUnrecordedHoursAreOnTheClassAskedFor(t *testing.T) {
	st := testutil.SeededStore(t)
	ctx := context.Background()
	var tenantID uuid.UUID
	w := domain.Workload{
		ID: uuid.New(), Name: "w", Kind: domain.KindNotebook, State: domain.StateFailed, ImageID: "pytorch-notebook",
		GPUClass: "l40s-48gb", PlacedClass: "l40s-48gb", GPUCount: 1, Params: map[string]string{}, CreatedBy: "t",
		CreatedAt: at(0), UpdatedAt: at(20), Region: domain.RegionLocal, Fallback: []string{"a100-80gb"},
	}
	err := st.InTx(ctx, func(q store.Queries) error {
		tn, err := q.TenantBySlug(ctx, "acme")
		if err != nil {
			return err
		}
		tenantID, w.TenantID = tn.ID, tn.ID
		if err := q.CreateWorkload(ctx, w); err != nil {
			return err
		}
		// Before the upgrade: 10 minutes running, with no placement in its events.
		for i, to := range []domain.State{domain.StateProvisioning, domain.StateRunning, domain.StateFailed} {
			if err := q.AppendEvent(ctx, domain.Event{WorkloadID: w.ID, To: to, Reason: "test", At: at(i * 10)}); err != nil {
				return err
			}
		}
		// After it, before the meter's pass: 25 minutes on its fallback.
		if err := service.Transition(ctx, q, &w, domain.StatePending, "test", at(21)); err != nil {
			return err
		}
		if err := q.SetPlacement(ctx, w.ID, "a100-80gb", uuid.Nil, ""); err != nil {
			return err
		}
		w.PlacedClass, w.Attempt = "a100-80gb", 1
		for _, s := range []struct {
			min int
			to  domain.State
		}{{22, domain.StateProvisioning}, {25, domain.StateRunning}, {50, domain.StateStopping}, {51, domain.StateStopped}} {
			if err := service.Transition(ctx, q, &w, s.to, "test", at(s.min)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m := metering.New(st, slog.New(slog.DiscardHandler), func() time.Time { return at(90) })
	if n, err := m.MeterOnce(ctx); err != nil || n != 2 {
		t.Fatalf("wrote %d, %v; want 2", n, err)
	}
	_ = st.InTx(ctx, func(q store.Queries) error {
		recs, _ := q.UsageForWorkload(ctx, tenantID, w.ID)
		if len(recs) != 2 ||
			recs[0].Attempt != 0 || recs[0].GPUClass != "l40s-48gb" || recs[0].Seconds != 10*60 ||
			recs[1].Attempt != 1 || recs[1].GPUClass != "a100-80gb" || recs[1].Seconds != 25*60 {
			t.Errorf("records = %+v; want 10 minutes on the class asked for, then 25 on the fallback", recs)
		}
		return nil
	})
}
