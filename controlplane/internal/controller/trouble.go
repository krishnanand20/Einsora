package controller

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/store"
)

// troubleAfter is how long a running workload's problem lasts before its timeline says so. A shorter
// one, such as libvirt being restarted by an update, isn't worth a line.
const troubleAfter = 20 * time.Second

// trouble is what a controller knows of a running workload's problem.
type trouble struct {
	since time.Time // when it was first seen; zero while there's none
	noted string    // the note its timeline ends with about it, or empty if it says nothing is wrong
}

// noteTrouble notes in a running workload's timeline why it isn't running normally, such as a VM
// that's paused because its machine's disk is full, once while that lasts, and when it's over (rule
// 14). reason is empty when nothing is wrong. Its usage is accounted meanwhile: it holds its
// machine's CPUs and memory (rule 5).
func (c *Controller) noteTrouble(ctx context.Context, w domain.Workload, reason string) {
	if w.MachineID == uuid.Nil {
		return // agents report this; Kubernetes' reasons aren't a fixed vocabulary
	}
	t, known := c.trouble[w.ID]
	if !known {
		var err error
		if t.noted, err = c.troubleInTimeline(ctx, w); err != nil {
			c.logError("couldn't read its timeline", w, err)
			return
		}
	}
	switch {
	case reason == "":
		if t.noted != "" && !c.note(ctx, w, cluster.ReasonTroubleOver) {
			return
		}
		t = trouble{}
	case t.since.IsZero():
		t.since = c.now()
	}
	if note := cluster.TroublePrefix + reason; reason != "" && t.noted != note && c.now().Sub(t.since) >= troubleAfter {
		if !c.note(ctx, w, note) {
			return
		}
		t.noted = note
	}
	if c.trouble == nil {
		c.trouble = map[uuid.UUID]trouble{}
	}
	c.trouble[w.ID] = t
}

// troubleInTimeline is the note w's timeline has about a problem that isn't over, since it last
// changed state, or empty.
func (c *Controller) troubleInTimeline(ctx context.Context, w domain.Workload) (string, error) {
	var events []domain.Event
	if err := c.store.InTx(ctx, func(q store.Queries) error {
		var err error
		events, err = q.Events(ctx, w.ID)
		return err
	}); err != nil {
		return "", err
	}
	for _, e := range slices.Backward(events) {
		switch {
		case e.From != e.To, e.Reason == cluster.ReasonTroubleOver:
			return "", nil
		case strings.HasPrefix(e.Reason, cluster.TroublePrefix):
			return e.Reason, nil
		}
	}
	return "", nil
}
