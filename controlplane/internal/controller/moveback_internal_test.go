package controller

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/krishnanand20/einsora/controlplane/internal/cluster/fake"
	"github.com/krishnanand20/einsora/controlplane/internal/domain"
	"github.com/krishnanand20/einsora/controlplane/internal/service"
	"github.com/krishnanand20/einsora/controlplane/internal/testutil"
)

// A user who stops a workload while it's stopping to move back calls the move off, even if park read
// it before they did: stopped reads it again in its own transaction rather than trusting its copy
// (ADR-0039).
func TestStoppedHonorsAStopMadeAfterParkReadIt(t *testing.T) {
	ctx := context.Background()
	st := testutil.SeededStore(t)
	cat := testutil.Catalog(t)
	clock := testutil.NewClock(testutil.T0)
	svc := service.New(st, cat, clock.Now)
	c := New(st, fake.New(map[string]int{"l40s-48gb": 1, "a100-80gb": 1}), cat,
		Options{ProvisionTimeout: 10 * time.Minute}, slog.New(slog.DiscardHandler), clock.Now)
	p := testutil.Internal
	launch := func(name string, fallback ...string) domain.Workload {
		w, err := svc.CreateWorkload(ctx, p, service.CreateWorkloadInput{
			Name: name, Kind: domain.KindNotebook, ImageID: "pytorch-notebook", GPUClass: "l40s-48gb", GPUCount: 1, Fallback: fallback,
		})
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	busy := launch("busy")
	if err := c.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	nb := launch("nb", "a100-80gb")
	if err := c.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StopWorkload(ctx, p, busy.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}

	read, err := svc.MoveBack(ctx, p, nb.ID) // what park reads: stopping, to start again
	if err != nil || read.State != domain.StateStopping || !read.Restarting {
		t.Fatalf("after move back: %+v, %v", read, err)
	}
	if _, err := svc.StopWorkload(ctx, p, nb.ID); err != nil { // then its user stops it
		t.Fatal(err)
	}
	c.stopped(ctx, read, "stopped")
	got, err := svc.GetWorkload(ctx, p, nb.ID)
	if err != nil || got.State != domain.StateStopped || got.Restarting {
		t.Errorf("after stopping = %+v, %v; want it stopped, not started again", got, err)
	}
}
