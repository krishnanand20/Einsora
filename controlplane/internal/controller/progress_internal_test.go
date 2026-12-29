package controller

import (
	"log/slog"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster"
	"github.com/krishnanand20/einsora/controlplane/internal/cluster/fake"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// A long start that's ready, but couldn't be recorded as running just now, isn't given up for that: it's
// tried again, for up to a day. Nor is a workload that isn't starting ever overdue.
func TestAStartThatsReadyIsntStuck(t *testing.T) {
	clock := testutil.NewClock(testutil.T0)
	c := New(testutil.SeededStore(t), fake.New(nil), testutil.Catalog(t), Options{ProvisionTimeout: 10 * time.Minute}, slog.New(slog.DiscardHandler), clock.Now)
	w := domain.Workload{State: domain.StateProvisioning, UpdatedAt: testutil.T0}
	clock.Advance(time.Hour)
	if why := c.overdue(w, cluster.Ref{}, cluster.ObservedReady); why != "" {
		t.Errorf("ready after an hour: given up as %q", why)
	}
	if why := c.overdue(w, cluster.Ref{}, cluster.ObservedProgressing); why != "not ready after 10m0s" {
		t.Errorf("not ready after an hour, with no progress known: %q", why)
	}
	clock.Advance(24 * time.Hour)
	if why := c.overdue(w, cluster.Ref{}, cluster.ObservedReady); why != "not ready after 24h0m0s" {
		t.Errorf("after a day: %q", why)
	}
	w.State = domain.StateRunning
	if why := c.overdue(w, cluster.Ref{}, cluster.ObservedProgressing); why != "" {
		t.Errorf("a running workload: %q", why)
	}
}
