// Package metering is usage accounting: it turns workload lifecycle events into hourly usage
// records for quotas, fair share, and reports. It never produces money (ADR-0011). Usage is based on
// allocation (time in a metered state), not utilization (ADR-0006).
package metering

import (
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/domain"
)

// Interval is a period a workload spent in a metered state.
type Interval struct {
	Start, End time.Time
	// Placement is what ran: the attempt and placement recorded by the event that opened the
	// interval (ADR-0037). A workload is placed again only after leaving the metered state, so it
	// can't change within an interval. Its Class is empty for intervals opened before events
	// recorded placement (migration 00017), and their attempt is 0.
	Placement Placement
}

// Placement is one admission of a workload: its attempt, and the class and machine it ran on.
type Placement struct {
	Attempt   int64
	Class     string
	MachineID uuid.UUID // uuid.Nil when it didn't run on an agent machine
}

// MeteredIntervals turns a workload's time-ordered events into the periods it spent in a
// metered state, clipped to until. An interval still open at until ends there.
func MeteredIntervals(events []domain.Event, until time.Time) []Interval {
	var out []Interval
	var opened Interval
	open := false
	for _, e := range events {
		if !e.At.Before(until) {
			break
		}
		if e.From == e.To {
			continue // a note: never a state change, even if it was written against a stale state
		}
		switch metered := e.To.Metered(); {
		case metered && !open:
			opened = Interval{Start: e.At, Placement: Placement{Attempt: e.Attempt, Class: e.PlacedClass, MachineID: e.MachineID}}
			open = true
		case !metered && open:
			opened.End = e.At
			out = append(out, opened)
			open = false
		}
	}
	if open && opened.Start.Before(until) {
		opened.End = until
		out = append(out, opened)
	}
	return out
}

// ByAttempt groups intervals by the attempt that ran them, so each hour gets a record per
// attempt (an hour split between two placements is two records, each for what ran). Intervals
// without a recorded placement take legacy's class and machine.
func ByAttempt(intervals []Interval, legacy Placement) map[Placement][]Interval {
	out := map[Placement][]Interval{}
	first := map[int64]Placement{} // one placement per attempt, so records never collide
	for _, iv := range intervals {
		p := iv.Placement
		if p.Class == "" {
			p = Placement{Attempt: p.Attempt, Class: legacy.Class, MachineID: legacy.MachineID}
		}
		if seen, ok := first[p.Attempt]; ok {
			p = seen
		} else {
			first[p.Attempt] = p
		}
		out[p] = append(out[p], iv)
	}
	return out
}

// SplitHourly returns whole metered seconds per UTC clock hour.
func SplitHourly(intervals []Interval) map[time.Time]int64 {
	out := map[time.Time]int64{}
	for _, iv := range intervals {
		end := iv.End.UTC()
		for t := iv.Start.UTC(); t.Before(end); {
			hour := t.Truncate(time.Hour)
			next := hour.Add(time.Hour)
			if end.Before(next) {
				next = end
			}
			out[hour] += int64(next.Sub(t) / time.Second)
			t = next
		}
	}
	return out
}
